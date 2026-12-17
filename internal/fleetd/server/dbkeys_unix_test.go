//go:build !windows

package server

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// Kubernetes gives the files of a volume to the pod's fsGroup, read and
// write, each time it mounts it: the OAuth key file is still taken.
func TestOAuthKeyFileOfTheGroup(t *testing.T) {
	key := bytes.Repeat([]byte{0x3c}, oauthKeySize)
	group := func(f *fleet) {
		writeOAuthKey(key)(f)
		file := filepath.Join(f.cfg.DataDir, oauthKeyFile)
		if err := os.Chmod(file, 0o660); err != nil { //nolint:gosec // as Kubernetes leaves it
			f.t.Fatal(err)
		}
		fi, err := os.Stat(file)
		if err != nil {
			f.t.Fatal(err)
		}
		gid := int(fi.Sys().(*syscall.Stat_t).Gid)
		groups, _ := os.Getgroups()
		if gid != os.Getegid() && !slices.Contains(groups, gid) {
			f.t.Skipf("the file's group %d is not one of ours", gid)
		}
	}
	f := newFleet(t, withPoolTokens, group)
	if _, err := os.Stat(filepath.Join(f.cfg.DataDir, oauthKeyFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the file is still there: %v", err)
	}
	got, err := f.srv.store.Secret(t.Context(), oauthKeyName, oauthKeySize, func() ([]byte, error) { return nil, errors.New("asked") })
	if err != nil || !bytes.Equal(got, key) {
		t.Errorf("%v", err)
	}
}
