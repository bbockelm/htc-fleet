package pkgrepo

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
)

// ar makes an ar archive of names and contents.
func ar(members ...string) []byte {
	out := []byte("!<arch>\n")
	for len(members) >= 2 {
		name, data := members[0], members[1]
		members = members[2:]
		out = fmt.Appendf(out, "%-16s%-12d%-6d%-6d%-8s%-10d`\n%s", name, 0, 0, 0, "100644", len(data), data)
		if len(data)%2 == 1 {
			out = append(out, '\n')
		}
	}
	return out
}

func TestCheckPackage(t *testing.T) {
	deb, rpm := testdata(t, "test.deb"), testdata(t, "unsigned.rpm")
	for name, c := range map[string]struct {
		data   []byte
		format string
		ok     bool
	}{
		"a deb":                  {deb, builds.Deb, true},
		"an RPM":                 {rpm, builds.RPM, true},
		"a signed RPM":           {testdata(t, "signed.rpm"), builds.RPM, true},
		"a deb cut short":        {deb[:len(deb)-100], builds.Deb, false},
		"a deb without data":     {deb[:len(deb)/4], builds.Deb, false},
		"an RPM cut short":       {rpm[:rpmLeadSize+100], builds.RPM, false},
		"an RPM as a deb":        {rpm, builds.Deb, false},
		"a deb as an RPM":        {deb, builds.RPM, false},
		"an ar of something":     {[]byte("!<arch>\nfoo/            0           0     0     644     0         `\n"), builds.Deb, false},
		"nothing":                {nil, builds.Deb, false},
		"a deb without data.tar": {ar("debian-binary", "2.0\n", "control.tar.gz", "c"), builds.Deb, false},
		"a deb of three members": {ar("debian-binary", "2.0\n", "control.tar.gz", "c", "data.tar.xz", "data"), builds.Deb, true},
		"a deb of version 3":     {append(append([]byte{}, deb[:68]...), append([]byte("3.0\n"), deb[72:]...)...), builds.Deb, false},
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
