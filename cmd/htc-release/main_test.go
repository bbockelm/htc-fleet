package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/release"
)

// do runs htc-release and returns what it printed.
func do(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	stdout = &out
	t.Cleanup(func() { stdout = os.Stdout })
	err := run(args)
	return out.String(), err
}

func must(t *testing.T, args ...string) string {
	t.Helper()
	out, err := do(t, args...)
	if err != nil {
		t.Fatalf("%s: %v", strings.Join(args, " "), err)
	}
	return out
}

func write(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// releaseDir writes a release of the name.
func releaseDir(t *testing.T, dir, name string) string {
	t.Helper()
	r := release.Release{Format: release.Format, Name: name, Version: "1", Components: []release.Component{{
		Name: "app", Image: "example.org/app@sha256:" + strings.Repeat("a", 64), Network: "none"}}}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	d := filepath.Join(dir, name)
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(d, "release.json"), string(data))
	return d
}

func TestEndorseAndSign(t *testing.T) {
	dir := t.TempDir()
	root, fleet := filepath.Join(dir, "root"), filepath.Join(dir, "fleet")
	must(t, "keygen", root)
	must(t, "keygen", fleet)

	endorsement := write(t, filepath.Join(dir, "endorsement.json"),
		must(t, "endorse", "-key", root, "-names", "example-*, other", "-fleets", "https://fleet.example.org", "-days", "30", "-note", "Example", fleet+".pub"))
	shown := must(t, "verify-endorsement", "-pub", root+".pub", endorsement)
	for _, want := range []string{`"example-*"`, `"other"`, `"https://fleet.example.org"`, `"Example"`, `"key_id"`} {
		if !strings.Contains(shown, want) {
			t.Errorf("the endorsement lacks %s:\n%s", want, shown)
		}
	}
	if _, err := do(t, "verify-endorsement", "-pub", fleet+".pub", endorsement); err == nil {
		t.Error("an endorsement verified with the key it endorses")
	}

	signed := write(t, filepath.Join(dir, "signed.json"), must(t, "sign", "-key", fleet, releaseDir(t, dir, "example-spark")))
	if _, err := do(t, "verify", "-pub", root+".pub", signed); err == nil {
		t.Error("verified without the endorsement")
	}
	must(t, "verify", "-pub", root+".pub", "-endorsement", endorsement, "-fleet", "https://fleet.example.org/", signed)
	if _, err := do(t, "verify", "-pub", root+".pub", "-endorsement", endorsement, "-fleet", "https://another.example.org", signed); err == nil ||
		!strings.Contains(err.Error(), "other fleets") {
		t.Errorf("another fleet: %v", err)
	}
	outside := write(t, filepath.Join(dir, "outside.json"), must(t, "sign", "-key", fleet, releaseDir(t, dir, "upstream")))
	if _, err := do(t, "verify", "-pub", root+".pub", "-endorsement", endorsement, outside); err == nil ||
		!strings.Contains(err.Error(), "may sign only releases named example-*, other") {
		t.Errorf("a name outside the endorsement: %v", err)
	}

	revocation := write(t, filepath.Join(dir, "revocation.json"), must(t, "revoke", "-key", root, fleet+".pub"))
	if _, err := do(t, "verify", "-pub", root+".pub", "-endorsement", endorsement, "-endorsement", revocation, signed); err == nil ||
		!strings.Contains(err.Error(), "withdrawn") {
		t.Errorf("revoked: %v", err)
	}

	for name, args := range map[string][]string{
		"no names":       {"endorse", "-key", root, "-all-fleets", fleet + ".pub"},
		"every name":     {"endorse", "-key", root, "-names", "*", "-all-fleets", fleet + ".pub"},
		"too long":       {"endorse", "-key", root, "-names", "a", "-days", "2000", "-all-fleets", fleet + ".pub"},
		"revoke a name":  {"revoke", "-key", root, "-names", "a", fleet + ".pub"},
		"revoke fleets":  {"revoke", "-key", root, "-all-fleets", fleet + ".pub"},
		"not a key file": {"endorse", "-key", root, "-names", "a", "-all-fleets", endorsement},
		"no fleets":      {"endorse", "-key", root, "-names", "a", fleet + ".pub"},
		"both":           {"endorse", "-key", root, "-names", "a", "-fleets", "https://fleet.example.org", "-all-fleets", fleet + ".pub"},
	} {
		if _, err := do(t, args...); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// For every service, if that is what is asked.
	all := write(t, filepath.Join(dir, "all.json"), must(t, "endorse", "-key", root, "-names", "example-*", "-all-fleets", fleet+".pub"))
	must(t, "verify", "-pub", root+".pub", "-endorsement", all, "-fleet", "https://another.example.org", signed)
}

// The Mac package of the version is listed beside the Linux packages; others
// are left out.
func TestPackageSums(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"htc-zygote_1.2.3-1_amd64.deb", "htc-zygote-1.2.3-1.x86_64.rpm", "htc-mac-v1.2.3.pkg",
		"htc-mac-v1.2.2.pkg", "htc-mac-v1.2.3-arm64-unsigned.pkg", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sums, err := packageSums(dir, "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 3 || sums["htc-mac-v1.2.3.pkg"] == "" {
		t.Errorf("got %v", sums)
	}

	// The Mac package alone is not enough.
	mac := t.TempDir()
	if err := os.WriteFile(filepath.Join(mac, "htc-mac-v1.2.3.pkg"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := packageSums(mac, "v1.2.3"); err == nil || !strings.Contains(err.Error(), "no package of htc-zygote") {
		t.Errorf("got %v", err)
	}
}
