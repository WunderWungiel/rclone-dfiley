package dfiley

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
)

// Open streams the file, creating a fresh download link for every read.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	headers := make(http.Header)
	// The size may be unknown. Let storage resolve suffixes and range ends.
	fs.OpenOptionAddHTTPHeaders(headers, options)
	res, err := o.fs.client.download(ctx, o.id, headers)
	if err != nil {
		return nil, err
	}
	// A full read of a known size exposes an error page sent in place of the file.
	if res.StatusCode == http.StatusOK && o.size >= 0 && res.ContentLength >= 0 && res.ContentLength != o.size {
		_ = res.Body.Close()
		return nil, fmt.Errorf("dfiley storage sent %d bytes for a %d-byte file", res.ContentLength, o.size)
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
	res, err := c.openLink(ctx, link)
	if err != nil {
		return "", fmt.Errorf("resolving dfiley download link: %w", err)
	}
	_ = res.Body.Close()
	if res.StatusCode < 300 || res.StatusCode >= 400 {
		return "", fmt.Errorf("resolving dfiley download link: unexpected HTTP status %d", res.StatusCode)
	}
	location, err := res.Location()
	if err != nil {
		return "", errors.New("dfiley download redirect has no valid location")
	}
	// Files are served by external storage. A redirect within the site leads
	// to a web page, which must not be taken for the file's content.
	if c.onSite(location) {
		return "", fmt.Errorf("dfiley redirected the download to its page %q instead of storage", location.Path)
	}
	return location.String(), nil
}

func (c *client) onSite(u *url.URL) bool {
	base, err := url.Parse(c.baseURL)
	return err == nil && strings.EqualFold(u.Host, base.Host)
}

// openLink requests a download link. Private files require the logged-in
// session, which is only ever sent to the site itself.
func (c *client) openLink(ctx context.Context, link string) (*http.Response, error) {
	path, ok := strings.CutPrefix(link, c.baseURL)
	if !ok || !strings.HasPrefix(path, "/") {
		return c.downloadGet(ctx, link, nil, http.StatusMovedPermanently, http.StatusFound,
			http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect)
	}
	res, err := c.call(ctx, http.MethodGet, path, nil, nil, false)
	if err != nil {
		return nil, hideURL(err)
	}
	return res, nil
}

// hideURL drops the URL that http.Client puts in its errors, as download and
// upload links are temporary credentials.
func hideURL(err error) error {
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		return requestErr.Err
	}
	return err
}

func (c *client) createDownload(ctx context.Context, id string) (string, error) {
	headers := http.Header{
		"Accept":           {"application/json"},
		"X-Requested-With": {"XMLHttpRequest"},
	}
	res, err := c.call(ctx, http.MethodPost, "/"+url.PathEscape(id)+"/download/create", headers, nil, true)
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
		siteMessage
		Type string `json:"type"`
		Link string `json:"download_link"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&result); err != nil {
		return "", errors.New("invalid download response")
	}
	if result.Type != "success" || result.Link == "" {
		return "", result.wrap(errors.New("download response did not contain a link"))
	}
	link, err := url.Parse(result.Link)
	if err != nil {
		return "", errors.New("invalid dfiley download link")
	}
	// The route accepts one filename segment even when create returns the
	// entire virtual path. The file ID and token still select the object.
	parts := strings.SplitN(link.Path, "/", 5)
	if len(parts) == 5 && parts[1] == "download" && parts[2] == id && strings.Contains(parts[4], "/") {
		parts[4] = path.Base(parts[4])
		link.Path = strings.Join(parts, "/")
		link.RawPath = ""
	}
	return link.String(), nil
}

// downloadGet reads from external storage, without the session's cookies.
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
			err = hideURL(err)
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
