package dfiley

import (
	"os"
	"os/exec"
	"testing"

	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/lib/kv"
)

func TestSizeCachePersists(t *testing.T) {
	if !kv.Supported() {
		t.Skip("persistent cache is unavailable on this platform")
	}
	const id = "bbbbbbbbbbbbbbb"
	const size = 1234567
	const childCacheDir = "DFILEY_TEST_SIZE_CACHE_DIR"
	ctx := t.Context()
	f := &Fs{opt: Options{ExactSize: true}, client: &client{baseURL: rootURL, email: "cache@example.test"}}
	if dir := os.Getenv(childCacheDir); dir != "" {
		if err := config.SetCacheDir(dir); err != nil {
			t.Fatal(err)
		}
		f.openSizeCache(ctx)
		if got, ok := f.sizeCache.get(ctx, id); !ok || got != size {
			t.Fatalf("reopened cache returned (%d, %t), want (%d, true)", got, ok, size)
		}
		if err := f.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		return
	}

	setTestSizeCacheDir(t)
	f.openSizeCache(ctx)
	f.sizeCache.put(ctx, id, size)
	if err := f.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestSizeCachePersists$")
	// kv clears its database on startup when argv[0] ends in ".test".
	cmd.Args[0] = "dfiley-size-cache-test"
	cmd.Env = append(os.Environ(), childCacheDir+"="+config.GetCacheDir())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("reopening cache in a new process: %v\n%s", err, output)
	}
}
