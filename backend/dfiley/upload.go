package dfiley

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/rclone/rclone/fs"
)

// Put uploads a file, replacing the existing object at its path if present.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	o, err := f.put(ctx, in, src.Remote(), src.Size(), nil, options)
	if o == nil {
		return nil, err
	}
	return o, err
}

// Update replaces this object, keeping its current path even if src differs.
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	_, err := o.fs.put(ctx, in, o.remote, src.Size(), o, options)
	return err
}

func (f *Fs) put(ctx context.Context, in io.Reader, remote string, size int64, replace *Object, options []fs.OpenOption) (_ *Object, err error) {
	fullPath := path.Join(f.root, remote)
	filename := f.opt.Enc.FromStandardPath(fullPath)
	if utf8.RuneCountInString(filename) > 255 {
		return nil, errors.New("dfiley path exceeds 255 characters after encoding")
	}
	if remote == "" {
		return nil, fs.ErrorIsDir
	}
	if size < 0 {
		return nil, errors.New("dfiley uploads require a known size")
	}
	if size > maxFileSize {
		return nil, fmt.Errorf("dfiley upload exceeds the %d-byte file limit", maxFileSize)
	}
	chunkSize := int64(f.opt.ChunkSize)
	if chunkSize <= 0 {
		return nil, errors.New("dfiley chunk_size must be positive")
	}

	id, err := f.client.upload(ctx, in, size, chunkSize, options)
	if err != nil {
		f.DirCacheFlush()
		return nil, err
	}

	// Only publication needs serialization. Chunk transfers can run concurrently.
	f.publishMu.Lock()
	defer f.publishMu.Unlock()
	defer f.DirCacheFlush()
	published := false
	defer func() {
		if !published {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if cleanupErr := f.deleteFile(cleanupCtx, id); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("cleaning up upload %s: %w", id, cleanupErr))
			}
		}
	}()

	dirs, err := f.listDirectories(ctx)
	if err != nil {
		return nil, err
	}
	var oldID string
	if replace != nil {
		parent, name := path.Split(fullPath)
		dir := dirs[strings.TrimSuffix(parent, "/")]
		if dir == nil || !slices.ContainsFunc(dir.files, func(file listedFile) bool {
			return file.id == replace.id && file.name == name
		}) {
			return nil, fs.ErrorObjectNotFound
		}
		oldID = replace.id
	} else if old := findFile(dirs, fullPath); old != nil {
		oldID = old.id
	} else if dirs[fullPath] != nil {
		return nil, fs.ErrorIsDir
	}

	form := url.Values{"filename": {filename}, "access_status": {"0"}, "password": {""}}
	if err := f.client.fileForm(ctx, id, "update", form); err != nil {
		return nil, fmt.Errorf("renaming dfiley upload: %w", err)
	}
	// The form redirects even when Laravel rejects a field. Check the stored
	// name before deleting the original.
	name, found, err := f.fileNameByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("checking dfiley rename: %w", err)
	}
	if !found || name != filename {
		return nil, errors.New("dfiley did not store the requested filename")
	}
	published = true
	o := &Object{fs: f, remote: remote, id: id, size: size}
	if oldID != "" {
		if err := f.deleteFile(ctx, oldID); err != nil {
			return o, fmt.Errorf("uploaded replacement %s, but deleting original %s failed: %w", id, oldID, err)
		}
	}
	if replace != nil {
		replace.id = id
		replace.size = size
	}
	return o, nil
}

