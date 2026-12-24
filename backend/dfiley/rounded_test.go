package dfiley

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/rclone/rclone/backend/local" // copy destination
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/operations"
)

// The listing only has rounded sizes, which rclone must not take as exact.
func TestCopyWithoutExactSize(t *testing.T) {
	data := strings.Repeat("x", 5000) // listed as "4.88 KB"
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, data)
	}))
	t.Cleanup(store.Close)
	var site *httptest.Server
	site = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/files":
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">
				<div class="filemanager-file">
					<input type="checkbox" id="aaaaaaaaaaaaaaa">
					<a class="filemanager-file-title">a.bin</a>
					<p class="filemanager-file-meta">4.88 KB</p>
				</div>`)
		case "/aaaaaaaaaaaaaaa/download/create":
			_, _ = fmt.Fprintf(w, `{"type":"success","download_link":"%s/link"}`, site.URL)
		case "/link":
			http.Redirect(w, r, store.URL+"/object", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(site.Close)

	ctx := t.Context()
	opt := &Options{Email: "rounded@example.test", Password: obscure.MustObscure("test password")}
	src, err := newFs(ctx, "test", "", opt, site.URL)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dst, err := fs.NewFs(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := operations.CopyFile(ctx, dst, src, "a.bin", "a.bin"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "a.bin"))
	if err != nil || string(got) != data {
		t.Fatalf("copied %d bytes, %v, want %d", len(got), err, len(data))
	}
}
