package fleetclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// Logins are a person's tokens, by service. Current is the service that was
// logged in to last.
type Logins struct {
	Current string            `json:"current"`
	Logins  map[string]*Login `json:"logins"`
}

// DefaultFile is where Logins are kept: htc-fleet/logins.json in the user's
// configuration directory.
func DefaultFile() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "htc-fleet", "logins.json"), nil
}

// Load reads the logins in a file. A file that is not there has none.
func Load(file string) (*Logins, error) {
	out := &Logins{Logins: map[string]*Login{}}
	f, err := os.Open(file) //nolint:gosec // the person's own file
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s holds access tokens and others may read it; remove it and log in again", file)
	}
	if err := json.NewDecoder(f).Decode(out); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if out.Logins == nil {
		out.Logins = map[string]*Login{}
	}
	return out, nil
}

// Save writes the logins to a file that only the user may read.
func (l *Logins) Save(file string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".logins-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	// CreateTemp makes it 0600.
	_, err = tmp.Write(append(data, '\n'))
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

// For returns the login for a service, or for the current one if service is
// empty.
func (l *Logins) For(service string) (*Login, error) {
	if service == "" {
		service = l.Current
	} else {
		var err error
		if service, err = Service(service); err != nil {
			return nil, err
		}
	}
	if service == "" {
		return nil, errors.New("not logged in; run: htc-fleetd login URL")
	}
	if in := l.Logins[service]; in != nil {
		return in, nil
	}
	return nil, fmt.Errorf("not logged in to %s; run: htc-fleetd login %s", service, service)
}
