package dfiley

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
)

// These tests simulate changes to the site. The backend must fail, rather
// than report missing files or wrong contents that a sync would act on.

func testCard(id, name string) string {
	return fmt.Sprintf(`<div class="filemanager-file"><input type="checkbox" id="%s"><a href="/user/files/%s/edit" class="filemanager-file-title">%s</a></div>`, id, id, name)
}

func TestParseListPageDetectsChangedMarkup(t *testing.T) {
	card := testCard(firstFile, "a.txt")
	for _, tc := range []struct {
		name, page string
		files      int
		next       int
		fails      bool
	}{
		{name: "one page", page: card, files: 1},
		{name: "empty", page: `<div class="empty text-center"></div>`},
		{name: "next link", page: card + `<a class="page-link" href="/user/files?page=2" rel="next">`, files: 1, next: 2},
		{name: "pager without rel", page: card + `<a class="pager" href="/user/files?page=3">3</a>`, files: 1, next: 2},
		{name: "earlier pages only", page: card + `<a class="page-link" href="/user/files?page=1">1</a>`, files: 1},
		{name: "new ID format", page: testCard("0198f0c2-7c1e", "a.txt"), files: 1},
		{name: "renamed cards beside an empty element", page: `<div class="empty"></div>` + strings.Replace(card, "filemanager-file\"", "file-card\"", 1), fails: true},
		{name: "one renamed card", page: card + strings.Replace(testCard(secondFile, "b.txt"), "filemanager-file\"", "file-card\"", 1), fails: true},
		{name: "conflicting IDs", page: strings.Replace(card, `id="`+firstFile, `id="`+secondFile, 1), fails: true},
		{name: "unknown page", page: `<p>maintenance</p>`, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := 1
			if tc.name == "earlier pages only" {
				page = 2
			}
			files, pager, err := parseListPage(strings.NewReader(tc.page), page)
			if (err != nil) != tc.fails || len(files) != tc.files || pager.next != tc.next {
				t.Fatalf("got %d files, next %d, %v", len(files), pager.next, err)
			}
		})
	}
}

func TestScanFindsFilesWithoutPager(t *testing.T) {
	var total atomic.Int32
	var ignorePage atomic.Bool
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
		page := 1
		_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
		if ignorePage.Load() {
			page = 1
		}
		shown := 0
		for i := (page - 1) * listPageSize; i < min(page*listPageSize, int(total.Load())); i++ {
			_, _ = fmt.Fprint(w, testCard(fmt.Sprintf("%015d", i), fmt.Sprint("f", i)))
			shown++
		}
		if shown == 0 {
			_, _ = fmt.Fprint(w, `<div class="empty"></div>`)
		}
	})
	f := &Fs{client: c}
	scan := func() int {
		t.Helper()
		seen := map[string]bool{}
		if err := f.scanFiles(ctx, func(file listedFile) bool { seen[file.id] = true; return true }); err != nil {
			t.Fatal(err)
		}
		return len(seen)
	}
	for _, n := range []int32{0, 1, listPageSize, listPageSize + 5, 2 * listPageSize} {
		total.Store(n)
		if got := scan(); got != int(n) {
			t.Errorf("found %d of %d files", got, n)
		}
	}
	// A site that ignores ?page must not cause an endless scan.
	ignorePage.Store(true)
	if got := scan(); got != listPageSize {
		t.Errorf("found %d files, want %d", got, listPageSize)
	}
}

func TestScanRequestsPagesAheadInOrder(t *testing.T) {
	const pages = 12
	var active, peak, beyond atomic.Int32
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
		page := 1
		if _, err := fmt.Sscan(r.URL.Query().Get("page"), &page); err == nil {
			now := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); now > old && !peak.CompareAndSwap(old, now); old = peak.Load() {
			}
			time.Sleep(time.Duration(20+10*(page%3)) * time.Millisecond) // answer out of order
		}
		if page > pages {
			beyond.Add(1)
		}
		_, _ = fmt.Fprint(w, testCard(fmt.Sprintf("%015d", page), fmt.Sprint(page)))
		if page < pages {
			_, _ = fmt.Fprintf(w, `<a class="page-link" href="/user/files?page=%d">%d</a><a class="page-link" rel="next" href="/user/files?page=%d">`, pages, pages, page+1)
		}
	})
	f := &Fs{client: c}
	var names []string
	if err := f.scanFiles(ctx, func(file listedFile) bool { names = append(names, file.name); return true }); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names, " "); got != "1 2 3 4 5 6 7 8 9 10 11 12" {
		t.Errorf("visited pages %s", got)
	}
	if got := peak.Load(); got < 2 || got > scanConcurrency {
		t.Errorf("made up to %d requests at once, want 2 to %d", got, scanConcurrency)
	}
	if beyond.Load() != 0 {
		t.Error("requested a page after the last one")
	}
}

func TestDeleteRouteNotFoundIsNotSuccess(t *testing.T) {
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/files" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`, testCard(firstFile, "a.txt"))
	})
	f := &Fs{client: c}
	o, err := f.NewObject(ctx, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Remove(ctx); !errors.Is(err, errFileStillListed) {
		t.Fatalf("Remove returned %v although the file is still listed", err)
	}
}

