package dfiley

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/rclone/rclone/fs"
	"golang.org/x/sync/errgroup"
)

func (o *Object) fetchSize(ctx context.Context) error {
	if !o.fs.opt.ExactSize {
		return nil
	}
	if size, ok := o.fs.sizeCache.get(ctx, o.id); ok {
		o.size = size
		return nil
	}
	size, err := o.fs.client.probeSize(ctx, o.id)
	if errors.Is(err, fs.ErrorObjectNotFound) {
		// A missing route looks the same as a missing file. Hiding a file that
		// still exists could make a sync delete its copy elsewhere.
		_, found, scanErr := o.fs.fileNameByID(ctx, o.id)
		if scanErr != nil {
			return fmt.Errorf("checking whether %q still exists: %w", o.remote, scanErr)
		}
		if found {
			return fmt.Errorf("getting exact size of %q: dfiley lists the file but its download endpoint returned HTTP 404", o.remote)
		}
		o.fs.DirCacheFlush()
		return fs.ErrorObjectNotFound
	}
	if err != nil {
		return fmt.Errorf("getting exact size of %q: %w", o.remote, err)
	}
	o.fs.sizeCache.put(ctx, o.id, size)
	o.size = size
	return nil
}

// fetchSizes resolves only the objects in the directory being returned.
func (f *Fs) fetchSizes(ctx context.Context, objects []*Object) error {
	if !f.opt.ExactSize || len(objects) == 0 {
		return nil
	}
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(max(fs.GetConfig(ctx).Checkers, 1))
	for i, o := range objects {
		if groupCtx.Err() != nil {
			break
		}
		group.Go(func() error {
			err := o.fetchSize(groupCtx)
			if err == fs.ErrorObjectNotFound {
				objects[i] = nil
				return nil
			}
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}

// probeSize reads the total from storage's response to a one-byte ranged GET.
func (c *client) probeSize(ctx context.Context, id string) (int64, error) {
	link, err := c.downloadURL(ctx, id)
	if err != nil {
		return 0, err
	}
	headers := http.Header{"Range": {"bytes=0-0"}, "Accept-Encoding": {"identity"}}
	res, err := c.downloadGet(ctx, link, headers,
		http.StatusPartialContent, http.StatusOK, http.StatusRequestedRangeNotSatisfiable)
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Body.Close() }()

	contentRange := res.Header.Get("Content-Range")
	switch res.StatusCode {
	case http.StatusPartialContent:
		if total, ok := strings.CutPrefix(contentRange, "bytes 0-0/"); ok {
			if size, err := strconv.ParseUint(total, 10, 63); err == nil && size > 0 {
				// Drain only the byte requested so a misbehaving server cannot
				// turn a size lookup into a full download.
				_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1))
				return int64(size), nil
			}
		}
	case http.StatusRequestedRangeNotSatisfiable:
		if contentRange == "bytes */0" {
			return 0, nil
		}
	case http.StatusOK:
		if res.ContentLength == 0 && contentRange == "" {
			return 0, nil
		}
	}
	return 0, fmt.Errorf("storage returned no exact size for bytes=0-0 (HTTP %d)", res.StatusCode)
}
