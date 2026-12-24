// Command dfiley-probe is a one-off tool that exercises the dfiley.com web
// endpoints and records the raw answers in testdata-raw/.
//
// Usage:
//
//	go run . config create TestDfiley dfiley email=you@example.com password=... --obscure
//	go run ./cmd/dfiley-probe -remote TestDfiley [-files 25] [-big 95]
//
// It only renames and deletes files that it uploaded itself (all named
// rclone-probe-...), and deletes them at the end, also when a step fails.
// Use an empty test account: it makes hundreds of requests, and scans the
// account for each check. The raw output holds your account pages: don't commit or share it.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/config/obscure"
	"golang.org/x/net/html"
)

const (
	rootURL   = "https://dfiley.com"
	userAgent = "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"
	outDir    = "testdata-raw"
)

var (
	csrfRe = regexp.MustCompile(`<meta name="csrf-token" content="([^"]+)"`)
	idRe   = regexp.MustCompile(`^[A-Za-z0-9]{15}$`)
)

type probe struct {
	ctx     context.Context
	client  *http.Client
	token   string
	n       int
	prefix  string
	created map[string]bool // IDs uploaded by this run and not yet deleted
	summary []string
}

func main() {
	remote := flag.String("remote", "", "rclone remote holding email and password")
	files := flag.Int("files", 25, "small files to upload to find the list page size")
	big := flag.Int("big", 95, "size in MiB of the multi-chunk upload, 0 to skip")
	flag.Parse()
	if err := run(*remote, *files, *big); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(remote string, files, big int) (err error) {
	if remote == "" {
		return errors.New("-remote is required")
	}
	configfile.Install()
	email, _ := config.FileGetValue(remote, "email")
	obscured, _ := config.FileGetValue(remote, "password")
	if email == "" || obscured == "" {
		return fmt.Errorf("remote %q has no email and password", remote)
	}
	password, err := obscure.Reveal(obscured)
	if err != nil {
		return fmt.Errorf("revealing password: %w", err)
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return err
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	p := &probe{
		ctx: ctx,
		client: &http.Client{
			Jar:     jar,
			Timeout: 15 * time.Minute,
			// Redirects are answers to record, not to follow.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		prefix:  fmt.Sprintf("rclone-probe-%d", time.Now().Unix()),
		created: map[string]bool{},
	}
	if err := p.login(email, password); err != nil {
		return err
	}
	defer func() {
		p.ctx = context.Background() // clean up after Ctrl-C too
		if cerr := p.cleanup(); cerr != nil {
			err = errors.Join(err, cerr)
		}
		fmt.Println("\n=== Summary (raw answers are in " + outDir + "/) ===")
		for _, s := range p.summary {
			fmt.Println("-", s)
		}
	}()
	for _, step := range []func() error{
		p.types,
		p.names,
		p.lengths,
		func() error { return p.pages(files) },
		func() error { return p.bigFile(big) },
	} {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

func (p *probe) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	fmt.Println("  *", s)
	p.summary = append(p.summary, s)
}

// do sends a request and records the answer, without cookies or CSRF token.
func (p *probe) do(step, method, link string, headers map[string]string, body []byte) (*http.Response, []byte, error) {
	if strings.HasPrefix(link, "/") {
		link = rootURL + link
	}
	req, err := http.NewRequestWithContext(p.ctx, method, link, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := p.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", step, err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", step, err)
	}
	kept := map[string]string{}
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Location", "Retry-After", "Etag", "X-Ratelimit-Limit", "X-Ratelimit-Remaining"} {
		if v := res.Header.Get(k); v != "" {
			kept[k] = v
		}
	}
	for _, c := range res.Cookies() {
		kept["Cookie "+c.Name] = fmt.Sprintf("max-age=%d expires=%s", c.MaxAge, c.RawExpires)
	}
	text := string(data)
	if p.token != "" {
		text = strings.ReplaceAll(text, p.token, "CSRF")
	}
	rec, err := json.MarshalIndent(map[string]any{"step": step, "method": method, "status": res.StatusCode, "headers": kept, "body": text}, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	p.n++
	if err := os.WriteFile(filepath.Join(outDir, fmt.Sprintf("%03d-%s.json", p.n, step)), rec, 0o600); err != nil {
		return nil, nil, err
	}
	return res, data, nil
}

func (p *probe) post(step, link string, form url.Values) (*http.Response, []byte, error) {
	form.Set("_token", p.token)
	return p.do(step, "POST", link, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"X-CSRF-TOKEN": p.token,
		"Referer":      rootURL + "/user/files",
	}, []byte(form.Encode()))
}

// csrf loads a page and remembers its CSRF token.
func (p *probe) csrf(step, path string) error {
	_, body, err := p.do(step, "GET", path, nil, nil)
	if err != nil {
		return err
	}
	m := csrfRe.FindSubmatch(body)
	if m == nil {
		return fmt.Errorf("%s: no CSRF token on the page", step)
	}
	p.token = string(m[1])
	return nil
}

func (p *probe) login(email, password string) error {
	if err := p.csrf("login-page", "/login"); err != nil {
		return err
	}
	res, _, err := p.post("login", "/login", url.Values{"email": {email}, "password": {password}, "remember": {"on"}})
	if err != nil {
		return err
	}
	p.note("login: HTTP %d, Location %q", res.StatusCode, res.Header.Get("Location"))
	// The token changes with the session; this also proves we are in.
	if err := p.csrf("files-page", "/user/files"); err != nil {
		return fmt.Errorf("login failed: %w", err)
	}
	return nil
}

// upload sends data as name with the direct upload API and returns the ID.
func (p *probe) upload(name string, data []byte) (string, error) {
	headers := map[string]string{
		"Content-Type":     "application/x-www-form-urlencoded",
		"X-CSRF-TOKEN":     p.token,
		"X-Requested-With": "XMLHttpRequest",
		"Accept":           "application/json",
		"Referer":          rootURL + "/user/files",
	}
	form := url.Values{"name": {name}, "size": {strconv.Itoa(len(data))}, "password": {""}, "upload_auto_delete": {"0"}}
	_, body, err := p.do("upload-start", "POST", "/upload/direct", headers, []byte(form.Encode()))
	if err != nil {
		return "", err
	}
	var start struct {
		Type     string      `json:"type"`
		Token    string      `json:"token"`
		PartSize json.Number `json:"part_size"`
		Parts    []struct {
			PartNumber json.Number `json:"part_number"`
			URL        string      `json:"url"`
		} `json:"parts"`
	}
	if err := json.Unmarshal(body, &start); err != nil || start.Type != "success" {
		return "", fmt.Errorf("upload refused: %.200s", body)
	}
	partSize, err := start.PartSize.Int64()
	if err != nil || partSize <= 0 {
		return "", fmt.Errorf("upload has an invalid part size %q", start.PartSize)
	}
	type donePart struct {
		PartNumber int64  `json:"part_number"`
		ETag       string `json:"etag"`
	}
	var done []donePart
	for _, part := range start.Parts {
		number, err := part.PartNumber.Int64()
		off := (number - 1) * partSize
		if err != nil || off < 0 || off >= int64(len(data)) {
			return "", fmt.Errorf("upload has an invalid part number %q", part.PartNumber)
		}
		chunk := data[off:min(off+partSize, int64(len(data)))]
		for try := 1; ; try++ {
			res, _, err := p.do("upload-part", "PUT", part.URL, nil, chunk)
			if err == nil && res.StatusCode == http.StatusOK && res.Header.Get("ETag") != "" {
				done = append(done, donePart{number, res.Header.Get("ETag")})
				break
			}
			if err == nil {
				err = fmt.Errorf("HTTP %d", res.StatusCode)
			}
			if try == 3 || p.ctx.Err() != nil {
				return "", fmt.Errorf("uploading part %d/%d: %w", number, len(start.Parts), err)
			}
			p.note("part %d/%d try %d failed: %v", number, len(start.Parts), try, err)
			time.Sleep(time.Duration(try) * 2 * time.Second)
		}
	}
	parts, err := json.Marshal(done)
	if err != nil {
		return "", err
	}
	form = url.Values{"token": {start.Token}, "parts": {string(parts)}}
	_, body, err = p.do("upload-complete", "POST", "/upload/direct/complete", headers, []byte(form.Encode()))
	if err != nil {
		return "", err
	}
	var r struct {
		Type       string `json:"type"`
		DownloadID string `json:"download_id"`
	}
	if err := json.Unmarshal(body, &r); err != nil || r.Type != "success" {
		return "", fmt.Errorf("upload refused: %.200s", body)
	}
	fileID := strings.TrimPrefix(r.DownloadID, "download_")
	p.created[fileID] = true
	return fileID, nil
}

// list returns ID -> stored name for one list page.
func (p *probe) list(step string, page int) (map[string]string, error) {
	res, body, err := p.do(step, "GET", "/user/files?page="+strconv.Itoa(page), nil, nil)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", step, res.StatusCode)
	}
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// A card is a checkbox whose id is the file ID, then the title link.
	names := map[string]string{}
	id := ""
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		if n.Data == "input" && attr(n, "type") == "checkbox" && idRe.MatchString(attr(n, "id")) {
			id = attr(n, "id")
		}
		if id != "" && slices.Contains(strings.Fields(attr(n, "class")), "filemanager-file-title") {
			var title strings.Builder
			for c := range n.Descendants() {
				if c.Type == html.TextNode {
					title.WriteString(c.Data)
				}
			}
			names[id] = title.String()
			id = ""
		}
	}
	return names, nil
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// find returns the stored name of an ID, looking through the pages.
func (p *probe) find(step, id string) (string, bool, error) {
	seen := map[string]bool{}
	for page := 1; page <= 50; page++ {
		names, err := p.list(step, page)
		if err != nil {
			return "", false, err
		}
		if name, ok := names[id]; ok {
			return name, true, nil
		}
		fresh := false
		for k := range names {
			fresh = fresh || !seen[k]
			seen[k] = true
		}
		if !fresh {
			break
		}
	}
	return "", false, nil
}

// rename renames a probe file and reports how the name was stored.
func (p *probe) rename(label, id, name string) (stored string, err error) {
	res, _, err := p.post("rename", "/user/files/"+id+"/update", url.Values{"filename": {name}, "access_status": {"0"}, "password": {""}})
	if err != nil {
		return "", err
	}
	stored, ok, err := p.find("rename-check", id)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%s: file %s is not in the list", label, id)
	}
	verdict := "kept"
	if stored != name {
		verdict = "CHANGED to " + strconv.QuoteToASCII(stored)
		if len(verdict) > 120 {
			verdict = fmt.Sprintf("CHANGED to %d runes, %d bytes", len([]rune(stored)), len(stored))
		}
	}
	p.note("rename %s: HTTP %d, %s", label, res.StatusCode, verdict)
	return stored, nil
}

