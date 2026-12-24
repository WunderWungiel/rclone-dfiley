package dfiley

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
)

// The web UI presents at most 20 files per page for bulk deletion.
const deleteBatchSize = 20

// Mkdir succeeds without creating anything because directories are virtual.
func (f *Fs) Mkdir(ctx context.Context, _ string) error { return ctx.Err() }

// Rmdir succeeds once the virtual directory has no files beneath it.
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	prefix, err := f.directoryPrefix(dir)
	if err != nil {
		return err
	}
	unlock := f.lockPublication()
	defer unlock()
	f.DirCacheFlush()
	nonEmpty := false
	err = f.scanFiles(ctx, func(file listedFile) bool {
		nonEmpty = strings.HasPrefix(f.opt.Enc.ToStandardPath(file.name), prefix)
		return !nonEmpty
	})
	if err != nil {
		return err
	}
	if nonEmpty {
		return fs.ErrorDirectoryNotEmpty
	}
	return nil
}

func (f *Fs) directoryPrefix(dir string) (string, error) {
	dir = path.Clean(strings.TrimLeft(dir, "/"))
	if dir == ".." || strings.HasPrefix(dir, "../") {
		return "", fs.ErrorDirNotFound
	}
	fullPath := path.Join(f.root, dir)
	if f.root != "" && fullPath != f.root && !strings.HasPrefix(fullPath, f.root+"/") {
		return "", fs.ErrorDirNotFound
	}
	if fullPath == "." {
		return "", nil
	}
	return fullPath + "/", nil
}

// Remove deletes the file by ID and invalidates the virtual directory listing.
func (o *Object) Remove(ctx context.Context) error {
	unlock := o.fs.lockPublication()
	defer unlock()
	return o.fs.deleteFile(ctx, o.id)
}

var errFileStillListed = errors.New("dfiley still has the file after deletion")

// deleteFile deletes a file and updates the cached listing. The caller holds
// the publication lock.
func (f *Fs) deleteFile(ctx context.Context, id string) (err error) {
	defer func() {
		if err == nil {
			f.accountState().apply(listedFile{id: id})
		} else {
			f.accountState().removed()
		}
	}()
	deleteErr := f.client.fileForm(ctx, url.PathEscape(id)+"/delete", url.Values{"_method": {"DELETE"}})
	var found bool
	if errors.Is(deleteErr, fs.ErrorObjectNotFound) {
		// A missing route looks the same as a missing file, so only the
		// listing can confirm that the file is gone.
		_, found, err = f.fileNameByID(ctx, id)
	} else {
		found, err = f.fileExists(ctx, id)
	}
	if err != nil && ctx.Err() != nil {
		// The server may have received the delete before cancellation.
		// Establish whether the old file survives before rolling back an overwrite.
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		found, err = f.fileExists(checkCtx, id)
	}
	if err != nil {
		return errors.Join(deleteErr, fmt.Errorf("checking dfiley deletion: %w", err))
	}
	if found {
		return errors.Join(deleteErr, errFileStillListed)
	}
	return nil
}

func (f *Fs) fileExists(ctx context.Context, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// The edit endpoint addresses the file by ID directly. If its response
	// does not establish whether the file exists, fall back to the listing.
	_, editErr := f.client.fileEditSettings(ctx, id)
	if errors.Is(editErr, fs.ErrorObjectNotFound) {
		return false, nil
	}
	if editErr == nil {
		return true, nil
	}
	_, found, err := f.fileNameByID(ctx, id)
	return found, err
}

// Purge deletes all files beneath dir, including files in its virtual subdirectories.
func (f *Fs) Purge(ctx context.Context, dir string) error {
	prefix, err := f.directoryPrefix(dir)
	if err != nil {
		return err
	}
	unlock := f.lockPublication()
	defer unlock()
	defer f.DirCacheFlush()

	// Collect IDs before deleting so the pagination cannot shift underneath us.
	var ids []string
	selected := make(map[string]bool)
	err = f.scanFiles(ctx, func(file listedFile) bool {
		if !selected[file.id] && strings.HasPrefix(f.opt.Enc.ToStandardPath(file.name), prefix) {
			ids = append(ids, file.id)
			selected[file.id] = true
		}
		return true
	})
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		if prefix == "" {
			return nil // The account root exists even when empty.
		}
		return fs.ErrorDirNotFound
	}

	submitted := 0
	for batch := range slices.Chunk(ids, deleteBatchSize) {
		form := url.Values{"ids": {strings.Join(batch, ",")}}
		err := f.client.fileForm(ctx, "delete/all", form)
		f.accountState().removed()
		if err != nil {
			return fmt.Errorf("dfiley purge stopped after submitting %d of %d file IDs: %w", submitted, len(ids), err)
		}
		submitted += len(batch)
	}

	// A redirect can also mean dfiley rejected the submitted IDs.
	var remainingID string
	err = f.scanFiles(ctx, func(file listedFile) bool {
		if selected[file.id] {
			remainingID = file.id
			return false
		}
		return true
	})
	if err != nil {
		return fmt.Errorf("checking dfiley purge: %w", err)
	}
	if remainingID != "" {
		return fmt.Errorf("dfiley still lists file %s after bulk deletion", remainingID)
	}
	return nil
}

var freeSpacePattern = regexp.MustCompile(`\bclientReminingSpace\s*:\s*(?:"([0-9]+)"|([0-9]+))\s*[,}]`)

// About reports the account's free bytes from the web uploader configuration.
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	// The protected file manager also embeds the uploader configuration.
	res, err := f.client.call(ctx, http.MethodGet, "/user/files", nil, nil, false)
	if err != nil {
		return nil, fmt.Errorf("loading dfiley upload configuration: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("loading dfiley upload configuration: HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("reading dfiley upload configuration: %w", err)
	}
	match := freeSpacePattern.FindSubmatch(body)
	if match == nil {
		return nil, errors.New("dfiley upload configuration has no free space value")
	}
	free, err := strconv.ParseInt(string(match[1])+string(match[2]), 10, 64)
	if err != nil {
		return nil, errors.New("invalid dfiley free space value")
	}
	return &fs.Usage{Free: fs.NewUsageValue(free)}, nil
}
