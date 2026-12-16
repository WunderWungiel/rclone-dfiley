package dfiley_test

import (
	"testing"

	"github.com/WunderWungiel/rclone-dfiley/backend/dfiley"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
)

func TestIntegration(t *testing.T) {
	remote := *fstest.RemoteName
	if remote == "" {
		t.Skip("see docs/restic-trial.md for the live integration command")
	}

	fstest.Initialise()
	info, name, _, _, err := fs.ConfigFs(remote)
	if err != nil {
		t.Fatalf("load integration remote %q: %v", remote, err)
	}
	if info.Name != "dfiley" {
		t.Fatalf("integration remote %q must use the dfiley backend", remote)
	}
	t.Setenv(fs.ConfigToEnv(name, "exact_size"), "true")
	fstests.Run(t, &fstests.Opt{
		RemoteName: remote,
		NilObject:  (*dfiley.Object)(nil),
	})
}
