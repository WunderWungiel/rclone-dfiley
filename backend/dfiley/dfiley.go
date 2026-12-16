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
	"errors"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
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

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	return nil, errors.New("dfiley: not implemented yet")
}
