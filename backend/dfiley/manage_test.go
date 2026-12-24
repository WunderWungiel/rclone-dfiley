package dfiley

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/rclone/rclone/fs"
)

func TestRemoveAndPurge(t *testing.T) {
	const sibling = "aaaaaaaaaaaaaaa"
	const removed = "bbbbbbbbbbbbbbb"
	const outside = "ccccccccccccccc"
	var mu sync.Mutex
	files := map[string]string{
		sibling: "root/tree-other/file",
		removed: "root/single",
		outside: "other/file",
	}
	for i := range 21 {
		files[fmt.Sprintf("%015d", i)] = "root/tree/nested/file"
	}
	var batches []int
	ignoreBulkDelete := true
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/user/files":
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
			var ids []string
			for id := range files {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			start := min(max(0, page-1)*20, len(ids))
			end := min(start+20, len(ids))
			for _, id := range ids[start:end] {
				_, _ = fmt.Fprintf(w, `<div class="filemanager-file"><input type="checkbox" id="%s"><span class="filemanager-file-title">%s</span></div>`, id, files[id])
			}
			if end < len(ids) {
				_, _ = fmt.Fprintf(w, `<a class="page-link" rel="next" href="?page=%d">Next</a>`, max(1, page)+1)
			}
		case "/user/files/" + removed + "/delete":
			if r.Method != http.MethodPost || r.FormValue("_method") != "DELETE" || r.Header.Get("X-CSRF-TOKEN") == "" {
				t.Error("invalid single-file delete request")
			}
			if _, found := files[removed]; !found {
				http.NotFound(w, r)
				return
			}
			delete(files, removed)
			http.Redirect(w, r, "/user/files", http.StatusFound)
		case "/user/files/" + removed + "/edit":
			http.NotFound(w, r)
		case "/user/files/delete/all":
			if r.Method != http.MethodPost || r.Header.Get("X-CSRF-TOKEN") == "" {
				t.Error("invalid bulk delete request")
			}
			ids := strings.Split(r.FormValue("ids"), ",")
			batches = append(batches, len(ids))
			for _, id := range ids {
				if !strings.HasPrefix(files[id], "root/tree/") {
					t.Errorf("unexpected purge ID %q", id)
				} else if !ignoreBulkDelete {
					delete(files, id)
				}
			}
			http.Redirect(w, r, "/user/files", http.StatusFound)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	f := &Fs{root: "root", client: c}
	features := (&fs.Features{}).Fill(ctx, f)
	if features.Purge == nil {
		t.Fatal("rclone purge feature is missing")
	}
	if err := f.Mkdir(ctx, "empty"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.List(ctx, "empty"); !errors.Is(err, fs.ErrorDirNotFound) {
		t.Fatalf("listing an empty virtual directory returned %v", err)
	}
	if err := f.Rmdir(ctx, "tree"); !errors.Is(err, fs.ErrorDirectoryNotEmpty) {
		t.Fatalf("rmdir on nonempty virtual directory returned %v", err)
	}
	o, err := f.NewObject(ctx, "single")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := o.Remove(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.NewObject(ctx, "single"); !errors.Is(err, fs.ErrorObjectNotFound) {
		t.Fatalf("removed file lookup returned %v", err)
	}
	if err := features.Purge(ctx, ".."); err == nil {
		t.Fatal("purge accepted a path outside the configured root")
	}
	if err := features.Purge(ctx, "tree"); err == nil {
		t.Fatal("purge accepted a redirect without deletion")
	}
	mu.Lock()
	ignoreBulkDelete = false
	batches = nil
	mu.Unlock()
	if err := features.Purge(ctx, "tree"); err != nil {
		t.Fatal(err)
	}
	if err := f.Rmdir(ctx, "tree"); err != nil {
		t.Fatalf("rmdir after purge returned %v", err)
	}
	if err := features.Purge(ctx, "tree"); !errors.Is(err, fs.ErrorDirNotFound) {
		t.Fatalf("purge of a missing directory returned %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(batches, []int{20, 1}) || len(files) != 2 || files[sibling] == "" || files[outside] == "" {
		t.Fatalf("purge produced batches %v and left files %v", batches, files)
	}
}

func TestAbout(t *testing.T) {
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/files":
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">
<script>
let uploadConfig = {
    clientReminingSpace: "2097151999799",
    maxFileSize: 6421479424,
};
let uploadConfigObjects = JSON.stringify(uploadConfig),
    getUploadConfig = JSON.parse(uploadConfigObjects);
</script>`)
		default:
			http.NotFound(w, r)
		}
	})
	f := &Fs{root: "subdir", client: c}
	features := (&fs.Features{}).Fill(ctx, f)
	if features.About == nil {
		t.Fatal("rclone about feature is missing")
	}
	usage, err := features.About(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if usage.Free == nil || *usage.Free != 2097151999799 || usage.Total != nil || usage.Used != nil {
		t.Errorf("unexpected quota %+v", usage)
	}
}
