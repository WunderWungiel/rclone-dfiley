package dfiley

import (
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

func TestOpenDownload(t *testing.T) {
	var creates atomic.Int32
	var storageRequests atomic.Int32
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-CSRF-TOKEN") != "" || r.Referer() != "" {
			t.Error("storage request included session credentials or the download link")
		}
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/object?signature=test%2Bvalue" {
			t.Error("storage request did not use the signed URL")
		}
		if storageRequests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.ServeContent(w, r, "a.bin", time.Time{}, strings.NewReader("0123456789"))
	}))
	t.Cleanup(store.Close)

	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/files":
			http.SetCookie(w, &http.Cookie{Name: "filebob_user_session", Value: "test-session", Path: "/"})
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
		case "/aaaaaaaaaaaaaaa/download/create":
			cookie, err := r.Cookie("filebob_user_session")
			if r.Method != http.MethodPost || err != nil || cookie.Value != "test-session" ||
				r.Header.Get("X-CSRF-TOKEN") != "test-token" ||
				r.Header.Get("X-Requested-With") != "XMLHttpRequest" ||
				r.Header.Get("Accept") != "application/json" {
				t.Error("download creation did not use the authenticated AJAX request")
			}
			n := creates.Add(1)
			link := fmt.Sprintf("http://%s/download/aaaaaaaaaaaaaaa/%d/virtual/dir/a.bin", r.Host, n)
			_, _ = fmt.Fprintf(w, `{"type":"success","download_link":%q}`, link)
		default:
			cookie, err := r.Cookie("filebob_user_session")
			if r.URL.Path != fmt.Sprintf("/download/aaaaaaaaaaaaaaa/%d/a.bin", creates.Load()) ||
				r.Method != http.MethodGet || err != nil || cookie.Value != "test-session" || r.Header.Get("X-CSRF-TOKEN") != "" {
				http.NotFound(w, r)
				return
			}
			http.Redirect(w, r, store.URL+"/object?signature=test%2Bvalue", http.StatusFound)
		}
	})
	obj := &Object{fs: &Fs{client: c}, id: "aaaaaaaaaaaaaaa", size: 10}
	for _, tc := range []struct {
		name string
		opts []fs.OpenOption
		want string
	}{
		{name: "full", want: "0123456789"},
		{name: "range", opts: []fs.OpenOption{&fs.RangeOption{Start: 5, End: 8}}, want: "5678"},
		{name: "suffix", opts: []fs.OpenOption{&fs.RangeOption{Start: -1, End: 3}}, want: "789"},
		{name: "seek", opts: []fs.OpenOption{&fs.SeekOption{Offset: 8}}, want: "89"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := obj.Open(ctx, tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = body.Close() }()
			got, err := io.ReadAll(body)
			if err != nil || string(got) != tc.want {
				t.Fatalf("read returned %q, %v, want %q", got, err, tc.want)
			}
		})
	}
	if got := creates.Load(); got != 4 {
		t.Errorf("created %d download links, want one per open", got)
	}
}
