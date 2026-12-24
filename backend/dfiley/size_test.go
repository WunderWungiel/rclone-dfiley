package dfiley

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/lib/kv"
)

func readSizeFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func setTestSizeCacheDir(t *testing.T) {
	t.Helper()
	oldCacheDir := config.GetCacheDir()
	if err := config.SetCacheDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := config.SetCacheDir(oldCacheDir); err != nil {
			t.Error(err)
		}
	})
}

func TestExactSizeDefault(t *testing.T) {
	reg, err := fs.Find("dfiley")
	if err != nil {
		t.Fatal(err)
	}
	exact := reg.Options.Get("exact_size")
	if exact == nil || exact.Default != false {
		t.Fatal("exact_size should default to false")
	}
}

func TestExactSizeRecordedDownload(t *testing.T) {
	setTestSizeCacheDir(t)
	listing := readSizeFixture(t, "files.html")
	create := readSizeFixture(t, "download-create.json")
	var storage struct {
		Status  int
		Headers map[string]string
		Body    string
	}
	if err := json.Unmarshal(readSizeFixture(t, "download-range.json"), &storage); err != nil {
		t.Fatal(err)
	}

	const wantSize = int64(99614720)
	var probes atomic.Int32
	var response atomic.Int32
	var gone atomic.Bool
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" {
			t.Error("expected a one-byte ranged GET")
		}
		for name, value := range storage.Headers {
			w.Header().Set(name, value)
		}
		switch response.Load() {
		case 1:
			w.Header().Set("Content-Range", "bytes 0-0/*")
		case 2:
			w.Header().Set("Content-Range", "bytes */0")
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		case 3:
			w.Header().Del("Content-Range")
			w.Header().Set("Content-Length", "0")
			return
		case 4:
			w.Header().Set("Content-Range", "bytes 0-0/99614721")
		}
		w.WriteHeader(storage.Status)
		_, _ = fmt.Fprint(w, storage.Body)
	}))
	t.Cleanup(store.Close)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/files":
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
			if gone.Load() {
				_, _ = fmt.Fprint(w, `<div class="empty"></div>`)
				return
			}
			_, _ = w.Write(listing)
		case "/aaaaaaaaaaaaaaa/download/create":
			if response.Load() == 5 {
				gone.Store(true) // deleted after the listing was read
				http.NotFound(w, r)
				return
			}
			_, _ = fmt.Fprint(w, strings.ReplaceAll(string(create), "http://example.test", "http://"+r.Host))
		case "/download/aaaaaaaaaaaaaaa/test-token/big.bin":
			http.Redirect(w, r, store.URL+"/object", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(site.Close)

	mount := func(email string, enabled bool) *Fs {
		t.Helper()
		opt := &Options{}
		m := configmap.Simple{
			"email": email, "password": obscure.MustObscure("test password"), "exact_size": fmt.Sprint(enabled),
		}
		if err := configstruct.Set(m, opt); err != nil {
			t.Fatal(err)
		}
		fsys, err := newFs(t.Context(), "size-test", "", opt, site.URL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if shutdown := fsys.Features().Shutdown; shutdown != nil {
				if err := shutdown(t.Context()); err != nil {
					t.Error(err)
				}
			}
		})
		return fsys
	}
	ctx := t.Context()
	f := mount("first@example.test", true)
	entries, err := f.List(ctx, "probe")
	if err != nil || len(entries) != 1 || entries[0].Size() != wantSize {
		t.Fatalf("List returned %v, %v, want one %d-byte file", entries, err, wantSize)
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("List made %d size probes, want one", got)
	}
	checkObject := func(f *Fs, size int64) {
		t.Helper()
		obj, err := f.NewObject(ctx, "probe/big.bin")
		if err != nil {
			t.Fatal(err)
		}
		if got := obj.Size(); got != size {
			t.Fatalf("NewObject size = %d, want %d", got, size)
		}
	}
	if kv.Supported() {
		checkObject(mount("first@example.test", true), wantSize)
		if got := probes.Load(); got != 1 {
			t.Fatalf("cache hit made %d total size probes, want one", got)
		}
	}
	response.Store(1)
	other := mount("second@example.test", true)
	if _, err := other.NewObject(ctx, "probe/big.bin"); err == nil {
		t.Fatal("NewObject accepted a range without a total for a different account")
	}
	response.Store(4)
	checkObject(other, wantSize+1)
	response.Store(2)
	checkObject(mount("empty-416@example.test", true), 0)
	response.Store(3)
	checkObject(mount("empty-200@example.test", true), 0)
	total := probes.Load()
	checkObject(mount("third@example.test", false), -1)
	if got := probes.Load(); got != total {
		t.Fatalf("exact_size=false issued %d size probes", got-total)
	}

	response.Store(5)
	stale := mount("stale@example.test", true)
	if _, err := stale.NewObject(ctx, "probe/big.bin"); err != fs.ErrorObjectNotFound {
		t.Errorf("NewObject for a deleted file returned %v, want %v", err, fs.ErrorObjectNotFound)
	}
	gone.Store(false)
	stale.DirCacheFlush()
	if entries, err := stale.List(ctx, "probe"); err != nil || len(entries) != 0 {
		t.Errorf("List with a deleted file returned %v, %v, want an empty listing", entries, err)
	}
}
