// Package dfiley provides an interface to the dfiley.com file sharing service.
//
// dfiley has no folders and no public API: the backend drives the web
// app's own endpoints (see docs/api-notes.md). Paths are stored in the
// file name, which the site keeps as-is, slashes included. Names are
// otherwise the original ones. Listings only show rounded sizes, so sizes are
// unknown unless exact ones are asked for: those are fetched with a ranged
// GET and cached by file ID, as the chomikuj backend does. Modification times are not supported.
package dfiley

import (
	"context"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rclone/rclone/backend/overview"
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
	// maxFileSize is the account's limit (getUploadConfig.maxFileSize, 5.98 GiB).
	maxFileSize = 6421479424
)

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "dfiley",
		Description: "Dfiley.com",
		NewFs:       NewFs,
		Overview: &overview.BackendConfig{
			Backend:          "dfiley",
			Name:             "Dfiley",
			Tier:             "Tier 4",
			Maintainers:      "Third party",
			FeaturesScore:    1,
			IntegrationTests: "Passing",
			DataIntegrity:    "Size only",
			Performance:      "Low",
			Adoption:         "Experimental",
			Docs:             "Full",
			Security:         "Medium",
			Virtual:          false,
			Remote:           "TestDfiley:",
			Features:         []string{"About", "DirCacheFlush", "DirMove", "DuplicateFiles", "Move", "Purge", "Shutdown"},
			Hashes:           []string{},
			Precision:        int64(fs.ModTimeNotSupported),
		},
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
			Name: "otp_secret_key",
			Help: "TOTP secret key of the account, if it has 2FA enabled.\n\n" +
				"This is the base32 key shown when setting up an authenticator app, not a 6-digit code.",
			IsPassword: true,
			Sensitive:  true,
		}, {
			Name:     "exact_size",
			Help:     "Fetch exact file sizes and cache them between runs. By default, sizes are unknown (-1), as listings only have rounded ones. Enable for sync and restic.",
			Default:  false,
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
	Email        string               `config:"email"`
	Password     string               `config:"password"`
	OTPSecretKey string               `config:"otp_secret_key"`
	ExactSize    bool                 `config:"exact_size"`
	UserAgent    string               `config:"user_agent"`
	Enc          encoder.MultiEncoder `config:"encoding"`
}

// Fs represents a dfiley account rooted at a virtual directory.
type Fs struct {
	name      string
	root      string
	opt       Options
	client    *client
	features  *fs.Features
	sizeCache *sizeCache

	listMu         sync.Mutex
	dirs           map[string]*directory
	expiresAt      time.Time
	listGeneration uint64
}

type accountKey struct {
	baseURL string
	email   string
}

type accountState struct {
	publication sync.Mutex
	generation  atomic.Uint64
}

var accounts sync.Map // accountKey -> *accountState

func (f *Fs) accountKey() accountKey {
	return accountKey{baseURL: f.client.baseURL, email: f.client.email}
}

func (f *Fs) accountState() *accountState {
	key := f.accountKey()
	if state, ok := accounts.Load(key); ok {
		return state.(*accountState)
	}
	state, _ := accounts.LoadOrStore(key, new(accountState))
	return state.(*accountState)
}

// Different roots can publish or replace files in the same flat account.
func (f *Fs) lockPublication() func() {
	mutex := &f.accountState().publication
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
		dirs, listErr := f.listDirectories(ctx)
		if listErr != nil {
			return nil, listErr
		}
		if dirs[f.root] == nil && findFile(dirs, f.root) != nil {
			parent, _ := path.Split(f.root)
			f.root = strings.TrimSuffix(parent, "/")
			err = fs.ErrorIsFile
		}
	}
	f.openSizeCache(ctx)
	return f, err
}

// Name of the remote as passed into NewFs
func (f *Fs) Name() string { return f.name }

// Root of the remote as passed into NewFs
func (f *Fs) Root() string   { return f.root }
func (f *Fs) String() string { return "dfiley:" + f.root }

// Precision reports that modification times are not supported
func (f *Fs) Precision() time.Duration { return fs.ModTimeNotSupported }

// Hashes returns the supported hash types (none)
func (f *Fs) Hashes() hash.Set { return hash.Set(hash.None) }

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features { return f.features }

// Object is a file in the dfiley account.
type Object struct {
	fs     *Fs
	remote string
	id     string
	size   int64
}

// Fs returns the parent Fs
func (o *Object) Fs() fs.Info { return o.fs }

// Remote returns the remote path
func (o *Object) Remote() string { return o.remote }
func (o *Object) String() string {
	if o == nil {
		return "<nil>"
	}
	return o.remote
}

// ID returns the Dfiley file ID
func (o *Object) ID() string { return o.id }

// Size returns the size of the object in bytes
func (o *Object) Size() int64 { return o.size }

// ModTime returns the Unix epoch because dfiley does not store source timestamps.
func (o *Object) ModTime(context.Context) time.Time { return time.Unix(0, 0).UTC() }

// Storable reports that this object can be stored
func (o *Object) Storable() bool { return true }

// Hash is not supported by Dfiley
func (o *Object) Hash(context.Context, hash.Type) (string, error) {
	return "", hash.ErrUnsupported
}

// SetModTime is not supported by Dfiley
func (o *Object) SetModTime(context.Context, time.Time) error { return fs.ErrorCantSetModTime }

var (
	_ fs.Fs              = (*Fs)(nil)
	_ fs.DirCacheFlusher = (*Fs)(nil)
	_ fs.Mover           = (*Fs)(nil)
	_ fs.DirMover        = (*Fs)(nil)
	_ fs.Purger          = (*Fs)(nil)
	_ fs.Abouter         = (*Fs)(nil)
	_ fs.Shutdowner      = (*Fs)(nil)
	_ fs.Object          = (*Object)(nil)
	_ fs.IDer            = (*Object)(nil)
)
