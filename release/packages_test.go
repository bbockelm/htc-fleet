package release

import (
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func packageSums() map[string]string {
	return map[string]string{
		"htc-zygote_1.2.0-1_amd64.deb":   strings.Repeat("c", 64),
		"htc-zygote-1.2.0-1.x86_64.rpm":  strings.Repeat("d", 64),
		"htc-zygote-1.2.0-1.aarch64.rpm": strings.Repeat("e", 64),
	}
}

func TestPackageListSignatures(t *testing.T) {
	pub, key := newKey(t)
	other, otherKey := newKey(t)
	f, err := SignUpdateFile(update(), packageSums(), key)
	if err != nil {
		t.Fatal(err)
	}
	l, err := OpenPackages(f, []*mldsa.PublicKey{other, pub})
	if err != nil || l.Packages["htc-zygote-1.2.0-1.x86_64.rpm"] != strings.Repeat("d", 64) || len(l.Packages) != 3 {
		t.Fatalf("got %+v, %v", l, err)
	}
	if _, err := OpenPackages(f, []*mldsa.PublicKey{other}); !errors.Is(err, ErrUntrusted) {
		t.Errorf("other key: %v", err)
	}
	// The update itself is what it was: hosts read it as before.
	if u, err := OpenUpdate(&f.Envelope, []*mldsa.PublicKey{pub}); err != nil || u.Version != "v1.2.0" {
		t.Errorf("the update: %+v, %v", u, err)
	}
	// A list never opens as an update, nor an update as a list.
	if _, err := OpenUpdate(f.Packages, []*mldsa.PublicKey{pub}); !errors.Is(err, ErrUntrusted) {
		t.Errorf("list opened as an update: %v", err)
	}
	swapped := &UpdateFile{Envelope: f.Envelope, Packages: &f.Envelope}
	if _, err := OpenPackages(swapped, []*mldsa.PublicKey{pub}); !errors.Is(err, ErrUntrusted) {
		t.Errorf("update opened as a list: %v", err)
	}
	// A list beside another update of the same key is refused.
	u2 := update()
	u2.Epoch = 4
	f2, err := SignUpdateFile(u2, packageSums(), key)
	if err != nil {
		t.Fatal(err)
	}
	mixed := &UpdateFile{Envelope: f2.Envelope, Packages: f.Packages}
	if _, err := OpenPackages(mixed, []*mldsa.PublicKey{pub}); err == nil || !strings.Contains(err.Error(), "another update") {
		t.Errorf("mixed: %v", err)
	}
	// Signed by another trusted key, the list still has to name this update.
	l2 := &PackageList{Format: Format, Update: f.Digest(), Packages: packageSums()}
	byOther, err := sign(packagesContext, l2, otherKey)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OpenPackages(&UpdateFile{Envelope: f.Envelope, Packages: byOther}, []*mldsa.PublicKey{pub, other}); err != nil || got == nil {
		t.Errorf("list by another trusted key: %v", err)
	}
}

func TestUpdateFileWithoutPackages(t *testing.T) {
	pub, key := newKey(t)
	f, err := SignUpdateFile(update(), nil, key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "packages") {
		t.Errorf("an update without packages has a list: %s", data)
	}
	if l, err := OpenPackages(f, []*mldsa.PublicKey{pub}); l != nil || err != nil {
		t.Errorf("got %+v, %v", l, err)
	}
}

// update.json with a list is still an Envelope to a reader that knows no
// list, as earlier versions of htc-fleetd are.
func TestUpdateFileReadsAsEnvelope(t *testing.T) {
	pub, key := newKey(t)
	f, err := SignUpdateFile(update(), packageSums(), key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	var e Envelope
	if err := json.Unmarshal(data, &e); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenUpdate(&e, []*mldsa.PublicKey{pub}); err != nil {
		t.Fatal(err)
	}
	var back UpdateFile
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPackages(&back, []*mldsa.PublicKey{pub}); err != nil {
		t.Fatal(err)
	}
}

func TestPackageListValidate(t *testing.T) {
	ok := func() *PackageList {
		return &PackageList{Format: Format, Update: "sha256:" + strings.Repeat("0", 64), Packages: packageSums()}
	}
	if err := ok().Validate(); err != nil {
		t.Fatal(err)
	}
	mac := ok()
	mac.Packages[MacPackage("v1.2.0")] = strings.Repeat("f", 64)
	if err := mac.Validate(); err != nil || MacPackage("v1.2.0") != "htc-mac-v1.2.0.pkg" {
		t.Errorf("the Mac package: %v", err)
	}
	for name, change := range map[string]func(*PackageList){
		"format":      func(l *PackageList) { l.Format = 2 },
		"update":      func(l *PackageList) { l.Update = "sha256:abc" },
		"empty":       func(l *PackageList) { l.Packages = nil },
		"name":        func(l *PackageList) { l.Packages["../x.rpm"] = strings.Repeat("a", 64) },
		"not a pkg":   func(l *PackageList) { l.Packages["htc-zygote.tar"] = strings.Repeat("a", 64) },
		"short sum":   func(l *PackageList) { l.Packages["htc-zygote_1.2.0-1_amd64.deb"] = "abc" },
		"capital sum": func(l *PackageList) { l.Packages["htc-zygote_1.2.0-1_amd64.deb"] = strings.Repeat("A", 64) },
	} {
		l := ok()
		change(l)
		if err := l.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPackageVersionForm(t *testing.T) {
	for _, v := range []string{"v1.2.3", "v1.2.3-rc1", "v0.1.0-rc.19", "v1.2.3-5-gabc1234-dirty", "abc1234"} {
		if err := CheckPackageVersion(PackageVersion(v)); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
	for _, v := range []string{"", "1.2.3", "-1.2.3-1", "1.2.3-1 x", "1.2.3-1;x", "1.2.3-1\n", "1:1.2.3-1", "1.2.3-1~rc1", "1.2.3-1+b1",
		"1.2.3-$(id)", "1.2.3-1*", "a.2.3-1", "1.2.3--1", "1.2.3-.1", "1.2.3.4.5-1", "1.2.3-" + strings.Repeat("1", 101), PackageVersion("v1.2.3+meta")} {
		if err := CheckPackageVersion(v); err == nil {
			t.Errorf("%q passes", v)
		}
	}
}

func TestLinuxPackage(t *testing.T) {
	for _, c := range []struct{ format, version, arch, want string }{
		{Deb, "v1.2.3", "amd64", "htc-zygote_1.2.3-1_amd64.deb"},
		{Deb, "v1.2.3-rc.1", "arm64", "htc-zygote_1.2.3-0.rc.1_arm64.deb"},
		{RPM, "v1.2.3", "amd64", "htc-zygote-1.2.3-1.x86_64.rpm"},
		{RPM, "v1.2.3", "arm64", "htc-zygote-1.2.3-1.aarch64.rpm"},
		{RPM, "v1.2.3", "riscv64", ""},
		{"pkg", "v1.2.3", "arm64", ""},
	} {
		if got := LinuxPackage(c.format, c.version, c.arch); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}
