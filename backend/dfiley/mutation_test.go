package dfiley

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/object"
)

const (
	firstFile  = "aaaaaaaaaaaaaaa"
	secondFile = "bbbbbbbbbbbbbbb"
	uploadFile = "ccccccccccccccc"
)

type mutationSite struct {
	mu           sync.Mutex
	files        map[string]string
	listCalls    int
	rejectRename string
	changeRename string
	rejectDelete string
	cancelDelete context.CancelFunc
	badUpload    bool
	tempName     string
	t            *testing.T
}

func (s *mutationSite) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.URL.Path {
	case "/user/files":
		if r.URL.Query().Has("page") {
			s.listCalls++
		}
		_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
		if len(s.files) == 0 {
			_, _ = fmt.Fprint(w, `<div class="empty"></div>`)
		}
		for id, name := range s.files {
			_, _ = fmt.Fprintf(w, `<div class="filemanager-file"><input type="checkbox" id="%s"><span class="filemanager-file-title">%s</span></div>`, id, html.EscapeString(name))
		}
	case "/upload/direct":
		if r.Method != http.MethodPost {
			s.t.Errorf("unexpected direct upload method %s", r.Method)
		}
		s.tempName = r.FormValue("name")
		if !strings.HasSuffix(s.tempName, ".bin") || r.FormValue("size") != "3" ||
			r.FormValue("upload_auto_delete") != "0" || r.FormValue("password") != "" {
			s.t.Errorf("invalid direct upload start: %v", r.PostForm)
		}
		_, _ = fmt.Fprintf(w, `{"type":"success","token":"token","part_size":16,"parts":[{"part_number":1,"url":"http://%s/upload-part/1"}]}`, r.Host)
	case "/upload-part/1":
		if r.Method != http.MethodPut {
			s.t.Errorf("unexpected upload part method %s", r.Method)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != "abc" {
			s.t.Errorf("upload part body %q: %v", data, err)
		}
		w.Header().Set("ETag", `"etag"`)
		w.WriteHeader(http.StatusOK)
	case "/upload/direct/complete":
		if r.Method != http.MethodPost || r.FormValue("token") != "token" {
			s.t.Errorf("invalid direct upload completion")
		}
		var parts []directUploadPart
		if err := json.Unmarshal([]byte(r.FormValue("parts")), &parts); err != nil || len(parts) != 1 ||
			parts[0].PartNumber != 1 || parts[0].ETag != `"etag"` {
			s.t.Errorf("invalid completed parts %q: %v", r.FormValue("parts"), err)
		}
		s.files[uploadFile] = s.tempName
		if s.badUpload {
			_, _ = fmt.Fprint(w, "{")
			return
		}
		_, _ = fmt.Fprintf(w, `{"type":"success","download_id":"download_%s"}`, uploadFile)
	default:
		id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/user/files/"), "/")
		if _, ok := s.files[id]; !ok {
			http.NotFound(w, r)
			return
		}
		switch action {
		case "edit":
			_, _ = fmt.Fprintf(w, `<form action="/user/files/%s/update"><input name="filename" value="%s"><input name="access_status" value="0"></form>`, id, html.EscapeString(s.files[id]))
		case "update":
			if id != s.rejectRename {
				name := r.FormValue("filename")
				if id == s.changeRename && strings.HasPrefix(name, "to/") {
					name += "-changed"
				}
				s.files[id] = name
			}
			http.Redirect(w, r, "/user/files", http.StatusFound)
		case "delete":
			if id != s.rejectDelete {
				delete(s.files, id)
			} else if s.cancelDelete != nil {
				s.cancelDelete()
			}
			http.Redirect(w, r, "/user/files", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}
}

func (s *mutationSite) mount(t *testing.T) (context.Context, *Fs) {
	s.t = t
	ctx, c := testClient(t, s.serve)
	return ctx, &Fs{client: c, opt: Options{}}
}

func putTestFile(ctx context.Context, f *Fs, remote string) (fs.Object, error) {
	src := object.NewStaticObjectInfo(remote, time.Time{}, 3, true, nil, f)
	return f.Put(ctx, strings.NewReader("abc"), src)
}

func TestMutationsRejectFileAncestor(t *testing.T) {
	s := &mutationSite{files: map[string]string{firstFile: "parent", secondFile: "tree/file"}}
	ctx, f := s.mount(t)
	o, err := f.NewObject(ctx, "tree/file")
	if err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func() error{
		"put":      func() error { _, err := putTestFile(ctx, f, "parent/sub/name"); return err },
		"move":     func() error { _, err := f.Move(ctx, o, "parent/sub/name"); return err },
		"dir move": func() error { return f.DirMove(ctx, f, "tree", "parent/sub/tree") },
	} {
		t.Run(name, func(t *testing.T) {
			if err := run(); !errors.Is(err, fs.ErrorIsFile) {
				t.Fatalf("mutation under a file returned %v", err)
			}
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.files) != 2 || s.files[secondFile] != "tree/file" || s.files[firstFile] != "parent" {
		t.Fatalf("rejected mutations changed the account: %v", s.files)
	}
}

func TestRemoveInvalidatesOtherRootsWithoutRescanningAccount(t *testing.T) {
	s := &mutationSite{files: map[string]string{firstFile: "dir/file"}}
	ctx, f := s.mount(t)
	other, err := newFs(ctx, "other", "dir", &Options{
		Email:     f.client.email,
		Password:  obscure.MustObscure(f.client.password),
		UserAgent: defaultUserAgent,
	}, f.client.baseURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.NewObject(ctx, "file"); err != nil {
		t.Fatal(err)
	}
	o, err := f.NewObject(ctx, "dir/file")
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	before := s.listCalls
	s.mu.Unlock()
	if err := o.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	duringRemove := s.listCalls - before
	s.mu.Unlock()
	if duringRemove != 0 {
		s.t.Errorf("Remove made %d listing requests when the edit endpoint already confirmed absence", duringRemove)
	}
	if _, err := other.NewObject(ctx, "file"); !errors.Is(err, fs.ErrorObjectNotFound) {
		t.Fatalf("lookup through the other root returned %v", err)
	}
}

func TestDirMoveRollsBackRejectedRenameAndCanRetry(t *testing.T) {
	s := &mutationSite{files: map[string]string{firstFile: "from/a", secondFile: "from/b"}, rejectRename: secondFile}
	ctx, f := s.mount(t)
	if err := f.DirMove(ctx, f, "from", "to"); err == nil {
		t.Fatal("expected a rejected directory move")
	}
	if _, err := f.NewObject(ctx, "from/a"); err != nil {
		s.t.Errorf("accepted rename was not rolled back: %v", err)
	}
	s.mu.Lock()
	s.rejectRename = ""
	before := s.listCalls
	s.mu.Unlock()
	if err := f.DirMove(ctx, f, "from", "to"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files[firstFile] != "to/a" || s.files[secondFile] != "to/b" {
		s.t.Errorf("retry left files at %v", s.files)
	}
	if calls := s.listCalls - before; calls > 2 {
		s.t.Errorf("successful two-file DirMove made %d listing passes, want at most two", calls)
	}
}

func TestDirMoveRejectsFileDirectoryCollisionInSource(t *testing.T) {
	s := &mutationSite{files: map[string]string{firstFile: "from/a", secondFile: "from/a/b"}}
	ctx, f := s.mount(t)
	if err := f.DirMove(ctx, f, "from", "to"); !errors.Is(err, fs.ErrorIsDir) {
		t.Fatalf("moving a file and directory with the same path returned %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files[firstFile] != "from/a" || s.files[secondFile] != "from/a/b" {
		t.Fatalf("rejected move changed the account: %v", s.files)
	}
}

func TestDirMoveRestoresNameAfterServerChangesDestination(t *testing.T) {
	s := &mutationSite{files: map[string]string{firstFile: "from/a"}, changeRename: firstFile}
	ctx, f := s.mount(t)
	if err := f.DirMove(ctx, f, "from", "to"); err == nil {
		t.Fatal("expected a changed destination name to fail verification")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files[firstFile] != "from/a" {
		t.Fatalf("failed move left the file at %q", s.files[firstFile])
	}
}

func TestPutRecoversCommittedUploadWithUnreadableResponse(t *testing.T) {
	s := &mutationSite{files: map[string]string{}, badUpload: true}
	ctx, f := s.mount(t)
	o, err := putTestFile(ctx, f, "target")
	if err != nil || o == nil || o.(fs.IDer).ID() != uploadFile {
		t.Fatalf("recovering upload returned %v, %v", o, err)
	}
	entries, err := f.List(ctx, "")
	if err != nil || len(entries) != 1 || entries[0].Remote() != "target" {
		t.Fatalf("account lists %v, %v", entries, err)
	}
}

func TestOverwriteKeepsOnlyOriginalIfDeleteIsRejected(t *testing.T) {
	s := &mutationSite{files: map[string]string{firstFile: "target"}, rejectDelete: firstFile}
	ctx, f := s.mount(t)
	if _, err := putTestFile(ctx, f, "target"); err == nil {
		t.Fatal("expected an overwrite with a rejected delete to fail")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.files) != 1 || s.files[firstFile] != "target" {
		t.Fatalf("failed overwrite left %v", s.files)
	}
}

func TestCanceledOverwriteRollsBackWhenOriginalSurvives(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &mutationSite{
		files:        map[string]string{firstFile: "target"},
		rejectDelete: firstFile,
		cancelDelete: cancel,
	}
	_, f := s.mount(t)
	if _, err := putTestFile(ctx, f, "target"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected a canceled overwrite, got %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.files) != 1 || s.files[firstFile] != "target" {
		t.Fatalf("canceled overwrite left %v", s.files)
	}
}
