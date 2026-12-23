package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/htcondor/htc-fleet/internal/acl"
)

// trustedUID is the user, besides root, whose files are as good as root's.
// Tests, which do not run as root, set it to their own.
var trustedUID uint32

// syncFile makes a write last through a power cut. Tests do without.
var syncFile = (*os.File).Sync

// lchown gives a file to an account. Tests, which cannot, keep the owner in
// ownerOf.
var lchown = os.Lchown

// ownerOf is the user that owns a file.
var ownerOf = func(st *syscall.Stat_t) uint32 { return st.Uid }

// writeFile replaces path in one step. The temporary file is made in tmpDir,
// which must be on the same filesystem, so that nobody watching path's own
// directory ever sees it.
func writeFile(tmpDir, path string, data []byte, mode fs.FileMode) error {
	return writeOwned(tmpDir, path, data, mode, -1, -1)
}

// writeOwned is writeFile of a file that belongs to uid and gid, unless they
// are -1.
func writeOwned(tmpDir, path string, data []byte, mode fs.FileMode, uid, gid int) (err error) {
	f, err := os.CreateTemp(tmpDir, ".new-")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if uid >= 0 {
		if err = lchown(f.Name(), uid, gid); err != nil {
			return err
		}
	}
	if err = errors.Join(f.Chmod(mode), syncFile(f)); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(path string) error {
	d, err := os.Open(path) //nolint:gosec // our own directory
	if err != nil {
		return err
	}
	return errors.Join(syncFile(d), d.Close())
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(filepath.Dir(path), path, append(data, '\n'), 0o600)
}

// readJSON leaves v alone if there is no such file.
func readJSON(path string, v any) error {
	data, err := os.ReadFile(path) //nolint:gosec // our own file
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// makeDir makes a directory with exactly this mode.
func makeDir(path string, mode fs.FileMode) error {
	if err := os.MkdirAll(path, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// checkOwnedByRoot reports an error unless only root can change what path
// leads to: no part of it is a symbolic link, and every directory above it
// belongs to root and is writable by root alone, by its mode and by any access
// control list. If whole is set, the same goes for what path names. The links
// in systemLinks are followed.
func checkOwnedByRoot(path string, whole bool) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("%s is not a clean absolute path", path)
	}
	for _, link := range systemLinks {
		if path == link || strings.HasPrefix(path, link+"/") {
			path = "/private" + path
		}
	}
	at := "/"
	rest := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i := -1; i < len(rest); i++ {
		if i >= 0 {
			at = filepath.Join(at, rest[i])
		}
		info, err := os.Lstat(at)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link", at)
		}
		if i == len(rest)-1 && !whole {
			break
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || ownerOf(st) != 0 && ownerOf(st) != trustedUID {
			return fmt.Errorf("%s does not belong to root", at)
		}
		if info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s can be changed by users other than root", at)
		}
		if err := acl.Check(at); err != nil {
			return err
		}
	}
	return nil
}

// checkRootFile is checkOwnedByRoot of a whole path that must end in a
// regular file, such as a file of settings: not a FIFO, device or directory.
func checkRootFile(path string) error {
	if err := checkOwnedByRoot(path, true); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return nil
}

// makeBindSource makes the missing directories of a bind source whose nearest
// existing parent only root can change.
func makeBindSource(path string) error {
	if _, err := os.Lstat(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(path)
	if err := makeBindSource(parent); err != nil {
		return err
	}
	if err := checkOwnedByRoot(parent, true); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o755); err != nil { //nolint:gosec // release.Mount promises 0755
		return err
	}
	return os.Chmod(path, 0o755) //nolint:gosec // whatever the umask
}
