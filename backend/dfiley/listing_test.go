package dfiley

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
)

func (s *mutationSite) scans() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listCalls
}

func TestMutationsReuseListing(t *testing.T) {
	s := &mutationSite{files: map[string]string{firstFile: "dir/old", secondFile: "dir/move"}}
	ctx, f := s.mount(t)
	names := func() string {
		t.Helper()
		entries, err := f.List(ctx, "dir")
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Remote()+"="+entry.(fs.IDer).ID()[:1])
		}
		slices.Sort(names)
		return strings.Join(names, " ")
	}
	if got := names(); got != "dir/move=b dir/old=a" {
		t.Fatalf("listed %s", got)
	}
	before := s.scans()

	o, err := putTestFile(ctx, f, "dir/old") // replaces a with c
	if err != nil {
		t.Fatal(err)
	}
	if got := names(); got != "dir/move=b dir/old=c" {
		t.Errorf("listed %s after an overwrite", got)
	}
	src, err := f.NewObject(ctx, "dir/move")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Move(ctx, src, "dir/moved"); err != nil {
		t.Fatal(err)
	}
	if err := o.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if got := names(); got != "dir/moved=b" {
		t.Errorf("listed %s after a move and a delete", got)
	}
	if got := s.scans() - before; got != 0 {
		t.Errorf("mutations requested %d listing pages, want none", got)
	}

	// Uploads use an older listing than reads do, but not one of any age.
	state := f.accountState()
	age := func(d time.Duration) {
		state.mu.Lock()
		state.scannedAt = time.Now().Add(-d)
		state.mu.Unlock()
	}
	age(directoryCacheTTL + time.Second)
	if _, err := putTestFile(ctx, f, "dir/new"); err != nil {
		t.Fatal(err)
	}
	if got := s.scans() - before; got != 0 {
		t.Errorf("an upload requested %d listing pages, want none", got)
	}
	names()
	if got := s.scans() - before; got != 1 {
		t.Errorf("a read of an expired listing made %d requests, want 1", got)
	}
	age(publicationCacheTTL + time.Second)
	if _, err := putTestFile(ctx, f, "dir/new"); err != nil {
		t.Fatal(err)
	}
	if got := s.scans() - before; got != 2 {
		t.Errorf("an upload with an expired listing made %d requests, want 2", got)
	}
}

func TestOverwriteNoticesOutsideChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(files map[string]string)
		want   map[string]string
	}{
		{"renamed", func(files map[string]string) { files[firstFile] = "keep" },
			map[string]string{firstFile: "keep", uploadFile: "target"}},
		{"deleted", func(files map[string]string) { delete(files, firstFile) },
			map[string]string{uploadFile: "target"}},
		{"replaced", func(files map[string]string) { delete(files, firstFile); files[secondFile] = "target" },
			map[string]string{uploadFile: "target"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &mutationSite{files: map[string]string{firstFile: "target"}}
			ctx, f := s.mount(t)
			if _, err := f.NewObject(ctx, "target"); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			tc.change(s.files)
			s.mu.Unlock()
			if _, err := putTestFile(ctx, f, "target"); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if fmt.Sprint(s.files) != fmt.Sprint(tc.want) {
				t.Errorf("site has %v, want %v", s.files, tc.want)
			}
		})
	}
}

func TestStaleListingDoesNotRejectUpload(t *testing.T) {
	s := &mutationSite{files: map[string]string{firstFile: "parent"}}
	ctx, f := s.mount(t)
	if _, err := f.NewObject(ctx, "parent"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	delete(s.files, firstFile)
	s.mu.Unlock()
	if _, err := putTestFile(ctx, f, "parent/file"); err != nil {
		t.Fatalf("upload failed because of a file that is gone: %v", err)
	}
}

// A deletion moves later files up a page, behind a scan in progress.
func TestListingSurvivesConcurrentDelete(t *testing.T) {
	var mu sync.Mutex
	var ids []string
	for i := range 2*listPageSize + 5 {
		ids = append(ids, fmt.Sprintf("%015d", i))
	}
	total := len(ids)
	var f *Fs
	deletions := 0
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
		page := 1
		_, scanErr := fmt.Sscan(r.URL.Query().Get("page"), &page)
		start := min((page-1)*listPageSize, len(ids))
		end := min(start+listPageSize, len(ids))
		for _, id := range ids[start:end] {
			_, _ = fmt.Fprint(w, testCard(id, "f"+id))
		}
		if start == end {
			_, _ = fmt.Fprint(w, `<div class="empty"></div>`)
		}
		if end < len(ids) {
			_, _ = fmt.Fprintf(w, `<a class="page-link" rel="next" href="/user/files?page=%d">`, page+1)
		}
		if scanErr == nil && page == 1 && deletions < maxDisturbedScans {
			deletions++
			f.accountState().apply(listedFile{id: ids[0]})
			ids = ids[1:]
		}
	})
	f = &Fs{client: c}
	entries, err := f.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := total - maxDisturbedScans; len(entries) != want {
		t.Errorf("listed %d files, want %d", len(entries), want)
	}
}

func TestChangesDuringScanAreKept(t *testing.T) {
	s := &mutationSite{files: map[string]string{firstFile: "a"}}
	var f *Fs
	first := true
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		s.serve(w, r)
		if r.URL.Query().Has("page") && first {
			first = false
			f.accountState().apply(listedFile{id: secondFile, name: "b"})
		}
	})
	s.t = t
	f = &Fs{client: c}
	for range 2 { // the scan's own result, then the cached one
		if _, err := f.NewObject(ctx, "b"); err != nil {
			t.Fatal(err)
		}
	}
	f.DirCacheFlush()
	if _, err := f.NewObject(ctx, "b"); !errors.Is(err, fs.ErrorObjectNotFound) {
		t.Fatalf("lookup after a flush returned %v", err)
	}
}
