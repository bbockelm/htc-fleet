package guard

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// SharedDirs are where an account can leave files outside a job's directory.
var SharedDirs = []string{"/private/tmp", "/private/var/tmp", "/Users/Shared"}

// UserDirs is where macOS keeps a directory for each account's temporary files
// and caches, the compiled Metal shaders among them.
const UserDirs = "/private/var/folders"

// Wipe removes all that uid owns at the top of the shared directories, all
// within the account's directories below userDirs, and every job's directory
// below execute but the one that holds keep, whoever owns it. The account must
// have no processes.
func Wipe(uid int, shared []string, userDirs, execute, keep string) error {
	if uid == 0 {
		return errors.New("refusing to wipe root's files")
	}
	var errs []error
	clean := func(root *os.Root, remove func(name string) bool) {
		entries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			errs = append(errs, err)
		}
		for _, e := range entries {
			if remove(e.Name()) {
				errs = append(errs, root.RemoveAll(e.Name()))
			}
		}
	}
	cleanDir := func(dir string, remove func(*os.Root, string) bool) {
		root, err := os.OpenRoot(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return
		} else if err != nil {
			errs = append(errs, err)
			return
		}
		defer func() { _ = root.Close() }()
		clean(root, func(name string) bool { return remove(root, name) })
	}
	for _, dir := range shared {
		cleanDir(dir, func(root *os.Root, name string) bool { return owner(root, name) == uid })
	}
	current, err := TopOf(execute, keep)
	if err != nil {
		return err
	}
	cleanDir(execute, func(_ *os.Root, name string) bool { return strings.HasPrefix(name, "dir_") && name != current })

	mine, _ := filepath.Glob(filepath.Join(userDirs, "*", "*"))
	for _, dir := range mine {
		root, err := os.OpenRoot(dir)
		if err != nil {
			continue
		}
		if owner(root, ".") == uid {
			for _, name := range []string{"0", "C", "T", "X"} {
				info, err := root.Lstat(name)
				if err != nil {
					continue
				}
				if !info.IsDir() { // the account put something else in its place
					errs = append(errs, root.Remove(name))
					continue
				}
				sub, err := root.OpenRoot(name)
				if err != nil {
					errs = append(errs, err)
					continue
				}
				clean(sub, func(name string) bool { return owner(sub, name) == uid })
				_ = sub.Close()
			}
		}
		_ = root.Close()
	}
	return errors.Join(errs...)
}

// TopOf returns the name of the directory directly below execute that holds dir.
func TopOf(execute, dir string) (string, error) {
	rel, err := filepath.Rel(execute, dir)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return "", fmt.Errorf("%q is not below %s", dir, execute)
	}
	top, _, _ := strings.Cut(rel, "/")
	return top, nil
}

// Segments picks from what ipcs prints the options with which ipcrm removes
// the shared memory, semaphores and queues of an account. The sandbox lets a
// job make them, though not use them, and the machine has room for only a few.
func Segments(ipcs, account string) []string {
	var out []string
	for line := range strings.Lines(ipcs) {
		f := strings.Fields(line)
		if len(f) >= 6 && (f[0] == "m" || f[0] == "s" || f[0] == "q") && f[4] == account {
			out = append(out, "-"+f[0], f[1])
		}
	}
	return out
}

func owner(root *os.Root, name string) int {
	info, err := root.Lstat(name)
	if err != nil {
		return -1
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return -1
	}
	return int(st.Uid)
}
