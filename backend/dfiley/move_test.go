package dfiley

import (
	"errors"
	"fmt"
	"html"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/encoder"
)

func TestServerSideMove(t *testing.T) {
	const first = "aaaaaaaaaaaaaaa"
	const second = "bbbbbbbbbbbbbbb"
	const sibling = "ccccccccccccccc"
	const source = "from/tree"
	const destination = "to/renamed"
	var mu sync.Mutex
	files := map[string]string{
		first: source + "/file", second: source + "/sub/世界", sibling: source + "-other/ file",
	}
	var renamed []string
	rejectSecond := false
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/user/files" {
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
			for id, name := range files {
				_, _ = fmt.Fprintf(w, `<div class="filemanager-file"><input type="checkbox" id="%s"><span class="filemanager-file-title">%s</span><span class="filemanager-file-meta">3 B</span></div>`, id, html.EscapeString(name))
			}
			return
		}
		id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/user/files/"), "/")
		if _, ok := files[id]; !ok {
			http.NotFound(w, r)
			return
		}
		switch {
		case action == "edit" && r.Method == http.MethodGet:
			_, _ = fmt.Fprintf(w, `<form method="post" action="/user/files/%s/update"><select name="access_status"><option value="0">Private</option><option value="1" selected>Public</option></select><input name="password" value="file password"></form>`, id)
		case action == "update" && r.Method == http.MethodPost:
			if !strings.HasSuffix(r.Referer(), "/user/files") {
				http.Redirect(w, r, "/user/files/"+id+"/edit", http.StatusFound)
				return
			}
			if r.FormValue("access_status") != "1" || r.FormValue("password") != "file password" {
				t.Error("rename must preserve the edit form's access settings")
			}
			renamed = append(renamed, id)
			if id != second || !rejectSecond {
				files[id] = r.FormValue("filename")
			}
			http.Redirect(w, r, "/user/files", http.StatusFound)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	opt := Options{Enc: encoder.Base | encoder.EncodeLeftSpace}
	src := &Fs{root: "from", opt: opt, client: c}
	dst := &Fs{root: "to", opt: opt, client: c}
	src.features = (&fs.Features{}).Fill(ctx, src)
	dst.features = (&fs.Features{}).Fill(ctx, dst)
	if dst.features.Move == nil || dst.features.DirMove == nil {
		t.Fatal("rclone move features are missing")
	}
	if _, err := src.List(ctx, "tree"); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.List(ctx, "renamed"); !errors.Is(err, fs.ErrorDirNotFound) {
		t.Fatalf("destination lookup before move returned %v", err)
	}
	if err := src.features.DirMove(ctx, src, "tree", "tree"); !errors.Is(err, fs.ErrorDirExists) {
		t.Fatalf("move onto source directory returned %v", err)
	}
	if err := dst.features.DirMove(ctx, src, "tree", strings.Repeat("x", 250)); err == nil || !strings.Contains(err.Error(), "255") {
		t.Fatalf("overlong directory move returned %v", err)
	}
	mu.Lock()
	if len(renamed) != 0 {
		t.Error("directory move renamed a file before validating all destination paths")
	}
	mu.Unlock()
	if err := dst.features.DirMove(ctx, src, "tree", "renamed"); err != nil {
		t.Fatal(err)
	}
	if _, err := src.List(ctx, "tree"); !errors.Is(err, fs.ErrorDirNotFound) {
		t.Fatalf("old directory listing returned %v", err)
	}
	o, err := dst.NewObject(ctx, "renamed/sub/世界")
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	rejectSecond = true
	mu.Unlock()
	if _, err := src.features.Move(ctx, o, "tree/moved"); err == nil {
		t.Fatal("a redirect without a stored rename was accepted")
	}
	mu.Lock()
	rejectSecond = false
	mu.Unlock()
	moved, err := src.features.Move(ctx, o, "tree/moved")
	if err != nil {
		t.Fatal(err)
	}
	if moved.Remote() != "tree/moved" || moved.Fs() != src || moved.Size() != -1 || moved.(fs.IDer).ID() != second {
		t.Fatalf("unexpected moved object %v", moved)
	}
	if _, err := dst.NewObject(ctx, "renamed/sub/世界"); !errors.Is(err, fs.ErrorObjectNotFound) {
		t.Fatalf("old file lookup returned %v", err)
	}
	mu.Lock()
	if files[first] != destination+"/file" || files[second] != source+"/moved" || files[sibling] != source+"-other/ file" || len(renamed) != 4 {
		t.Errorf("unexpected files %v after renaming %v", files, renamed)
	}
	mu.Unlock()

	webFile, err := src.NewObject(ctx, "tree-other/ file")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.features.Move(ctx, webFile, "tree-other/moved"); err != nil {
		t.Fatalf("moving a file named through the web UI: %v", err)
	}
}
