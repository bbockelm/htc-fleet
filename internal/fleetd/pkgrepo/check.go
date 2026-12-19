package pkgrepo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
)

// checkPackage reads enough of the package at path, of a format (builds.RPM
// or builds.Deb), to tell that the tools that index it can: an RPM's lead and
// headers, and a deb's members.
func checkPackage(path, format string) error {
	f, err := os.Open(path) //nolint:gosec // in the repository
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if format == builds.RPM {
		_, err := CheckRPM(f, nil, time.Now())
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	return checkDeb(f, fi.Size())
}

// checkDeb reads the members of a deb, an ar archive: debian-binary, which
// says 2.0, then control.tar and data.tar, each whole.
func checkDeb(r io.ReaderAt, size int64) error {
	magic := make([]byte, 8)
	if _, err := r.ReadAt(magic, 0); err != nil || string(magic) != "!<arch>\n" {
		return errors.New("not a deb: no ar archive")
	}
	var names []string
	at := int64(8)
	for at < size {
		h := make([]byte, 60)
		if _, err := r.ReadAt(h, at); err != nil {
			return fmt.Errorf("the deb's member at %d: %w", at, err)
		}
		if string(h[58:60]) != "`\n" {
			return fmt.Errorf("the deb's member at %d is damaged", at)
		}
		n, err := strconv.ParseInt(strings.TrimSpace(string(h[48:58])), 10, 64)
		if err != nil || n < 0 || at+60+n > size {
			return fmt.Errorf("the deb's member at %d is cut short", at)
		}
		name := strings.TrimSuffix(strings.TrimSpace(string(h[:16])), "/")
		if len(names) == 0 {
			v := make([]byte, n)
			if _, err := r.ReadAt(v, at+60); err != nil || name != "debian-binary" || !bytes.HasPrefix(v, []byte("2.")) {
				return errors.New("not a deb: no debian-binary of version 2")
			}
		}
		names = append(names, name)
		at += 60 + n + n%2
	}
	var control, data bool
	for _, n := range names {
		control = control || strings.HasPrefix(n, "control.tar")
		data = data || strings.HasPrefix(n, "data.tar")
	}
	if !control || !data {
		return fmt.Errorf("the deb has no control.tar or no data.tar: %s", strings.Join(names, ", "))
	}
	return nil
}