func TestDownloadRejectsRedirectToSitePage(t *testing.T) {
	var logins atomic.Int32
	var expired atomic.Bool
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "content")
	}))
	t.Cleanup(store.Close)
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/files":
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
			logins.Add(1)
		case "/" + firstFile + "/download/create":
			_, _ = fmt.Fprintf(w, `{"type":"success","download_link":"http://%s/download/%s/token/a"}`, r.Host, firstFile)
		case "/" + secondFile + "/download/create":
			_, _ = fmt.Fprintf(w, `{"type":"success","download_link":"http://%s/download/%s/token/a"}`, r.Host, secondFile)
		case "/download/" + firstFile + "/token/a":
			http.Redirect(w, r, "/"+firstFile+"/file", http.StatusFound)
		case "/download/" + secondFile + "/token/a":
			if expired.CompareAndSwap(true, false) {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			http.Redirect(w, r, store.URL, http.StatusFound)
		default:
			_, _ = fmt.Fprint(w, "<html>not the file</html>")
		}
	})
	f := &Fs{client: c}
	if body, err := (&Object{fs: f, id: firstFile, size: -1}).Open(ctx); err == nil {
		_ = body.Close()
		t.Fatal("Open returned a web page as the file's content")
	}
	expired.Store(true)
	body, err := (&Object{fs: f, id: secondFile, size: -1}).Open(ctx)
	if err != nil {
		t.Fatalf("Open did not recover from an expired session: %v", err)
	}
	defer func() { _ = body.Close() }()
	if got, err := io.ReadAll(body); err != nil || string(got) != "content" {
		t.Fatalf("read %q, %v", got, err)
	}
	if logins.Load() != 2 {
		t.Errorf("loaded %d sessions, want 2", logins.Load())
	}
}

func TestOpenRejectsWrongLength(t *testing.T) {
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "error page")
	}))
	t.Cleanup(store.Close)
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/files" {
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/create") {
			_, _ = fmt.Fprintf(w, `{"type":"success","download_link":"http://%s/link"}`, r.Host)
			return
		}
		http.Redirect(w, r, store.URL, http.StatusFound)
	})
	if body, err := (&Object{fs: &Fs{client: c}, id: firstFile, size: 5000}).Open(ctx); err == nil {
		_ = body.Close()
		t.Fatal("Open accepted a body of the wrong length")
	}
}

func TestSiteMessagesAreReported(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user/files":
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
		case strings.HasSuffix(r.URL.Path, "/download/create"):
			_, _ = fmt.Fprint(w, `{"error":"Daily limit reached"}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(int(status.Load()))
			_, _ = fmt.Fprint(w, `{"type":"error","msg":"insufficient storage space"}`)
		}
	})
	for _, code := range []int32{http.StatusOK, http.StatusUnprocessableEntity} {
		status.Store(code)
		if _, err := c.upload(ctx, strings.NewReader("abc"), 3, nil); err == nil || !strings.Contains(err.Error(), "insufficient storage space") {
			t.Errorf("HTTP %d: upload returned %v, want the site's message", code, err)
		}
	}
	if _, err := c.createDownload(ctx, firstFile); err == nil || !strings.Contains(err.Error(), "Daily limit reached") {
		t.Errorf("createDownload returned %v, want the site's message", err)
	}
}

func TestUploadAcceptsStringNumbers(t *testing.T) {
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/files":
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
		case "/upload/direct":
			_, _ = fmt.Fprintf(w, `{"type":"success","token":"t","part_size":"94371840","parts":[{"part_number":"1","url":"http://%s/part"}]}`, r.Host)
		case "/part":
			w.Header().Set("ETag", `"etag"`)
		case "/upload/direct/complete":
			_, _ = fmt.Fprintf(w, `{"type":"success","download_id":"download_%s"}`, uploadFile)
		default:
			http.NotFound(w, r)
		}
	})
	if id, err := c.upload(ctx, strings.NewReader("abc"), 3, nil); err != nil || id != uploadFile {
		t.Fatalf("upload returned %q, %v", id, err)
	}
}

func TestTooManyRequestsHonorsRetryAfter(t *testing.T) {
	var requests atomic.Int32
	ctx, c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	})
	c.throttle = time.Millisecond
	started := time.Now()
	res, err := c.send(ctx, http.MethodGet, "/user/files", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if elapsed := time.Since(started); elapsed < 900*time.Millisecond {
		t.Errorf("retried after %v, want the requested second", elapsed)
	}
}

func TestCloudflareChallengeIsNamed(t *testing.T) {
	ctx, c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cf-Mitigated", "challenge")
		w.WriteHeader(http.StatusForbidden)
	})
	c.throttle = time.Millisecond
	if _, err := c.send(ctx, http.MethodGet, "/user/files", nil, nil, false); err == nil || !strings.Contains(err.Error(), "Cloudflare") {
		t.Fatalf("got %v, want an error naming the Cloudflare challenge", err)
	}
}

func TestSizeProbeNotFoundNeedsConfirmation(t *testing.T) {
	setTestSizeCacheDir(t)
	var gone atomic.Bool
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/files" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
		if gone.Load() {
			_, _ = fmt.Fprint(w, `<div class="empty"></div>`)
			return
		}
		_, _ = fmt.Fprint(w, testCard(firstFile, "a.txt"))
	})
	f := &Fs{client: c, opt: Options{ExactSize: true}}
	if entries, err := f.List(ctx, ""); err == nil {
		t.Fatalf("List hid a file whose download route is missing: %v", entries)
	}
	// The snapshot is still cached when the file disappears.
	gone.Store(true)
	if _, err := f.NewObject(ctx, "a.txt"); !errors.Is(err, fs.ErrorObjectNotFound) {
		t.Fatalf("NewObject for a deleted file returned %v", err)
	}
}
