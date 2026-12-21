package wsl

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testCA is a certificate authority in PEM.
func testCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsCA(t *testing.T) {
	w := newConfWorld(t)
	ca := testCA(t)
	dir := filepath.Dir(w.p.Conf)
	file := filepath.Join(dir, "ca.pem")
	w.write("", "")
	writeFile(t, file, string(ca))
	w.write("50-site.conf", KnobCAFile+" = "+file+"\n")
	var checked []string
	w.p.Check = func(path string, _ bool) error {
		checked = append(checked, filepath.Base(path))
		return nil
	}
	s, err := Load(w.p)
	if err != nil {
		t.Fatal(err)
	}
	if s.CAFile != file || string(s.CA) != string(ca) || !strings.Contains(s.Text(), KnobCAFile+" = "+file+"\n") {
		t.Errorf("%+v\n%s", s, s.Text())
	}
	if strings.Join(checked, " ") != "config.d htc-fleet.conf 50-site.conf ca.pem" {
		t.Error(checked)
	}
	roots, err := s.Roots()
	if err != nil || roots == nil {
		t.Errorf("roots: %v", err)
	}

	// A later file takes it away again.
	w.write("60-site.conf", KnobCAFile+" =\n")
	if s, err := Load(w.p); err != nil || s.CAFile != "" || s.CA != nil {
		t.Errorf("%v %+v", err, s)
	}
	if roots, err := (&Settings{}).Roots(); roots != nil || err != nil {
		t.Errorf("roots without a file: %v %v", roots, err)
	}
}

func TestSettingsCARefusals(t *testing.T) {
	ca := testCA(t)
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("x")}))
	for name, c := range map[string]struct {
		text    string // of the file; none for no file
		path    string // the setting, if not the file
		checked error
		want    string
	}{
		"relative":    {text: string(ca), path: "ca.pem", want: "not the absolute path"},
		"missing":     {want: "ca.pem"},
		"not PEM":     {text: "hello\n", want: "no certificate"},
		"private key": {text: string(ca) + key, want: "only certificates"},
		"refused":     {text: string(ca), checked: errors.New("BUILTIN\\Users may change it"), want: "refusing the certificates in"},
	} {
		w := newConfWorld(t)
		file := filepath.Join(filepath.Dir(w.p.Conf), "ca.pem")
		if c.text != "" {
			writeFile(t, file, c.text)
		}
		path := c.path
		if path == "" {
			path = file
		}
		w.write("50-site.conf", KnobCAFile+" = "+path+"\n")
		w.p.Check = func(p string, _ bool) error {
			if p == file {
				return c.checked
			}
			return nil
		}
		_, err := Load(w.p)
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), KnobCAFile) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFilesReportCA(t *testing.T) {
	ca := testCA(t)
	files := [][2]string{{"20-windows-00-htc-fleet.conf", "FLEETD_URL = https://fleet.example.org\n"}}
	var b strings.Builder
	if err := FilesReport(DistroConf(), files, ca).Encode(&b); err != nil {
		t.Fatal(err)
	}
	r, err := NewDecoder(strings.NewReader(b.String())).Decode()
	if err != nil {
		t.Fatal(err)
	}
	_, zygote, got, err := ParseFiles(r)
	if err != nil || string(got) != string(ca) || len(zygote) != 2 || zygote[0] != files[0] {
		t.Fatalf("%v %q", err, zygote)
	}
	if zygote[1][0] != "20-windows-90-ca.conf" || !strings.HasSuffix(zygote[1][1], "\nAUTH_SSL_CLIENT_CAFILE = /etc/htc-zygote/windows-ca.pem\n") {
		t.Errorf("%q", zygote[1])
	}
	if len(files) != 1 {
		t.Error("FilesReport changed its argument")
	}
	bad := FilesReport(DistroConf(), files, nil).Set("CA", "bm90IFBFTQ==")
	if _, _, _, err := ParseFiles(bad); err == nil {
		t.Error("took certificates that are not")
	}
}

// The decision of CheckAdminOnly in windows/winsvc, from what Windows says
// of a file.
func TestAdminOnly(t *testing.T) {
	const (
		system = "S-1-5-18"
		admins = "S-1-5-32-544"
		users  = "S-1-5-32-545"
		admin  = "S-1-5-21-1-2-3-500" // an administrator's own account
		read   = 0x120089             // FILE_GENERIC_READ
		full   = 0x1f01ff             // FILE_ALL_ACCESS
	)
	trusted := func(sid string) bool { return sid == system || sid == admins || sid == admin }
	name := func(sid string) string { return map[string]string{users: `BUILTIN\Users`}[sid] + "(" + sid + ")" }
	base := func() FileSecurity {
		return FileSecurity{Owner: admins, HasDACL: true, Entries: []AccessEntry{
			{Allow: true, Mask: full, SID: system}, {Allow: true, Mask: full, SID: admins}, {Allow: true, Mask: read, SID: users}}}
	}
	for what, c := range map[string]struct {
		change func(*FileSecurity)
		want   string // empty: accepted
	}{
		"as setup makes it":           {func(*FileSecurity) {}, ""},
		"owned by an administrator":   {func(f *FileSecurity) { f.Owner = admin }, ""},
		"a link":                      {func(f *FileSecurity) { f.Link = true }, "is a link"},
		"owned by Users":              {func(f *FileSecurity) { f.Owner = users }, `belongs to BUILTIN\Users`},
		"no access control list":      {func(f *FileSecurity) { f.HasDACL, f.Entries = false, nil }, "anybody may change it"},
		"Users may write":             {func(f *FileSecurity) { f.Entries[2].Mask |= 0x2 }, `BUILTIN\Users(` + users + `) may change`},
		"Users may append":            {func(f *FileSecurity) { f.Entries[2].Mask |= 0x4 }, "may change"},
		"Users may change the list":   {func(f *FileSecurity) { f.Entries[2].Mask = 0x40000 }, "may change"},
		"Users may take it":           {func(f *FileSecurity) { f.Entries[2].Mask = 0x80000 }, "may change"},
		"Users may delete it":         {func(f *FileSecurity) { f.Entries[2].Mask = 0x10000 }, "may change"},
		"Users may delete in it":      {func(f *FileSecurity) { f.Entries[2].Mask = 0x40 }, "may change"},
		"GENERIC_WRITE for Users":     {func(f *FileSecurity) { f.Entries[2].Mask = 0x40000000 }, "may change"},
		"GENERIC_ALL for Users":       {func(f *FileSecurity) { f.Entries[2].Mask = 0x10000000 }, "may change"},
		"write for what is made in":   {func(f *FileSecurity) { f.Entries[2].Mask, f.Entries[2].InheritOnly = full, true }, ""},
		"write denied to Users":       {func(f *FileSecurity) { f.Entries[2].Mask, f.Entries[2].Allow = full, false }, ""},
		"read and execute for Users":  {func(f *FileSecurity) { f.Entries[2].Mask = read | 0x20 }, ""},
		"an empty list lets none in":  {func(f *FileSecurity) { f.Entries = nil }, ""},
		"an unknown account may read": {func(f *FileSecurity) { f.Entries[2].SID = "S-1-5-21-9-9-9-1001" }, ""},
	} {
		f := base()
		c.change(&f)
		err := f.AdminOnly(`C:\ProgramData\htc-fleet\ca.pem`, trusted, name)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", what, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want %q", what, err, c.want)
		}
	}
}
