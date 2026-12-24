package dfiley

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rclone/rclone/fs"
	"golang.org/x/net/html"
)

func (f *Fs) sameAccount(src *Fs) bool {
	return f.accountKey() == src.accountKey() && f.opt.Enc == src.opt.Enc
}

func (f *Fs) encodedFilename(fullPath string) (string, error) {
	filename := f.opt.Enc.FromStandardPath(fullPath)
	if utf8.RuneCountInString(filename) > 255 {
		return "", errors.New("dfiley path exceeds 255 characters after encoding")
	}
	return filename, nil
}

// Move renames an existing file in the same dfiley account.
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	o, ok := src.(*Object)
	if !ok || !f.sameAccount(o.fs) {
		return nil, fs.ErrorCantMove
	}
	if remote == "" {
		return nil, fs.ErrorIsDir
	}
	fullPath := path.Join(f.root, remote)
	filename, err := f.encodedFilename(fullPath)
	if err != nil {
		return nil, err
	}
	moved := &Object{fs: f, remote: remote, id: o.id, size: o.size}
	if !o.fs.opt.ExactSize {
		if err := moved.fetchSize(ctx); err != nil {
			return nil, err
		}
	}

	unlock := f.lockPublication()
	defer unlock()
	srcPath := path.Join(o.fs.root, o.remote)
	done := false
	err = f.checkListing(ctx, func(dirs map[string]*directory) (bool, error) {
		if err := checkFileAncestors(dirs, fullPath); err != nil {
			return false, err
		}
		if file := findFile(dirs, fullPath); file != nil {
			if file.id == o.id {
				done = true
				return false, nil
			}
			if fullPath != srcPath {
				return false, fmt.Errorf("dfiley file %q already exists", fullPath)
			}
		}
		done = false
		if dirs[fullPath] != nil {
			return false, fs.ErrorIsDir
		}
		if !hasFile(dirs, srcPath, o.id) {
			return false, fs.ErrorObjectNotFound
		}
		return f.hasPath(ctx, o.id, srcPath), nil
	})
	if err != nil {
		return nil, err
	}
	if done {
		return moved, nil
	}

	if err := f.moveFile(ctx, o.id, filename); err != nil {
		return nil, fmt.Errorf("moving %q to %q: %w", o.remote, remote, err)
	}
	return moved, nil
}

// DirMove changes the path prefix of all files in a virtual directory.
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*Fs)
	if !ok || !f.sameAccount(srcFs) {
		return fs.ErrorCantDirMove
	}
	srcPath := path.Join(srcFs.root, srcRemote)
	dstPath := path.Join(f.root, dstRemote)
	if srcPath != dstPath && (srcPath == "" || strings.HasPrefix(dstPath, srcPath+"/")) {
		return fs.ErrorOverlapping
	}
	unlock := f.lockPublication()
	defer unlock()
	f.DirCacheFlush()
	dirs, err := f.listDirectories(ctx)
	if err != nil {
		return err
	}
	if dirs[srcPath] == nil {
		return fs.ErrorDirNotFound
	}
	if dirs[dstPath] != nil || findFile(dirs, dstPath) != nil {
		return fs.ErrorDirExists
	}
	if err := checkFileAncestors(dirs, dstPath); err != nil {
		return err
	}

	var renames []directoryRename
	for dir, listing := range dirs {
		if dir != srcPath && !strings.HasPrefix(dir, srcPath+"/") {
			continue
		}
		dstDir := dstPath + strings.TrimPrefix(dir, srcPath)
		for _, file := range listing.files {
			sourcePath := path.Join(dir, file.name)
			if dirs[sourcePath] != nil {
				return fmt.Errorf("dfiley source path %q is both a file and directory: %w", sourcePath, fs.ErrorIsDir)
			}
			fullPath := path.Join(dstDir, file.name)
			filename, err := f.encodedFilename(fullPath)
			if err != nil {
				return fmt.Errorf("moving to %q: %w", fullPath, err)
			}
			renames = append(renames, directoryRename{id: file.id, original: file.rawName, destination: filename})
		}
	}
	slices.SortFunc(renames, func(a, b directoryRename) int {
		if order := strings.Compare(a.original, b.original); order != 0 {
			return order
		}
		return strings.Compare(a.id, b.id)
	})
	defer f.DirCacheFlush()
	return f.renameDirectoryFiles(ctx, renames)
}

type directoryRename struct {
	id          string
	original    string
	destination string
	form        url.Values
}

