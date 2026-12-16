package dfiley

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
)

// Open streams the file, creating a fresh download link for every read.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	headers := make(http.Header)
	// Listing sizes are rounded. Let storage resolve suffixes and range ends.
	fs.OpenOptionAddHTTPHeaders(headers, options)
	res, err := o.fs.client.download(ctx, o.id, headers)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

func (c *client) download(ctx context.Context, id string, headers http.Header) (*http.Response, error) {
	location, err := c.downloadURL(ctx, id)
	if err != nil {
		return nil, err
	}
	wantStatus := http.StatusOK
	if headers.Get("Range") != "" {
		wantStatus = http.StatusPartialContent
	}
	res, err := c.downloadGet(ctx, location, headers, wantStatus)
	if err != nil {
		return nil, fmt.Errorf("reading dfiley storage: %w", err)
	}
	return res, nil
}

func (c *client) downloadURL(ctx context.Context, id string) (string, error) {
	link, err := c.createDownload(ctx, id)
	if err != nil {
		return "", fmt.Errorf("creating dfiley download: %w", err)
	}
	res, err := c.downloadGet(ctx, link, nil, http.StatusFound)
	if err != nil {
		return "", fmt.Errorf("resolving dfiley download link: %w", err)
	}
	location, err := res.Location()
	_ = res.Body.Close()
	if err != nil {
		return "", errors.New("dfiley download redirect has no valid location")
	}
	return location.String(), nil
}

func (c *client) createDownload(ctx context.Context, id string) (string, error) {
	headers := http.Header{
		"Accept":           {"application/json"},
		"X-Requested-With": {"XMLHttpRequest"},
	}
	res, err := c.call(ctx, http.MethodPost, "/"+url.PathEscape(id)+"/download/create", headers, nil, false)
	if err != nil {
		if res != nil && res.StatusCode == http.StatusNotFound {
			return "", fs.ErrorObjectNotFound
		}
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", res.StatusCode)
	}
	var result struct {
		Type string `json:"type"`
		Link string `json:"download_link"`
	}
	if err := json.NewDecoder(res.Body).Decode(&result); err != nil {
		return "", errors.New("invalid download response")
	}
	if result.Type != "success" || result.Link == "" {
		return "", errors.New("download response did not contain a link")
	}
	return result.Link, nil
}

// Handling the redirect explicitly keeps the download link out of Referer headers.
func (c *client) downloadGet(ctx context.Context, link string, headers http.Header, wantStatus ...int) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil || req.URL.Host == "" || req.URL.User != nil ||
		(req.URL.Scheme != "https" && req.URL.Scheme != "http") {
		return nil, errors.New("invalid download URL")
	}
	if headers != nil {
		req.Header = headers.Clone()
	}
	var res *http.Response
	err = c.pacer.Call(func() (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var err error
		res, err = c.downloadHTTP.Do(req.Clone(ctx))
		if err != nil {
			// http.Client errors include the temporary signed URL.
			var requestErr *url.Error
			if errors.As(err, &requestErr) {
				err = requestErr.Err
			}
			return ctx.Err() == nil && fserrors.ShouldRetry(err), err
		}
		if !slices.Contains(wantStatus, res.StatusCode) {
			_ = res.Body.Close()
			return fserrors.ShouldRetryHTTP(res, retryStatusCodes), fmt.Errorf("unexpected HTTP status %d", res.StatusCode)
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
