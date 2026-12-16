package dfiley

import (
	"context"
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

const directoryCacheTTL = 30 * time.Second

var fileIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{15}$`)

type listedFile struct {
	id   string
	name string
	size int64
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

func checkFileAncestors(dirs map[string]*directory, fullPath string) error {
	for parent := path.Dir(fullPath); parent != "." && parent != "/"; parent = path.Dir(parent) {
		if findFile(dirs, parent) != nil {
			return fmt.Errorf("dfiley path component %q: %w", parent, fs.ErrorIsFile)
		}
	}
	return nil
}

func (f *Fs) object(remote string, file listedFile) *Object {
	return &Object{fs: f, remote: remote, id: file.id, size: file.size}
}

// DirCacheFlush invalidates cached listings across all roots of this account.
func (f *Fs) DirCacheFlush() {
	f.accountState().generation.Add(1)
}

// listDirectories replaces the cached snapshot only after all pages succeed.
// Readers can use a returned snapshot without holding listMu.
func (f *Fs) listDirectories(ctx context.Context) (map[string]*directory, error) {
	f.listMu.Lock()
	defer f.listMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	generation := f.accountState().generation.Load()
	if f.dirs != nil && f.listGeneration == generation && time.Now().Before(f.expiresAt) {
		return f.dirs, nil
	}

	dirs := map[string]*directory{"": {}}
	seen := make(map[string]bool)
	err := f.scanFiles(ctx, func(file listedFile) bool {
		if seen[file.id] {
			return true
		}
		seen[file.id] = true
		name := f.opt.Enc.ToStandardPath(file.name)
		parts := strings.Split(name, "/")
		// Empty components have no representation in an rclone path.
		// Skip them rather than collapsing them onto a different file.
		if slices.Contains(parts, "") {
			fs.Logf(f, "Cannot list file %q because its name contains an empty path component", file.name)
			return true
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
		return true
	})
	if err != nil {
		return nil, err
	}

	f.dirs = dirs
	f.expiresAt = time.Now().Add(directoryCacheTTL)
	f.listGeneration = generation
	return dirs, nil
}

// scanFiles reads the account listing directly. Returning false stops the scan.
func (f *Fs) scanFiles(ctx context.Context, visit func(listedFile) bool) error {
	for page := 1; ; page++ {
		files, next, err := f.listPage(ctx, page)
		if err != nil {
			return fmt.Errorf("listing dfiley files page %d: %w", page, err)
		}
		for _, file := range files {
			if !visit(file) {
				return nil
			}
		}
		if next == 0 {
			return nil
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

func (f *Fs) listPage(ctx context.Context, page int) ([]listedFile, int, error) {
	res, err := f.client.call(ctx, http.MethodGet, "/user/files?page="+strconv.Itoa(page), nil, nil, false)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return parseListPage(res.Body)
}

func parseListPage(r io.Reader) ([]listedFile, int, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, 0, err
	}
	var files []listedFile
	var next int
	var empty bool
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		switch {
		case hasClass(n, "filemanager-file"):
			file, err := parseFileCard(n)
			if err != nil {
				return nil, 0, err
			}
			files = append(files, file)
		case hasClass(n, "empty"):
			empty = true
		case n.Data == "a" && hasClass(n, "page-link") && attr(n, "rel") == "next":
			href, err := url.Parse(attr(n, "href"))
			if err != nil {
				return nil, 0, fmt.Errorf("invalid dfiley pagination link")
			}
			next, err = strconv.Atoi(href.Query().Get("page"))
			if err != nil || next <= 0 {
				return nil, 0, fmt.Errorf("invalid dfiley pagination page")
			}
		}
	}
	if len(files) == 0 && !empty {
		return nil, 0, fmt.Errorf("dfiley response has no file cards or empty listing")
	}
	return files, next, nil
}

func parseFileCard(card *html.Node) (listedFile, error) {
	file := listedFile{size: -1}
	var sizeText string
	for n := range card.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		switch {
		case n.Data == "input" && attr(n, "type") == "checkbox":
			id := attr(n, "id")
			if fileIDPattern.MatchString(id) {
				file.id = id
			}
		case hasClass(n, "filemanager-file-title"):
			file.name = nodeText(n)
		case sizeText == "" && hasClass(n, "filemanager-file-meta"):
			sizeText = strings.TrimSpace(nodeText(n))
		}
	}
	if file.id == "" || file.name == "" {
		return listedFile{}, fmt.Errorf("dfiley file card is missing its ID or name")
	}
	// The site labels its binary units KB, MB, GB, and so on.
	fields := strings.Fields(sizeText)
	if len(fields) == 2 && slices.Contains([]string{"B", "KB", "MB", "GB", "TB", "PB"}, fields[1]) {
		unit := fields[1]
		if unit != "B" {
			unit = unit[:1] + "iB"
		}
		var size fs.SizeSuffix
		if err := size.Set(fields[0] + unit); err == nil {
			file.size = int64(size)
		}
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
