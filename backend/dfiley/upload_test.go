package dfiley

import (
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

func TestPutChunkedOverwrite(t *testing.T) {
	const oldID = "aaaaaaaaaaaaaaa"
	const newID = "bbbbbbbbbbbbbbb"
	const fullPath = "root/sub/世界"
	uploadResponse := readSizeFixture(t, "upload-success.json")
	var mu sync.Mutex
	var uploadID, multipartName string
	var firstAttempts int
	files := map[string]string{oldID: fullPath}
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/user/files":
			fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
			for id, name := range files {
				fmt.Fprintf(w, `<div class="filemanager-file"><input type="checkbox" id="%s"><span class="filemanager-file-title">%s</span><span class="filemanager-file-meta">3 B</span></div>`, id, html.EscapeString(name))
			}
		case "/upload":
			part, header, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, err := io.ReadAll(part)
			_ = part.Close()
			if err != nil {
				t.Error(err)
			}
			if uploadID == "" {
				uploadID, multipartName = r.FormValue("dzuuid"), header.Filename
			}
			for key, want := range map[string]string{"dzuuid": uploadID, "dztotalfilesize": "5", "size": "5", "dzchunksize": "3", "dztotalchunkcount": "2", "upload_auto_delete": "0", "password": ""} {
				if got := r.FormValue(key); got != want {
					t.Errorf("upload %s = %q, want %q", key, got, want)
				}
			}
			if uploadID == "" || header.Filename != multipartName || !strings.HasSuffix(multipartName, ".bin") || r.Header.Get("X-CSRF-TOKEN") != "test-token" {
				t.Error("upload is missing its stable temporary name, upload ID, or CSRF header")
			}
			switch r.FormValue("dzchunkindex") {
			case "0":
				if string(data) != "abc" || r.FormValue("dzchunkbyteoffset") != "0" {
					t.Errorf("invalid first chunk %q", data)
				}
				firstAttempts++
				if firstAttempts == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			case "1":
				if firstAttempts != 2 || string(data) != "de" || r.FormValue("dzchunkbyteoffset") != "3" {
					t.Errorf("invalid second chunk %q after %d attempts at the first", data, firstAttempts)
				}
				files[newID] = multipartName
				_, _ = w.Write(uploadResponse)
			default:
				t.Error("unexpected chunk index")
			}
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
		case "/user/files/" + oldID + "/edit":
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	f := &Fs{root: "root", opt: Options{ChunkSize: 3, Enc: encoder.Base}, client: c}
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
	f := &Fs{root: "root", opt: Options{ChunkSize: 3, Enc: encoder.Base}, client: c}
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
			fmt.Fprint(w, `<meta name="csrf-token" content="test-token">`)
			fmt.Fprintf(w, `<div class="filemanager-file"><input type="checkbox" id="%s"><span class="filemanager-file-title">%s</span></div>`, oldID, originalName)
			if tempName != "" {
				fmt.Fprintf(w, `<div class="filemanager-file"><input type="checkbox" id="%s"><span class="filemanager-file-title">%s</span></div>`, newID, html.EscapeString(tempName))
			}
		case "/upload":
			part, header, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, err := io.ReadAll(part)
			_ = part.Close()
			if string(data) != "x" || err != nil || r.FormValue("dztotalchunkcount") != "1" || r.FormValue("dztotalfilesize") != "1" {
				t.Error("one-byte upload must send a single one-byte chunk")
			}
			tempName = header.Filename
			fmt.Fprint(w, `{"type":"success","download_id":"download_bbbbbbbbbbbbbbb","download_link":"https://dfiley.com/bbbbbbbbbbbbbbb/file","preview_id":null,"preview_link":null}`)
		case "/user/files/" + newID + "/update":
			if r.FormValue("filename") != originalName {
				t.Error("Update must rename to the object's current path")
			}
			http.Redirect(w, r, "/user/files", http.StatusFound)
		case "/user/files/" + newID + "/delete":
			tempName = ""
			http.Redirect(w, r, "/user/files", http.StatusFound)
		case "/user/files/" + newID + "/edit":
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	f := &Fs{opt: Options{ChunkSize: 3, Enc: encoder.Base}, client: c}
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