func (c *client) upload(ctx context.Context, in io.Reader, size, chunkSize int64, options []fs.OpenOption) (string, error) {
	randomID, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	uploadID := randomID.String()
	filename := "rclone-" + uploadID + ".bin"
	chunks := max(1, 1+(size-1)/chunkSize)
	headers := make(http.Header)
	fs.OpenOptionAddHTTPHeaders(headers, options)
	headers.Set("Accept", "application/json")
	headers.Set("X-Requested-With", "XMLHttpRequest")

	// Keep one multipart body in memory so the client can replay it on retry.
	var body bytes.Buffer
	body.Grow(int(min(size, chunkSize)) + 1024)
	for index := int64(0); index < chunks; index++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		offset := index * chunkSize
		last := index == chunks-1
		body.Reset()
		mp := multipart.NewWriter(&body)
		for _, field := range [][2]string{
			{"dzuuid", uploadID},
			{"dzchunkindex", strconv.FormatInt(index, 10)},
			{"dztotalfilesize", strconv.FormatInt(size, 10)},
			{"dzchunksize", strconv.FormatInt(chunkSize, 10)},
			{"dztotalchunkcount", strconv.FormatInt(chunks, 10)},
			{"dzchunkbyteoffset", strconv.FormatInt(offset, 10)},
			{"size", strconv.FormatInt(size, 10)},
			{"password", ""},
			{"upload_auto_delete", "0"},
		} {
			if err := mp.WriteField(field[0], field[1]); err != nil {
				return "", err
			}
		}
		part, err := mp.CreateFormFile("file", filename)
		if err != nil {
			return "", err
		}
		if _, err := io.CopyN(part, in, min(chunkSize, size-offset)); err != nil {
			return "", fmt.Errorf("reading upload chunk %d/%d: %w", index+1, chunks, err)
		}
		if last {
			var extra [1]byte
			if n, err := io.ReadFull(in, extra[:]); n != 0 {
				return "", errors.New("source is larger than its declared upload size")
			} else if err != io.EOF {
				return "", fmt.Errorf("checking end of upload: %w", err)
			}
		}
		if err := mp.Close(); err != nil {
			return "", err
		}
		headers.Set("Content-Type", mp.FormDataContentType())
		id, err := c.uploadChunk(ctx, headers, body.Bytes(), last)
		if err != nil {
			return "", fmt.Errorf("uploading chunk %d/%d of %s: %w", index+1, chunks, filename, err)
		}
		if last {
			return id, nil
		}
	}
	return "", errors.New("dfiley upload did not send a final chunk")
}

func (c *client) uploadChunk(ctx context.Context, headers http.Header, body []byte, last bool) (string, error) {
	res, err := c.call(ctx, http.MethodPost, "/upload", headers, body, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", res.StatusCode)
	}
	var result struct {
		Type       string `json:"type"`
		DownloadID string `json:"download_id"`
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&result)
	if !last && err == io.EOF {
		return "", nil
	}
	if err != nil {
		return "", errors.New("invalid dfiley upload response")
	}
	if result.Type != "success" {
		return "", errors.New("dfiley rejected the upload chunk")
	}
	if !last {
		return "", nil
	}
	id, ok := strings.CutPrefix(result.DownloadID, "download_")
	if !ok || !fileIDPattern.MatchString(id) {
		return "", errors.New("dfiley upload response has no valid file ID")
	}
	return id, nil
}

func (c *client) fileForm(ctx context.Context, id, action string, form url.Values) error {
	headers := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
	res, err := c.call(ctx, http.MethodPost, "/user/files/"+url.PathEscape(id)+"/"+action, headers, []byte(form.Encode()), false)
	if err != nil {
		if res != nil && res.StatusCode == http.StatusNotFound {
			return fs.ErrorObjectNotFound
		}
		return err
	}
	defer func() { _ = res.Body.Close() }()
	location, err := res.Location()
	if res.StatusCode != http.StatusFound || err != nil || location.Host != res.Request.URL.Host ||
		location.Scheme != res.Request.URL.Scheme || location.Path != "/user/files" {
		return fmt.Errorf("unexpected dfiley %s response: HTTP %d", action, res.StatusCode)
	}
	return nil
}

func (f *Fs) deleteFile(ctx context.Context, id string) error {
	err := f.client.fileForm(ctx, id, "delete", url.Values{"_method": {"DELETE"}})
	if errors.Is(err, fs.ErrorObjectNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_, found, err := f.fileNameByID(ctx, id)
	if err == nil && found {
		return errors.New("dfiley still lists the file after deletion")
	}
	return err
}

func (f *Fs) fileNameByID(ctx context.Context, id string) (string, bool, error) {
	for page := 1; ; page++ {
		files, next, err := f.listPage(ctx, page)
		if err != nil {
			return "", false, err
		}
		for _, file := range files {
			if file.id == id {
				return file.name, true, nil
			}
		}
		if next == 0 {
			return "", false, nil
		}
		if next != page+1 {
			return "", false, fmt.Errorf("unexpected dfiley listing page %d after %d", next, page)
		}
	}
}
