// Package dfiley provides an interface to the dfiley.com file sharing service.
//
// dfiley has no folders and no public API: the backend drives the web
// app's own endpoints (see docs/api-notes.md). Paths are stored in the
// file name, which the site keeps as-is, slashes included. Names are
// otherwise the original ones. Listings only show rounded sizes, so exact
// sizes are to be fetched with a ranged GET and cached by file ID, as the
// chomikuj backend does. Modification times are not supported.
package dfiley

import (
	"context"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/encoder"
)

const (
	rootURL          = "https://dfiley.com"
	defaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"
	// defaultChunkSize is the chunk size the web uploader uses (getUploadConfig.chunkSize).
	defaultChunkSize = 90 * fs.Mebi
	// maxFileSize is the account's limit (getUploadConfig.maxFileSize, 5.98 GiB).
	maxFileSize = 6421479424
)

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "dfiley",
		Description: "Dfiley.com",
		NewFs:       NewFs,
		Options: []fs.Option{{
			Name:      "email",
			Help:      "Email address of the dfiley account.",
			Required:  true,
			Sensitive: true,
		}, {
			Name:       "password",
			Help:       "Password of the dfiley account.",
			Required:   true,
			IsPassword: true,
			Sensitive:  true,
		}, {
			Name:     "chunk_size",
			Help:     "Upload chunk size.\n\nThe web uploader sends 90 MiB chunks; the server may refuse larger ones.",
			Default:  defaultChunkSize,
			Advanced: true,
		}, {
			Name:     "user_agent",
			Help:     "User-Agent sent to dfiley.com.",
			Default:  defaultUserAgent,
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			Default: encoder.Base |
				encoder.EncodeInvalidUtf8 |
				encoder.EncodeLeftSpace |
				encoder.EncodeRightSpace,
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	Email     string               `config:"email"`
	Password  string               `config:"password"`
	ChunkSize fs.SizeSuffix        `config:"chunk_size"`
	UserAgent string               `config:"user_agent"`
	Enc       encoder.MultiEncoder `config:"encoding"`
}

// Fs represents a dfiley account rooted at a virtual directory.
type Fs struct {
	name     string
	root     string
	opt      Options
	client   *client
	features *fs.Features

	listMu    sync.Mutex
	dirs      map[string]*directory
	expiresAt time.Time
}

type accountKey struct {
	baseURL string
	email   string
}

var publicationLocks sync.Map // accountKey -> *sync.Mutex

func (f *Fs) accountKey() accountKey {
	return accountKey{baseURL: f.client.baseURL, email: f.client.email}
}

// Different roots can publish or replace files in the same flat account.
func (f *Fs) lockPublication() func() {
	lock, _ := publicationLocks.LoadOrStore(f.accountKey(), new(sync.Mutex))
	mutex := lock.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}

// NewFs constructs an Fs for the configured account and root path.
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	if err := configstruct.Set(m, opt); err != nil {
		return nil, err
	}
	f, err := newFs(ctx, name, root, opt, rootURL)
	if f == nil {
		return nil, err
	}
	return f, err
}

func newFs(ctx context.Context, name, root string, opt *Options, baseURL string) (*Fs, error) {
	c, err := newClient(ctx, opt, baseURL)
	if err != nil {
		return nil, err
	}
	f := &Fs{name: name, root: strings.Trim(root, "/"), opt: *opt, client: c}
	f.features = (&fs.Features{DuplicateFiles: true}).Fill(ctx, f)
	if err := c.ensureSession(ctx, nil); err != nil {
		return nil, err
	}
	if f.root != "" {
		dirs, err := f.listDirectories(ctx)
		if err != nil {
			return nil, err
		}
		if dirs[f.root] == nil && findFile(dirs, f.root) != nil {
			parent, _ := path.Split(f.root)
			f.root = strings.TrimSuffix(parent, "/")
			return f, fs.ErrorIsFile
		}
	}
	return f, nil
}

func (f *Fs) Name() string             { return f.name }
func (f *Fs) Root() string             { return f.root }
func (f *Fs) String() string           { return "dfiley:" + f.root }
func (f *Fs) Precision() time.Duration { return fs.ModTimeNotSupported }
func (f *Fs) Hashes() hash.Set         { return hash.Set(hash.None) }
func (f *Fs) Features() *fs.Features   { return f.features }

func (f *Fs) Mkdir(context.Context, string) error { return fs.ErrorNotImplemented }
func (f *Fs) Rmdir(context.Context, string) error { return fs.ErrorNotImplemented }

// Object is a file in the dfiley account.
type Object struct {
	fs     *Fs
	remote string
	id     string
	size   int64
}

func (o *Object) Fs() fs.Info                       { return o.fs }
func (o *Object) Remote() string                    { return o.remote }
func (o *Object) String() string                    { return o.remote }
func (o *Object) ID() string                        { return o.id }
func (o *Object) Size() int64                       { return o.size }
func (o *Object) ModTime(context.Context) time.Time { return time.Time{} }
func (o *Object) Storable() bool                    { return true }

func (o *Object) Hash(context.Context, hash.Type) (string, error) {
	return "", hash.ErrUnsupported
}

func (o *Object) SetModTime(context.Context, time.Time) error { return fs.ErrorCantSetModTime }

func (o *Object) Remove(context.Context) error { return fs.ErrorNotImplemented }

var (
	_ fs.Fs              = (*Fs)(nil)
	_ fs.DirCacheFlusher = (*Fs)(nil)
	_ fs.Mover           = (*Fs)(nil)
	_ fs.DirMover        = (*Fs)(nil)
	_ fs.Object          = (*Object)(nil)
	_ fs.IDer            = (*Object)(nil)
)