// types finds out which upload names the server refuses.
func (p *probe) types() error {
	for _, ext := range []string{"", ".", ".txt", ".bin", ".zip", ".exe", ".sh", ".php", ".html", ".js", ".partial", ".zzqq"} {
		_, err := p.upload(p.prefix+"-type"+ext, []byte("probe\n"))
		switch {
		case err == nil:
			p.note("upload with extension %q: accepted", ext)
		case strings.HasPrefix(err.Error(), "upload refused"):
			p.note("upload with extension %q: %v", ext, err)
		default:
			return err
		}
	}
	return p.cleanup()
}

func (p *probe) names() error {
	// Does the upload itself keep a path in the file name?
	want := p.prefix + "/sub/upload.txt"
	id, err := p.upload(want, []byte("probe\n"))
	if err != nil {
		return err
	}
	stored, _, err := p.find("upload-check", id)
	if err != nil {
		return err
	}
	p.note("upload as %q stored as %q", want, stored)
	for _, s := range []string{
		"a~b", "a|b", "a#b", "a%b", "a%20b", "a&amp;b", "a&b+c=d", `a\b`, "a?b", "a*b", "a:b", `a"b`, "a'b", "a<b>c",
		"two  spaces", " leading space", "trailing space ", ".leading dot", "trailing dot.", "a//b", "a/../b", "a/./b", "end/",
		"zażółć gęślą jaźń", "emoji😀", "nfd é", "full／？＊", "tab\tx", "new\nline", "ctl\x01x", "del\x7fx",
	} {
		// The case sits inside the name, unless it tests an end of it.
		name := p.prefix + "/" + s + "/x"
		if strings.Contains(s, "space") || strings.Contains(s, "dot") || s == "end/" {
			name = s + p.prefix
			if strings.HasPrefix(s, "trailing") || s == "end/" {
				name = p.prefix + s
			}
		}
		if _, err := p.rename(strconv.QuoteToASCII(s), id, name); err != nil {
			return err
		}
	}
	_, err = p.rename("leading slash", id, "/"+p.prefix)
	return err
}