func (f *Fs) renameDirectoryFiles(ctx context.Context, renames []directoryRename) error {
	var moveErr error
	attempted := renames[:0]
	for i := range renames {
		entry := &renames[i]
		form, err := f.client.fileEditSettings(ctx, entry.id)
		if err != nil {
			moveErr = fmt.Errorf("reading settings for %q: %w", entry.original, err)
			break
		}
		entry.form = form
		attempted = renames[:i+1]
		if err := f.submitRename(ctx, entry.id, entry.destination, form); err != nil {
			moveErr = fmt.Errorf("renaming %q: %w", entry.original, err)
			break
		}
	}
	if len(attempted) == 0 {
		return moveErr
	}

	// A redirect can signal form validation failure. Verify every submitted
	// rename with one listing pass instead of searching separately for each ID.
	var names map[string]string
	if moveErr == nil {
		names, moveErr = f.directoryRenameNames(ctx, attempted)
		if moveErr == nil {
			for _, entry := range attempted {
				if names[entry.id] != entry.destination {
					moveErr = fmt.Errorf("dfiley did not store the requested directory move name for %q", entry.original)
					break
				}
			}
		}
	}
	if moveErr == nil {
		return nil
	}

	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if names == nil {
		var err error
		names, err = f.directoryRenameNames(rollbackCtx, attempted)
		if err != nil {
			return errors.Join(moveErr, fmt.Errorf("checking which directory renames took effect: %w", err))
		}
	}
	var rollbackErr error
	for i := len(attempted) - 1; i >= 0; i-- {
		entry := attempted[i]
		// A rejected edit may still have stored a trimmed or normalized name.
		if name := names[entry.id]; name != "" && name != entry.original {
			if err := f.submitRename(rollbackCtx, entry.id, entry.original, entry.form); err != nil {
				rollbackErr = errors.Join(rollbackErr, fmt.Errorf("restoring %q: %w", entry.original, err))
			}
		}
	}
	restored, err := f.directoryRenameNames(rollbackCtx, attempted)
	if err != nil {
		return errors.Join(moveErr, rollbackErr, fmt.Errorf("checking directory move rollback: %w", err))
	}
	remaining := 0
	for _, entry := range attempted {
		if restored[entry.id] != entry.original {
			remaining++
		}
	}
	if remaining > 0 {
		return errors.Join(moveErr, rollbackErr, fmt.Errorf("directory move rollback could not restore %d of %d files", remaining, len(attempted)))
	}
	return fmt.Errorf("directory move rolled back: %w", moveErr)
}

func (f *Fs) directoryRenameNames(ctx context.Context, renames []directoryRename) (map[string]string, error) {
	names := make(map[string]string, len(renames))
	for _, entry := range renames {
		names[entry.id] = ""
	}
	remaining := len(names)
	err := f.scanFiles(ctx, func(file listedFile) bool {
		if name, ok := names[file.id]; ok && name == "" {
			names[file.id] = file.name
			remaining--
		}
		return remaining > 0
	})
	if err != nil {
		return nil, err
	}
	return names, nil
}

func (f *Fs) moveFile(ctx context.Context, id, filename string) error {
	form, err := f.client.fileEditSettings(ctx, id)
	if err != nil {
		return err
	}
	return f.renameFile(ctx, id, filename, form)
}

// renameFile renames a file and updates the cached listing.
func (f *Fs) renameFile(ctx context.Context, id, filename string, form url.Values) (err error) {
	defer func() {
		if err == nil {
			f.accountState().apply(listedFile{id: id, name: filename})
		} else {
			f.DirCacheFlush()
		}
	}()
	if err := f.submitRename(ctx, id, filename, form); err != nil {
		return err
	}
	// Laravel can return the same redirect when it rejects a field.
	if form, err := f.client.fileEditSettings(ctx, id); err == nil && form.Has("filename") {
		if form.Get("filename") != filename {
			return errors.New("dfiley did not store the requested filename")
		}
		return nil
	}
	name, found, err := f.fileNameByID(ctx, id)
	if err != nil {
		return fmt.Errorf("checking dfiley rename: %w", err)
	}
	if !found || name != filename {
		return errors.New("dfiley did not store the requested filename")
	}
	return nil
}

func (f *Fs) submitRename(ctx context.Context, id, filename string, form url.Values) error {
	form.Set("filename", filename)
	return f.client.fileForm(ctx, url.PathEscape(id)+"/update", form)
}

// fileEditSettings reads the values the site's edit form submits, so a move
// retains the existing sharing settings. They include the current filename if
// the form has it.
func (c *client) fileEditSettings(ctx context.Context, id string) (url.Values, error) {
	filePath := "/user/files/" + url.PathEscape(id)
	res, err := c.call(ctx, http.MethodGet, filePath+"/edit", nil, nil, false)
	if err != nil {
		if res != nil && res.StatusCode == http.StatusNotFound {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, fmt.Errorf("loading dfiley file edit form: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("loading dfiley file edit form: HTTP %d", res.StatusCode)
	}
	doc, err := html.Parse(res.Body)
	if err != nil {
		return nil, fmt.Errorf("reading dfiley file edit form: %w", err)
	}
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode || n.Data != "form" {
			continue
		}
		action, err := res.Request.URL.Parse(attr(n, "action"))
		if err != nil || action.Host != res.Request.URL.Host || action.Path != filePath+"/update" {
			continue
		}
		form := url.Values{}
		for field := range n.Descendants() {
			name := attr(field, "name")
			if field.Type != html.ElementNode || (name != "access_status" && name != "password" && name != "filename") || hasAttr(field, "disabled") {
				continue
			}
			switch field.Data {
			case "input":
				kind := attr(field, "type")
				if (kind != "radio" && kind != "checkbox") || hasAttr(field, "checked") {
					form.Set(name, attr(field, "value"))
				}
			case "select":
				for option := range field.Descendants() {
					if option.Type == html.ElementNode && option.Data == "option" && !hasAttr(option, "disabled") &&
						(!form.Has(name) || hasAttr(option, "selected")) {
						form.Set(name, attr(option, "value"))
					}
				}
			}
		}
		if status := form.Get("access_status"); status == "0" || status == "1" {
			return form, nil
		}
		break
	}
	return nil, errors.New("dfiley file edit form has no valid access setting")
}

func hasAttr(n *html.Node, key string) bool {
	return slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == key })
}
