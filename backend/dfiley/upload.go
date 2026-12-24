package dfiley

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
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
	filename, err := f.encodedFilename(fullPath)
	if err != nil {
		return nil, err
	}
	if remote == "" {
		return nil, fs.ErrorIsDir
	}
	if size < 0 {
		return nil, errors.New("dfiley uploads require a known size")
	}
	if size == 0 {
		return nil, fs.ErrorCantUploadEmptyFiles
	}
	if size > maxFileSize {
		return nil, fmt.Errorf("dfiley upload exceeds the %d-byte file limit", maxFileSize)
	}

	id, err := f.client.upload(ctx, in, size, options)
	var finalErr *finalChunkError
	if err != nil && !errors.As(err, &finalErr) {
		return nil, err
	}

	published := false
	defer func() {
		if published {
			f.sizeCache.put(ctx, id, size)
		}
	}()
	// Only publication needs serialization. Chunk transfers can run concurrently.
	unlock := f.lockPublication()
	defer unlock()
	f.DirCacheFlush()
	defer f.DirCacheFlush()
	if finalErr != nil {
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		id, err = f.findTemporaryUpload(checkCtx, finalErr.filename)
		cancel()
		if err != nil {
			return nil, errors.Join(finalErr, err)
		}
		if id == "" {
			return nil, finalErr
		}
	}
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
	if err := checkFileAncestors(dirs, fullPath); err != nil {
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

	form := url.Values{"access_status": {"0"}, "password": {""}}
	if err := f.renameFile(ctx, id, filename, form); err != nil {
		return nil, fmt.Errorf("renaming dfiley upload: %w", err)
	}
	o := &Object{fs: f, remote: remote, id: id, size: size}
	if oldID != "" {
		if err := f.deleteFile(ctx, oldID); err != nil {
			if errors.Is(err, errFileStillListed) {
				return nil, fmt.Errorf("deleting original %s failed: %w", oldID, err)
			}
			// Keep the replacement when we cannot confirm that the original
			// still exists.
			published = true
			return o, fmt.Errorf("uploaded replacement %s, but deleting original %s failed: %w", id, oldID, err)
		}
	}
	published = true
	if replace != nil {
		replace.id = id
		replace.size = size
	}
	return o, nil
}

type finalChunkError struct {
	filename string
	err      error
}

func (e *finalChunkError) Error() string { return e.err.Error() }
func (e *finalChunkError) Unwrap() error { return e.err }

// findTemporaryUpload can recover an upload committed before the final
// response failed. Only a unique match for this upload's random name is safe.
func (f *Fs) findTemporaryUpload(ctx context.Context, filename string) (string, error) {
	var id string
	ambiguous := false
	err := f.scanFiles(ctx, func(file listedFile) bool {
		if file.name != filename {
			return true
		}
		if id != "" && file.id != id {
			ambiguous = true
			return false
		}
		id = file.id
		return true
	})
	if err != nil {
		return "", fmt.Errorf("locating temporary upload: %w", err)
	}
	if ambiguous {
		return "", errors.New("multiple files match the temporary upload name")
	}
	return id, nil
}

// directUploadStart is the response from POST /upload/direct. The site
// creates an S3 multipart upload and returns presigned PUT URLs for its parts.
// Numbers may be quoted, as they are in the page's uploadConfig.
type directUploadStart struct {
	siteMessage
	Type     string      `json:"type"`
	Token    string      `json:"token"`
	PartSize json.Number `json:"part_size"`
	Parts    []struct {
		PartNumber json.Number `json:"part_number"`
		URL        string      `json:"url"`
	} `json:"parts"`
}

type directUploadPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
}