func (p *probe) lengths() error {
	id, err := p.upload(p.prefix+"-len.txt", []byte("probe\n"))
	if err != nil {
		return err
	}
	for _, r := range []string{"a", "ż", "😀"} {
		for _, n := range []int{100, 191, 192, 255, 256, 500, 1000} {
			name := p.prefix + strings.Repeat(r, n-len(p.prefix))
			stored, err := p.rename(fmt.Sprintf("%d x %q", n, r), id, name)
			if err != nil {
				return err
			}
			if stored != name {
				break
			}
		}
	}
	return nil
}

// pages uploads small files, finds the page size and tries delete/all.
func (p *probe) pages(count int) error {
	var ids []string
	for i := range count {
		id, err := p.upload(fmt.Sprintf("%s-page-%03d.txt", p.prefix, i), []byte("probe\n"))
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}
	for page := 1; page <= 3; page++ {
		names, err := p.list("page", page)
		if err != nil {
			return err
		}
		p.note("page %d: %d files", page, len(names))
	}
	if len(ids) < 6 {
		return nil
	}
	// Each format gets its own pair, so one can't hide another's effect.
	for i, f := range []struct {
		label string
		form  func(a, b string) url.Values
	}{
		{"ids=a,b", func(a, b string) url.Values { return url.Values{"ids": {a + "," + b}} }},
		{"ids[]=a&ids[]=b", func(a, b string) url.Values { return url.Values{"ids[]": {a, b}} }},
		{`ids=["a","b"]`, func(a, b string) url.Values { return url.Values{"ids": {`["` + a + `","` + b + `"]`}} }},
	} {
		a, b := ids[2*i], ids[2*i+1]
		res, _, err := p.post("delete-all", "/user/files/delete/all", f.form(a, b))
		if err != nil {
			return err
		}
		gone := 0
		for _, id := range []string{a, b} {
			_, ok, err := p.find("delete-all-check", id)
			if err != nil {
				return err
			}
			if !ok {
				gone++
				delete(p.created, id)
			}
		}
		p.note("delete/all %s: HTTP %d, %d of 2 gone", f.label, res.StatusCode, gone)
	}
	return nil
}

