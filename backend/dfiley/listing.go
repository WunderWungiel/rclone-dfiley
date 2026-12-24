package dfiley

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

const (
	// directoryCacheTTL limits how old a listing can be when rclone reads it.
	// It stays short because restic looks for other clients' locks.
	directoryCacheTTL = 30 * time.Second
	// publicationCacheTTL applies to uploads and moves. They keep the listing
	// up to date with their own changes, and check any existing file they are
	// about to replace, so they need not read the whole account each time.
	publicationCacheTTL = 5 * time.Minute
	// maxDisturbedScans is how often a scan is repeated because files were
	// deleted during it, before further deletions have to wait for it.
	maxDisturbedScans = 2
)

// accountState is shared by all roots of an account, as they publish and
// replace files in the same flat list.
type accountState struct {
	// publication serializes changes to the names of files. Everything that
	// calls removed or deleteFile holds it.
	publication sync.Mutex
	// scan holds a token while the account is being read. Unlike a mutex,
	// waiting for it can be canceled. It is acquired after publication.
	scan chan struct{}

	mu        sync.Mutex
	files     []listedFile // never modified in place
	scannedAt time.Time    // zero if files is not valid
	version   uint64       // identifies the contents of files

	// These describe what happened during the scan in progress.
	changes   []listedFile // an empty name marks a deletion
	flushed   bool
	disturbed bool
}

func newAccountState() *accountState {
	return &accountState{scan: make(chan struct{}, 1)}
}

func (s *accountState) cached(maxAge time.Duration) ([]listedFile, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	valid := !s.scannedAt.IsZero() && time.Since(s.scannedAt) < maxAge
	return s.files, s.version, valid
}

func (s *accountState) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushLocked()
}

func (s *accountState) flushLocked() {
	s.files = nil
	s.scannedAt = time.Time{}
	s.version++
	s.flushed = true
}

// removed drops the listing after an unknown set of files was deleted.
func (s *accountState) removed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushLocked()
	s.disturbed = true
}

// apply records a confirmed change: a new or renamed file, or a deleted one
// if its name is empty.
func (s *accountState) apply(file listedFile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files = applyChange(s.files, file)
	s.version++
	s.changes = append(s.changes, file)
	if file.name == "" {
		// Later files move up a page, so a scan in progress can miss some.
		s.disturbed = true
	}
}

func applyChange(files []listedFile, change listedFile) []listedFile {
	index := slices.IndexFunc(files, func(file listedFile) bool { return file.id == change.id })
	switch {
	case change.name == "" && index < 0:
		return files
	case change.name == "":
		return slices.Concat(files[:index], files[index+1:])
	case index < 0:
		return slices.Concat([]listedFile{change}, files) // newest first, like the site
	default:
		files = slices.Clone(files)
		files[index] = change
		return files
	}
}

// accountFiles returns the account's files, reading them again if the cached
// listing is older than maxAge.
func (f *Fs) accountFiles(ctx context.Context, maxAge time.Duration) ([]listedFile, uint64, error) {
	for attempt := 0; ; attempt++ {
		final := attempt == maxDisturbedScans
		files, version, disturbed, err := f.readAccount(ctx, maxAge, final)
		if err != nil || !disturbed {
			return files, version, err
		}
		if final {
			return nil, 0, errors.New("dfiley files were deleted while reading the listing")
		}
	}
}

// readAccount makes one attempt at reading the account, and reports whether
// deletions could have hidden files from it. With exclusive set it keeps
// deletions out. A caller that holds the publication lock never gets there,
// because nothing else can delete files meanwhile.
func (f *Fs) readAccount(ctx context.Context, maxAge time.Duration, exclusive bool) (_ []listedFile, _ uint64, disturbed bool, err error) {
	state := f.accountState()
	if exclusive {
		defer f.lockPublication()()
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, false, err
	}
	if files, version, ok := state.cached(maxAge); ok {
		return files, version, false, nil
	}
	select {
	case state.scan <- struct{}{}:
		defer func() { <-state.scan }()
	case <-ctx.Done():
		return nil, 0, false, ctx.Err()
	}
	// Another caller may have read the account while this one waited.
	if files, version, ok := state.cached(maxAge); ok {
		return files, version, false, nil
	}

	state.mu.Lock()
	state.changes, state.flushed, state.disturbed = nil, false, false
	state.mu.Unlock()
	var files []listedFile
	seen := make(map[string]bool)
	err = f.scanFiles(ctx, func(file listedFile) bool {
		if !seen[file.id] {
			seen[file.id] = true
			files = append(files, file)
		}
		return true
	})
	if err != nil {
		return nil, 0, false, err
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if state.disturbed {
		return nil, 0, true, nil
	}
	for _, change := range state.changes {
		files = applyChange(files, change)
	}
	state.version++
	if state.flushed {
		// Good enough for this caller, but something else may have changed.
		state.files, state.scannedAt = nil, time.Time{}
	} else {
		state.files, state.scannedAt = files, time.Now()
	}
	return files, state.version, false, nil
}

// checkListing runs check on the listing. If check fails or can't confirm its
// result, the cached listing may be out of date, so it decides again on a
// fresh one.
func (f *Fs) checkListing(ctx context.Context, check func(map[string]*directory) (confirmed bool, err error)) error {
	dirs, err := f.directories(ctx, publicationCacheTTL)
	if err != nil {
		return err
	}
	if confirmed, err := check(dirs); confirmed && err == nil {
		return nil
	}
	f.DirCacheFlush()
	if dirs, err = f.directories(ctx, publicationCacheTTL); err != nil {
		return err
	}
	_, err = check(dirs)
	return err
}

// hasPath reports whether the file's edit page shows that it still exists
// under fullPath. It is false if the page doesn't tell.
func (f *Fs) hasPath(ctx context.Context, id, fullPath string) bool {
	form, err := f.client.fileEditSettings(ctx, id)
	return err == nil && form.Has("filename") && f.opt.Enc.ToStandardPath(form.Get("filename")) == fullPath
}