func (c *client) upload(ctx context.Context, in io.Reader, size int64, options []fs.OpenOption) (string, error) {
	randomID, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	uploadID := randomID.String()
	filename := "rclone-" + uploadID + ".bin"

	headers := make(http.Header)
	fs.OpenOptionAddHTTPHeaders(headers, options)
	headers.Set("Accept", "application/json")
	headers.Set("X-Requested-With", "XMLHttpRequest")
	headers.Set("Referer", c.baseURL+"/user/files")
	postHeaders := headers.Clone()
	postHeaders.Set("Content-Type", "application/x-www-form-urlencoded")

	form := url.Values{
		"name":               {filename},
		"size":               {strconv.FormatInt(size, 10)},
		"password":           {""},
		"upload_auto_delete": {"0"},
	}
	startRes, err := c.call(ctx, http.MethodPost, "/upload/direct", postHeaders, []byte(form.Encode()), false)
	if err != nil {
		return "", fmt.Errorf("starting direct upload: %w", err)
	}
	defer func() { _ = startRes.Body.Close() }()
	if startRes.StatusCode != http.StatusOK {
		return "", fmt.Errorf("starting direct upload: HTTP %d", startRes.StatusCode)
	}
	var start directUploadStart
	if err := json.NewDecoder(io.LimitReader(startRes.Body, 4<<20)).Decode(&start); err != nil {
		return "", errors.New("invalid dfiley direct upload response")
	}
	if start.Type != "success" {
		return "", start.wrap(errors.New("dfiley rejected the upload"))
	}
	partSize, err := start.PartSize.Int64()
	if err != nil || partSize <= 0 || start.Token == "" || len(start.Parts) == 0 {
		return "", errors.New("dfiley direct upload response is missing its token, part size or parts")
	}
	partURLs := make(map[int64]string, len(start.Parts))
	for _, part := range start.Parts {
		number, err := part.PartNumber.Int64()
		if err != nil || number <= 0 || part.URL == "" || partURLs[number] != "" {
			return "", errors.New("invalid dfiley direct upload parts")
		}
		partURLs[number] = part.URL
	}
	chunks := 1 + (size-1)/partSize
	if int64(len(start.Parts)) != chunks {
		return "", errors.New("dfiley direct upload returned a wrong number of parts")
	}

	// Abort an incomplete multipart upload if a part fails. Do not abort once
	// completion has been requested, as its response may have been lost after
	// the site committed the file.
	abort := true
	defer func() {
		if abort {
			c.abortDirectUpload(ctx, start.Token)
		}
	}()

	buf := make([]byte, min(partSize, size))
	completed := make([]directUploadPart, 0, chunks)
	for index := int64(1); index <= chunks; index++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		offset := (index - 1) * partSize
		n := min(partSize, size-offset)
		if _, err := io.ReadFull(in, buf[:n]); err != nil {
			return "", fmt.Errorf("reading upload part %d/%d of %s: %w", index, chunks, filename, err)
		}
		if index == chunks {
			var extra [1]byte
			if n, err := io.ReadFull(in, extra[:]); n != 0 {
				return "", errors.New("source is larger than its declared upload size")
			} else if err != io.EOF {
				return "", fmt.Errorf("checking end of upload: %w", err)
			}
		}
		etag, err := c.uploadPart(ctx, partURLs[index], buf[:n])
		if err != nil {
			return "", fmt.Errorf("uploading part %d/%d of %s: %w", index, chunks, filename, err)
		}
		completed = append(completed, directUploadPart{PartNumber: int(index), ETag: etag})
	}
	partsJSON, err := json.Marshal(completed)
	if err != nil {
		return "", err
	}
	completeForm := url.Values{"token": {start.Token}, "parts": {string(partsJSON)}}
	abort = false
	res, err := c.call(ctx, http.MethodPost, "/upload/direct/complete", postHeaders, []byte(completeForm.Encode()), false)
	if err != nil {
		return "", &finalChunkError{filename: filename, err: fmt.Errorf("completing upload %s: %w", filename, err)}
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", &finalChunkError{filename: filename, err: fmt.Errorf("completing upload %s: HTTP %d", filename, res.StatusCode)}
	}
	var result struct {
		siteMessage
		Type       string `json:"type"`
		DownloadID string `json:"download_id"`
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&result)
	if err != nil {
		return "", &finalChunkError{filename: filename, err: errors.New("invalid dfiley upload response")}
	}
	if result.Type != "success" {
		return "", &finalChunkError{filename: filename, err: result.wrap(errors.New("dfiley rejected the upload"))}
	}
	id, ok := strings.CutPrefix(result.DownloadID, "download_")
	if !ok || !fileIDPattern.MatchString(id) {
		return "", &finalChunkError{filename: filename, err: errors.New("dfiley upload response has no valid file ID")}
	}
	return id, nil
}

// uploadPart sends one part directly to the presigned storage URL. The URL is
// signed only for the host header, so no session credentials are sent.
func (c *client) uploadPart(ctx context.Context, link string, data []byte) (string, error) {
	parsed, err := url.Parse(link)
	if err != nil || parsed.Host == "" || parsed.User != nil ||
		(parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", errors.New("invalid upload URL")
	}
	var res *http.Response
	err = c.pacer.Call(func() (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, link, bytes.NewReader(data))
		if err != nil {
			return false, err
		}
		res, err = c.downloadHTTP.Do(req)
		if err != nil {
			err = hideURL(err)
			return ctx.Err() == nil && fserrors.ShouldRetry(err), err
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			_ = res.Body.Close()
			return fserrors.ShouldRetryHTTP(res, retryStatusCodes), fmt.Errorf("upload part returned HTTP %d", res.StatusCode)
		}
		return false, nil
	})
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
	etag := res.Header.Get("ETag")
	if etag == "" {
		return "", errors.New("upload part response has no ETag")
	}
	return etag, nil
}

func (c *client) abortDirectUpload(ctx context.Context, token string) {
	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	headers := http.Header{
		"Content-Type":     {"application/x-www-form-urlencoded"},
		"Accept":           {"application/json"},
		"X-Requested-With": {"XMLHttpRequest"},
		"Referer":          {c.baseURL + "/user/files"},
	}
	form := url.Values{"token": {token}}
	res, err := c.call(abortCtx, http.MethodPost, "/upload/direct/abort", headers, []byte(form.Encode()), false)
	if err == nil && res != nil {
		_ = res.Body.Close()
	}
}