// bigFile uploads in several chunks, then reads back size and ETag.
func (p *probe) bigFile(mib int) error {
	if mib <= 0 {
		return nil
	}
	data := make([]byte, mib<<20)
	for i := range data {
		data[i] = byte(i ^ i>>13)
	}
	name := p.prefix + "-big.bin" // .bin: see the types step
	start := time.Now()
	id, err := p.upload(name, data)
	if err != nil {
		return err
	}
	p.note("uploaded %d bytes in %v", len(data), time.Since(start).Round(time.Second))
	res, body, err := p.do("download-create", "POST", "/"+id+"/download/create", map[string]string{"X-CSRF-TOKEN": p.token, "X-Requested-With": "XMLHttpRequest", "Accept": "application/json"}, nil)
	if err != nil {
		return err
	}
	var r struct {
		Link string `json:"download_link"`
	}
	if err := json.Unmarshal(body, &r); err != nil || r.Link == "" {
		return fmt.Errorf("download/create: HTTP %d, no link", res.StatusCode)
	}
	res, _, err = p.do("download-redirect", "GET", r.Link, nil, nil)
	if err != nil {
		return err
	}
	loc := res.Header.Get("Location")
	if loc == "" {
		return fmt.Errorf("download link: HTTP %d, no redirect", res.StatusCode)
	}
	res, part, err := p.do("download-range", "GET", loc, map[string]string{"Range": "bytes=0-0"}, nil)
	if err != nil {
		return err
	}
	p.note("range: HTTP %d, %d byte(s), Content-Range %q, ETag %s", res.StatusCode, len(part), res.Header.Get("Content-Range"), res.Header.Get("Etag"))
	return nil
}

// cleanup deletes what this run uploaded, one file at a time.
func (p *probe) cleanup() error {
	var ids []string
	for id := range p.created {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var left []string
	for _, id := range ids {
		_, _, err := p.post("cleanup", "/user/files/"+id+"/delete", url.Values{"_method": {"DELETE"}})
		if err == nil {
			_, ok, ferr := p.find("cleanup-check", id)
			if ferr == nil && !ok {
				delete(p.created, id)
				continue
			}
		}
		left = append(left, id)
	}
	p.note("cleanup: deleted %d of %d files", len(ids)-len(left), len(ids))
	if len(left) > 0 {
		return fmt.Errorf("delete these by hand (names start with %s or were renamed by the probe): %v", p.prefix, left)
	}
	return nil
}
