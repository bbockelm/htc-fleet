package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Without -config, a JSON file of an earlier release is read while it is
// there, so that an upgrade keeps it, unless it is the sample that a package
// installed and nobody changed.
func TestLoadDefault(t *testing.T) {
	dir := t.TempDir()
	old, conf := filepath.Join(dir, "htc-fleetd.json"), filepath.Join(dir, "htc-fleetd.conf")
	if err := os.WriteFile(conf, []byte(minimal()+"FLEETD_LISTEN_ADDR = 127.0.0.1:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadDefault(old, conf)
	if err != nil || c.Listen != "127.0.0.1:1" || len(c.Warnings()) != 0 {
		t.Fatalf("without the JSON: %v %+v", err, c)
	}
	m := good()
	m["listen"] = "127.0.0.1:2"
	writeJSON(t, dir, m)
	if c, err = LoadDefault(old, conf); err != nil || c.Listen != "127.0.0.1:2" {
		t.Fatalf("with the JSON: %v %+v", err, c)
	}
	sample, err := os.ReadFile("../../../packaging/htc-fleetd.json")
	if err != nil {
		t.Fatal(err)
	}
	writeJSON(t, dir, sample)
	if c, err = LoadDefault(old, conf); err != nil || c.Listen != "127.0.0.1:1" || len(c.Warnings()) != 1 ||
		!strings.Contains(c.Warnings()[0], "is the sample that a package installed, unchanged") {
		t.Fatalf("with the sample: %v %+v", err, c)
	}
	// Changed at all, it is the configuration.
	keys, err := filepath.Abs("../../../keys")
	if err != nil {
		t.Fatal(err)
	}
	writeJSON(t, dir, bytes.ReplaceAll(sample, []byte("/usr/share/htc-fleet/keys"), []byte(keys)))
	c, err = LoadDefault(old, conf)
	if err != nil || c.PublicURL != "https://fleet.example.org" || len(c.Warnings()) == 0 ||
		!strings.HasPrefix(c.Warnings()[0], old+" is in the JSON form") {
		t.Errorf("with a changed sample: %v %+v", err, c)
	}
}
