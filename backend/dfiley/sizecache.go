package dfiley

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/kv"
)

// File IDs retain their size across renames. An overwrite creates a new ID.
// The database is shared by all remotes, with keys scoped to the endpoint and
// account so roots and remote aliases can reuse sizes for the same file.
type sizeCache struct {
	mu      sync.RWMutex
	db      *kv.DB
	account string
}

// Serialize acquiring and releasing database references. kv can leave the
// final reference visible to Start briefly while Stop is shutting it down.
var sizeCacheLifecycle sync.Mutex

func (f *Fs) openSizeCache(ctx context.Context) {
	if !f.opt.ExactSize || !kv.Supported() {
		return
	}
	sizeCacheLifecycle.Lock()
	db, err := kv.Start(ctx, "dfiley-size", nil)
	sizeCacheLifecycle.Unlock()
	if err != nil {
		fs.Debugf(f, "Could not open dfiley size cache: %v", err)
		return
	}
	account := f.accountKey()
	digest := sha256.Sum256([]byte(account.baseURL + "\x00" + account.email))
	f.sizeCache = &sizeCache{db: db, account: fmt.Sprintf("%x/", digest)}
}

// Shutdown releases this Fs's reference to the shared cache.
func (f *Fs) Shutdown(context.Context) error {
	c := f.sizeCache
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return nil
	}
	sizeCacheLifecycle.Lock()
	err := c.db.Stop(false)
	sizeCacheLifecycle.Unlock()
	c.db = nil
	return err
}

type sizeCacheOp func(kv.Bucket) error

func (op sizeCacheOp) Do(_ context.Context, b kv.Bucket) error { return op(b) }

// A cache operation can wait for another process to release its database lock.
// Let the caller return promptly on cancellation, while keeping the reference
// alive until the operation finishes.
func (c *sizeCache) do(ctx context.Context, write bool, op sizeCacheOp) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		c.mu.RLock()
		defer c.mu.RUnlock()
		if c.db == nil {
			done <- kv.ErrInactive
			return
		}
		done <- c.db.Do(write, sizeCacheOp(func(b kv.Bucket) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return op(b)
		}))
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *sizeCache) get(ctx context.Context, id string) (int64, bool) {
	if c == nil {
		return 0, false
	}
	size := int64(-1)
	err := c.do(ctx, false, func(b kv.Bucket) error {
		if value := b.Get([]byte(c.account + id)); value != nil {
			var err error
			size, err = strconv.ParseInt(string(value), 10, 64)
			return err
		}
		return nil
	})
	if err != nil {
		if !errors.Is(err, kv.ErrEmpty) && ctx.Err() == nil {
			fs.Debugf(nil, "Could not read dfiley size cache: %v", err)
		}
		return 0, false
	}
	return size, size >= 0
}

func (c *sizeCache) put(ctx context.Context, id string, size int64) {
	if c == nil {
		return
	}
	err := c.do(ctx, true, func(b kv.Bucket) error {
		return b.Put([]byte(c.account+id), strconv.AppendInt(nil, size, 10))
	})
	if err != nil && ctx.Err() == nil {
		fs.Debugf(nil, "Could not write dfiley size cache: %v", err)
	}
}
