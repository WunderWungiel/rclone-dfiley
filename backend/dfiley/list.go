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
	"golang.org/x/net/html"
)

// maxRepeatedPages bounds a scan if the site stops honouring page numbers.
// A single repeated page can come from files added during the scan.
const maxRepeatedPages = 3

// scanConcurrency is how many listing pages to request at once. Every upload
// scans the whole account, which has to fit in restic's request timeout. The
// pacer still limits the request rate.
const scanConcurrency = 4

// listPageSize is how many files the site shows on a page.
const listPageSize = 20

var (
	fileIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	// checkboxIDPattern is strict because cards could gain other checkboxes.
	checkboxIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{15}$`)
	editPathPattern   = regexp.MustCompile(`^/user/files/([A-Za-z0-9_-]+)/edit$`)
)

type listedFile struct {
	id   string
	name string
	// rawName is the account filename before decoding and splitting it.
	rawName string
}

type directory struct {
	children []string
	files    []listedFile
}

// List returns the immediate children of a virtual directory.
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	dirs, err := f.listDirectories(ctx)
	if err != nil {
		return nil, err
	}
	listing := dirs[path.Join(f.root, dir)]
	if listing == nil {
		return nil, fs.ErrorDirNotFound
	}

	entries := make(fs.DirEntries, 0, len(listing.children)+len(listing.files))
	for _, child := range listing.children {
		entries = append(entries, fs.NewDir(path.Join(dir, child), time.Time{}))
	}
	objects := make([]*Object, 0, len(listing.files))
	for _, file := range listing.files {
		objects = append(objects, f.object(path.Join(dir, file.name), file))
	}
	if err := f.fetchSizes(ctx, objects); err != nil {
		return nil, err
	}
	for _, o := range objects {
		if o != nil {
			entries = append(entries, o)
		}
	}
	return entries, nil
}

// NewObject looks up a file by its path relative to the configured root.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	dirs, err := f.listDirectories(ctx)
	if err != nil {
		return nil, err
	}
	fullPath := path.Join(f.root, remote)
	if file := findFile(dirs, fullPath); file != nil {
		o := f.object(remote, *file)
		if err := o.fetchSize(ctx); err != nil {
			return nil, err
		}
		return o, nil
	}
	if dirs[fullPath] != nil {
		return nil, fs.ErrorIsDir
	}
	return nil, fs.ErrorObjectNotFound
}

func findFile(dirs map[string]*directory, fullPath string) *listedFile {
	parent, name := path.Split(fullPath)
	if dir := dirs[strings.TrimSuffix(parent, "/")]; dir != nil {
		for i := range dir.files {
			if dir.files[i].name == name {
				return &dir.files[i]
			}
		}
	}
	return nil
}

// hasFile reports whether the file with this ID is listed at fullPath, which
// can have several files.
func hasFile(dirs map[string]*directory, fullPath, id string) bool {
	parent, name := path.Split(fullPath)
	dir := dirs[strings.TrimSuffix(parent, "/")]
	return dir != nil && slices.ContainsFunc(dir.files, func(file listedFile) bool {
		return file.id == id && file.name == name
	})
}

func checkFileAncestors(dirs map[string]*directory, fullPath string) error {
	for parent := path.Dir(fullPath); parent != "." && parent != "/"; parent = path.Dir(parent) {
		if findFile(dirs, parent) != nil {
			return fmt.Errorf("dfiley path component %q: %w", parent, fs.ErrorIsFile)
		}
	}
	return nil
}

func (f *Fs) object(remote string, file listedFile) *Object {
	// The size stays unknown unless fetchSize finds the exact one.
	return &Object{fs: f, remote: remote, id: file.id, size: -1}
}

// DirCacheFlush invalidates cached listings across all roots of this account.
func (f *Fs) DirCacheFlush() {
	f.accountState().flush()
}

func (f *Fs) listDirectories(ctx context.Context) (map[string]*directory, error) {
	return f.directories(ctx, directoryCacheTTL)
}

// directories returns the virtual directory tree, from a listing no older
// than maxAge. Readers can use a returned tree without holding dirsMu.
func (f *Fs) directories(ctx context.Context, maxAge time.Duration) (map[string]*directory, error) {
	files, version, err := f.accountFiles(ctx, maxAge)
	if err != nil {
		return nil, err
	}
	f.dirsMu.Lock()
	defer f.dirsMu.Unlock()
	if f.dirs == nil || f.dirsVersion != version {
		f.dirs, f.dirsVersion = f.buildDirectories(files), version
	}
	return f.dirs, nil
}

func (f *Fs) buildDirectories(files []listedFile) map[string]*directory {
	dirs := map[string]*directory{"": {}}
	for _, file := range files {
		name := f.opt.Enc.ToStandardPath(file.name)
		parts := strings.Split(name, "/")
		// Empty components have no representation in an rclone path.
		// Skip them rather than collapsing them onto a different file.
		if slices.Contains(parts, "") {
			fs.Logf(f, "Cannot list file %q because its name contains an empty path component", file.name)
			continue
		}
		parent := ""
		for _, child := range parts[:len(parts)-1] {
			fullPath := path.Join(parent, child)
			if dirs[fullPath] == nil {
				dirs[fullPath] = &directory{}
				dirs[parent].children = append(dirs[parent].children, child)
			}
			parent = fullPath
		}
		file.rawName = file.name
		file.name = parts[len(parts)-1]
		dirs[parent].files = append(dirs[parent].files, file)
	}
	return dirs
}

type listResult struct {
	files []listedFile
	pager listPager
	err   error
}

// scanFiles reads the account listing directly, visiting files in listing
// order. Returning false stops the scan.
func (f *Fs) scanFiles(ctx context.Context, visit func(listedFile) bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // drops the pages requested ahead
	pending := make(map[int]chan listResult)
	request := func(page int) {
		if pending[page] != nil {
			return
		}
		result := make(chan listResult, 1)
		pending[page] = result
		go func() {
			files, pager, err := f.listPage(ctx, page)
			result <- listResult{files, pager, err}
		}()
	}
	last := 0 // highest page number that the pager has shown
	seen := make(map[string]bool)
	repeats := 0
	for page, guess := 1, false; ; page++ {
		request(page)
		for ahead := page + 1; ahead < page+scanConcurrency && ahead <= last; ahead++ {
			request(ahead)
		}
		result := <-pending[page]
		delete(pending, page)
		if result.err != nil {
			return fmt.Errorf("listing dfiley files page %d: %w", page, result.err)
		}
		files, next := result.files, result.pager.next
		last = max(last, result.pager.last)
		known := len(seen)
		for _, file := range files {
			seen[file.id] = true
			if !visit(file) {
				return nil
			}
		}
		if len(seen) > known {
			repeats = 0
		} else if repeats++; guess {
			return nil
		} else if repeats >= maxRepeatedPages {
			return errors.New("dfiley listing keeps repeating the same files")
		}
		if next == 0 {
			// A full last page can also mean that the pager was not
			// recognised, which would silently hide the remaining files.
			if len(files) < listPageSize {
				return nil
			}
			next, guess = page+1, true
		} else {
			guess = false
		}
		if next != page+1 {
			return fmt.Errorf("unexpected dfiley listing page %d after page %d", next, page)
		}
	}
}

func (f *Fs) fileNameByID(ctx context.Context, id string) (string, bool, error) {
	var name string
	err := f.scanFiles(ctx, func(file listedFile) bool {
		if file.id != id {
			return true
		}
		name = file.name
		return false
	})
	return name, name != "", err
}

func (f *Fs) listPage(ctx context.Context, page int) ([]listedFile, listPager, error) {
	res, err := f.client.call(ctx, http.MethodGet, "/user/files?page="+strconv.Itoa(page), nil, nil, false)
	if err != nil {
		return nil, listPager{}, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, listPager{}, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return parseListPage(res.Body, page)
}

// listPager holds the next page's number, or 0 on the last page, and the
// highest page number after this one that the pager links to, if any.
type listPager struct {
	next, last int
}

// parseListPage returns the files on a page and where to continue. Markup it
// does not recognise is an error, because missing files look like deleted
// ones to rclone.
func parseListPage(r io.Reader, page int) ([]listedFile, listPager, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, listPager{}, err
	}
	var files []listedFile
	var pager listPager
	var empty bool
	linked := make(map[string]bool)
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		if n.Data == "a" {
			href, err := url.Parse(attr(n, "href"))
			if err == nil {
				if match := editPathPattern.FindStringSubmatch(href.Path); match != nil {
					linked[match[1]] = true
				}
				number, err := strconv.Atoi(href.Query().Get("page"))
				if err == nil && number > page && (href.Path == "" || href.Path == "/user/files") {
					pager.last = max(pager.last, number)
				}
			}
		}
		switch {
		case hasClass(n, "filemanager-file"):
			file, err := parseFileCard(n)
			if err != nil {
				return nil, listPager{}, err
			}
			files = append(files, file)
		case hasClass(n, "empty"):
			empty = true
		case n.Data == "a" && hasClass(n, "page-link") && attr(n, "rel") == "next":
			href, err := url.Parse(attr(n, "href"))
			if err != nil {
				return nil, listPager{}, fmt.Errorf("invalid dfiley pagination link")
			}
			pager.next, err = strconv.Atoi(href.Query().Get("page"))
			if err != nil || pager.next <= 0 {
				return nil, listPager{}, fmt.Errorf("invalid dfiley pagination page")
			}
		}
	}
	for _, file := range files {
		delete(linked, file.id)
	}
	if len(linked) > 0 {
		return nil, listPager{}, fmt.Errorf("dfiley listing links to %d files outside the file cards", len(linked))
	}
	if pager.next == 0 && pager.last > 0 {
		pager.next = page + 1
	}
	if len(files) == 0 && !empty {
		return nil, listPager{}, fmt.Errorf("dfiley response has no file cards or empty listing")
	}
	return files, pager, nil
}

func parseFileCard(card *html.Node) (listedFile, error) {
	var file listedFile
	var linkID string
	for n := range card.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		switch {
		case n.Data == "input" && attr(n, "type") == "checkbox":
			id := attr(n, "id")
			if checkboxIDPattern.MatchString(id) {
				file.id = id
			}
		case hasClass(n, "filemanager-file-title"):
			file.name = nodeText(n)
		}
		if href, err := url.Parse(attr(n, "href")); err == nil && n.Data == "a" {
			if match := editPathPattern.FindStringSubmatch(href.Path); match != nil {
				linkID = match[1]
			}
		}
	}
	if file.id == "" {
		file.id = linkID
	} else if linkID != "" && linkID != file.id {
		return listedFile{}, fmt.Errorf("dfiley file card has conflicting IDs")
	}
	if file.id == "" || file.name == "" {
		return listedFile{}, fmt.Errorf("dfiley file card is missing its ID or name")
	}
	return file, nil
}

func hasClass(n *html.Node, class string) bool {
	return slices.Contains(strings.Fields(attr(n, "class")), class)
}

func attr(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if a.Key == name {
			return a.Val
		}
	}
	return ""
}

func nodeText(n *html.Node) string {
	var text strings.Builder
	for child := range n.Descendants() {
		if child.Type == html.TextNode {
			text.WriteString(child.Data)
		}
	}
	return text.String()
}
