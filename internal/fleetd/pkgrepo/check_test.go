package pkgrepo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
)

func TestCheckPackage(t *testing.T) {
	deb, rpm := testdata(t, "test.deb"), testdata(t, "unsigned.rpm")
	for name, c := range map[string]struct {
		data   []byte
		format string
		ok     bool
	}{
		"a deb":              {deb, builds.Deb, true},
		"an RPM":             {rpm, builds.RPM, true},
		"a signed RPM":       {testdata(t, "signed.rpm"), builds.RPM, true},
		"a deb cut short":    {deb[:len(deb)-100], builds.Deb, false},
		"a deb without data": {deb[:len(deb)/4], builds.Deb, false},
		"an RPM cut short":   {rpm[:rpmLeadSize+100], builds.RPM, false},
		"an RPM as a deb":    {rpm, builds.Deb, false},
		"a deb as an RPM":    {deb, builds.RPM, false},
		"an ar of something": {[]byte("!<arch>\nfoo/            0           0     0     644     0         `\n"), builds.Deb, false},
		"nothing":            {nil, builds.Deb, false},
		"a deb of version 3": {append(append([]byte{}, deb[:68]...), append([]byte("3.0\n"), deb[72:]...)...), builds.Deb, false},
	} {
		path := filepath.Join(t.TempDir(), "p")
		if err := os.WriteFile(path, c.data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := checkPackage(path, c.format); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}
