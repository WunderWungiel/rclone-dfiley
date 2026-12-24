package dfiley

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/lib/encoder"
)

func TestListPaginatedVirtualDirectories(t *testing.T) {
	var secondPageRequests atomic.Int32
	var brokenPage atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/files" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
		switch r.URL.Query().Get("page") {
		case "", "1":
			_, _ = fmt.Fprint(w, `
				<div class="filemanager-file">
					<input type="checkbox" id="aaaaaaaaaaaaaaa">
					<a class="filemanager-file-title">dir/a &amp; <span>b</span>.txt</a>
					<p class="filemanager-file-meta">51 B</p>
					<p class="filemanager-file-meta">Dec 16, 2026 11:16 PM</p>
				</div>
				<ul class="pagination"><li><a class="page-link" href="/user/files?page=2" rel="next">Next</a></li></ul>`)
		case "2":
			secondPageRequests.Add(1)
			if brokenPage.Load() {
				_, _ = fmt.Fprint(w, `<div class="filemanager-file"><a class="filemanager-file-title">broken</a></div>`)
				return
			}
			_, _ = fmt.Fprint(w, `
				<div class="filemanager-file">
					<input type="checkbox" id="bbbbbbbbbbbbbbb">
					<a class="filemanager-file-title">dir/sub/é.txt</a>
					<p class="filemanager-file-meta">1.5 KB</p>
				</div>
				<div class="filemanager-file">
					<input type="checkbox" id="ccccccccccccccc">
					<a class="filemanager-file-title">dir2/outside.txt</a>
					<p class="filemanager-file-meta">6 B</p>
				</div>`)
		default:
			t.Errorf("unexpected page %q", r.URL.RawQuery)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	ctx := t.Context()
	opt := &Options{Email: "user@example.test", Password: obscure.MustObscure("test password"), Enc: encoder.Base}
	remote, err := newFs(ctx, "test", "dir/", opt, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := remote.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]int64{}
	for _, entry := range entries {
		names[entry.Remote()] = entry.Size()
	}
	if want := (map[string]int64{"a & b.txt": -1, "sub": -1}); !reflect.DeepEqual(names, want) {
		t.Fatalf("root entries = %v, want %v", names, want)
	}
	obj, err := remote.NewObject(ctx, "sub/é.txt")
	if err != nil {
		t.Fatal(err)
	}
	if id := obj.(*Object).ID(); id != "bbbbbbbbbbbbbbb" || obj.Size() != -1 {
		t.Fatalf("object %q has ID %q and size %d", obj.Remote(), id, obj.Size())
	}
	if _, err := remote.List(ctx, "missing"); err != fs.ErrorDirNotFound {
		t.Fatalf("List of missing directory returned %v", err)
	}
	if _, err := remote.NewObject(ctx, "sub"); err != fs.ErrorIsDir {
		t.Fatalf("NewObject on directory returned %v", err)
	}
	if got := secondPageRequests.Load(); got != 1 {
		t.Fatalf("page 2 fetched %d times, want one cached scan", got)
	}
	remote.Features().DirCacheFlush()
	brokenPage.Store(true)
	if _, err := remote.List(ctx, ""); err == nil {
		t.Fatal("listing succeeded with a malformed card")
	}
	brokenPage.Store(false)
	if _, err := remote.List(ctx, "sub"); err != nil {
		t.Fatalf("listing after failed refresh: %v", err)
	}

	fileRoot, err := newFs(ctx, "test", "dir/sub/é.txt", opt, server.URL)
	if err != fs.ErrorIsFile || fileRoot == nil || fileRoot.Root() != "dir/sub" {
		t.Fatalf("opening file root returned %v, %v", fileRoot, err)
	}
}
