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

	unlock := f.lockPublication()
	defer unlock()
	f.DirCacheFlush()
	dirs, err := f.listDirectories(ctx)
	if err != nil {
		return nil, err
	}
	moved := &Object{fs: f, remote: remote, id: o.id, size: o.size}
	if file := findFile(dirs, fullPath); file != nil {
		if file.id == o.id {
			return moved, nil
		}
		if fullPath != path.Join(o.fs.root, o.remote) {
			return nil, fmt.Errorf("dfiley file %q already exists", fullPath)
		}
	}
	if dirs[fullPath] != nil {
		return nil, fs.ErrorIsDir
	}
	currentName, found, err := f.fileNameByID(ctx, o.id)
	if err != nil {
		return nil, err
	}
	if found && currentName == filename {
		return moved, nil
	}
	if !found || f.opt.Enc.ToStandardPath(currentName) != path.Join(o.fs.root, o.remote) {
		return nil, fs.ErrorObjectNotFound
	}

	defer f.DirCacheFlush()
	if o.fs != f {
		defer o.fs.DirCacheFlush()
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

	type rename struct {
		id       string
		source   string
		filename string
	}
	var renames []rename
	for dir, listing := range dirs {
		if dir != srcPath && !strings.HasPrefix(dir, srcPath+"/") {
			continue
		}
		dstDir := dstPath + strings.TrimPrefix(dir, srcPath)
		for _, file := range listing.files {
			fullPath := path.Join(dstDir, file.name)
			filename, err := f.encodedFilename(fullPath)
			if err != nil {
				return fmt.Errorf("moving to %q: %w", fullPath, err)
			}
			renames = append(renames, rename{file.id, path.Join(dir, file.name), filename})
		}
	}
	slices.SortFunc(renames, func(a, b rename) int {
		return strings.Compare(a.source, b.source)
	})
	defer f.DirCacheFlush()
	if srcFs != f {
		defer srcFs.DirCacheFlush()
	}
	for i, entry := range renames {
		if err := f.moveFile(ctx, entry.id, entry.filename); err != nil {
			return fmt.Errorf("directory move stopped at %q after confirming %d of %d renames: %w", entry.source, i, len(renames), err)
		}
	}
	return nil
}

func (f *Fs) moveFile(ctx context.Context, id, filename string) error {
	form, err := f.client.fileEditSettings(ctx, id)
	if err != nil {
		return err
	}
	return f.renameFile(ctx, id, filename, form)
}

func (f *Fs) renameFile(ctx context.Context, id, filename string, form url.Values) error {
	form.Set("filename", filename)
	if err := f.client.fileForm(ctx, url.PathEscape(id)+"/update", form); err != nil {
		return err
	}
	// Laravel can return the same redirect when it rejects a field.
	name, found, err := f.fileNameByID(ctx, id)
	if err != nil {
		return fmt.Errorf("checking dfiley rename: %w", err)
	}
	if !found || name != filename {
		return errors.New("dfiley did not store the requested filename")
	}
	return nil
}

// fileEditSettings reads the values the site's edit form submits along
// with the new name, so a move retains the existing sharing settings.
func (c *client) fileEditSettings(ctx context.Context, id string) (url.Values, error) {
	filePath := "/user/files/" + url.PathEscape(id)
	res, err := c.call(ctx, http.MethodGet, filePath+"/edit", nil, nil, false)
	if err != nil {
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
			if field.Type != html.ElementNode || (name != "access_status" && name != "password") || hasAttr(field, "disabled") {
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
