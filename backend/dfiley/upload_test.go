package dfiley

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/kv"
)

func TestPutDirectOverwrite(t *testing.T) {
	const oldID = "aaaaaaaaaaaaaaa"
	const newID = "bbbbbbbbbbbbbbb"
	const fullPath = "root/sub/世界"
	uploadResponse := readSizeFixture(t, "upload-success.json")
	var mu sync.Mutex
	var multipartName string
	var firstAttempts int
	files := map[string]string{oldID: fullPath}
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/user/files":
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
			for id, name := range files {
				_, _ = fmt.Fprintf(w, `<div class="filemanager-file"><input type="checkbox" id="%s"><span class="filemanager-file-title">%s</span><span class="filemanager-file-meta">3 B</span></div>`, id, html.EscapeString(name))
			}
		case "/upload/direct":
			if r.Method != http.MethodPost {
				t.Errorf("unexpected method %s", r.Method)
			}
			multipartName = r.FormValue("name")
			for key, want := range map[string]string{"name": multipartName, "size": "5", "password": "", "upload_auto_delete": "0"} {
				if got := r.FormValue(key); got != want {
					t.Errorf("direct upload %s = %q, want %q", key, got, want)
				}
			}
			if !strings.HasSuffix(multipartName, ".bin") || r.Header.Get("X-CSRF-TOKEN") != "test-token" ||
				!strings.HasSuffix(r.Header.Get("Referer"), "/user/files") {
				t.Error("direct upload is missing its temporary name, CSRF header, or Referer")
			}
			_, _ = fmt.Fprintf(w, `{"type":"success","token":"upload-token","part_size":3,"parts":[{"part_number":1,"url":"http://%s/part/1"},{"part_number":2,"url":"http://%s/part/2"}]}`, r.Host, r.Host)
		case "/part/1":
			if r.Method != http.MethodPut {
				t.Errorf("unexpected part method %s", r.Method)
			}
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != "abc" {
				t.Errorf("invalid first part %q: %v", data, err)
			}
			firstAttempts++
			if firstAttempts == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("ETag", `"etag-1"`)
			w.WriteHeader(http.StatusOK)
		case "/part/2":
			if r.Method != http.MethodPut {
				t.Errorf("unexpected part method %s", r.Method)
			}
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != "de" || firstAttempts != 2 {
				t.Errorf("invalid second part %q after %d attempts at the first: %v", data, firstAttempts, err)
			}
			w.Header().Set("ETag", `"etag-2"`)
			w.WriteHeader(http.StatusOK)
		case "/upload/direct/complete":
			if r.FormValue("token") != "upload-token" || r.Header.Get("X-CSRF-TOKEN") != "test-token" {
				t.Error("completion is missing the upload token or CSRF header")
			}
			var parts []directUploadPart
			if err := json.Unmarshal([]byte(r.FormValue("parts")), &parts); err != nil || len(parts) != 2 ||
				parts[0] != (directUploadPart{PartNumber: 1, ETag: `"etag-1"`}) ||
				parts[1] != (directUploadPart{PartNumber: 2, ETag: `"etag-2"`}) {
				t.Errorf("invalid completed parts %q: %v", r.FormValue("parts"), err)
			}
			files[newID] = multipartName
			_, _ = w.Write(uploadResponse)
		case "/user/files/" + newID + "/update":
			if files[oldID] != fullPath || files[newID] != multipartName || r.FormValue("filename") != fullPath || r.FormValue("access_status") != "0" {
				t.Error("rename must publish the new upload under the full path while the original still exists")
			}
			files[newID] = r.FormValue("filename")
			http.Redirect(w, r, "/user/files", http.StatusFound)
		case "/user/files/" + oldID + "/delete":
			if files[newID] != fullPath || r.FormValue("_method") != "DELETE" {
				t.Error("delete must follow publication of the replacement")
			}
			delete(files, oldID)
			http.Redirect(w, r, "/user/files", http.StatusFound)
		case "/user/files/" + oldID + "/edit", "/user/files/" + newID + "/edit":
			id := strings.Split(r.URL.Path, "/")[3]
			name, ok := files[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = fmt.Fprintf(w, `<form action="/user/files/%s/update"><input name="filename" value="%s"><input name="access_status" value="0"></form>`, id, html.EscapeString(name))
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	f := &Fs{root: "root", opt: Options{Enc: encoder.Base}, client: c}
	old, err := f.NewObject(ctx, "sub/世界")
	if err != nil || old.(fs.IDer).ID() != oldID {
		t.Fatalf("initial lookup returned %v, %v", old, err)
	}
	if kv.Supported() {
		setTestSizeCacheDir(t)
		f.opt.ExactSize = true
		f.openSizeCache(ctx)
		t.Cleanup(func() {
			if err := f.Shutdown(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	src := object.NewStaticObjectInfo("sub/世界", old.ModTime(ctx), 5, true, nil, f)
	got, err := f.Put(ctx, strings.NewReader("abcde"), src)
	if err != nil {
		t.Fatal(err)
	}
	if got.(fs.IDer).ID() != newID || got.Size() != 5 {
		t.Errorf("Put returned ID %s and size %d", got.(fs.IDer).ID(), got.Size())
	}
	got, err = f.NewObject(ctx, src.Remote())
	if err != nil || got.(fs.IDer).ID() != newID {
		t.Fatalf("lookup after Put returned %v, %v", got, err)
	}
	if f.opt.ExactSize && got.Size() != 5 {
		t.Fatalf("lookup after Put has size %d, want 5", got.Size())
	}
}

func TestPutRejectsOverlongEncodedPath(t *testing.T) {
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("overlong path should be rejected before making a request")
		w.WriteHeader(http.StatusBadRequest)
	})
	f := &Fs{root: "root", opt: Options{Enc: encoder.Base}, client: c}
	src := object.NewStaticObjectInfo(strings.Repeat("世", 251), time.Time{}, 0, true, nil, f)
	_, err := f.Put(ctx, strings.NewReader(""), src)
	if err == nil || !strings.Contains(err.Error(), "255") {
		t.Fatalf("overlong path returned %v", err)
	}
}

func TestUpdatePreservesOriginalWhenRenameIsRejected(t *testing.T) {
	const oldID = "aaaaaaaaaaaaaaa"
	const newID = "bbbbbbbbbbbbbbb"
	originalName := strings.Repeat("世", 255)
	var mu sync.Mutex
	var tempName string
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/user/files":
			_, _ = fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
			_, _ = fmt.Fprintf(w, `<div class="filemanager-file"><input type="checkbox" id="%s"><span class="filemanager-file-title">%s</span></div>`, oldID, originalName)
			if tempName != "" {
				_, _ = fmt.Fprintf(w, `<div class="filemanager-file"><input type="checkbox" id="%s"><span class="filemanager-file-title">%s</span></div>`, newID, html.EscapeString(tempName))
			}
		case "/upload/direct":
			tempName = r.FormValue("name")
			if r.FormValue("size") != "1" || !strings.HasSuffix(tempName, ".bin") {
				t.Error("one-byte direct upload must send its size and temporary name")
			}
			_, _ = fmt.Fprintf(w, `{"type":"success","token":"token","part_size":16,"parts":[{"part_number":1,"url":"http://%s/part/1"}]}`, r.Host)
		case "/part/1":
			data, err := io.ReadAll(r.Body)
			if string(data) != "x" || err != nil || r.Method != http.MethodPut {
				t.Error("one-byte upload must send a single one-byte part")
			}
			w.Header().Set("ETag", `"etag"`)
			w.WriteHeader(http.StatusOK)
		case "/upload/direct/complete":
			_, _ = fmt.Fprint(w, `{"type":"success","download_id":"download_bbbbbbbbbbbbbbb","download_link":"https://dfiley.com/bbbbbbbbbbbbbbb/file","preview_id":null,"preview_link":null}`)
		case "/user/files/" + newID + "/update":
			if r.FormValue("filename") != originalName {
				t.Error("Update must rename to the object's current path")
			}
			http.Redirect(w, r, "/user/files", http.StatusFound)
		case "/user/files/" + newID + "/delete":
			tempName = ""
			http.Redirect(w, r, "/user/files", http.StatusFound)
		case "/user/files/" + oldID + "/edit":
			_, _ = fmt.Fprintf(w, `<form action="/user/files/%s/update"><input name="filename" value="%s"><input name="access_status" value="0"></form>`, oldID, originalName)
		case "/user/files/" + newID + "/edit":
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	f := &Fs{opt: Options{Enc: encoder.Base}, client: c}
	o, err := f.NewObject(ctx, originalName)
	if err != nil {
		t.Fatal(err)
	}
	src := object.NewStaticObjectInfo("different-source-name", time.Time{}, 1, true, nil, f)
	if err := o.Update(ctx, strings.NewReader("x"), src); err == nil || !strings.Contains(err.Error(), "did not store") {
		t.Fatalf("Update returned %v", err)
	}
	if o.(fs.IDer).ID() != oldID {
		t.Error("failed update changed the original object's ID")
	}
	mu.Lock()
	defer mu.Unlock()
	if tempName != "" {
		t.Error("failed update left a temporary file")
	}
}
