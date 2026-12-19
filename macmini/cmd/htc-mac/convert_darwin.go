package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
)

// oldSettings is the settings file of earlier releases, in etc.
const oldSettings = "htc-mac.json"

// ignoredSettings is a warning if an old settings file is there and not read.
func ignoredSettings(etc string) string {
	old, site := filepath.Join(etc, oldSettings), filepath.Join(etc, siteDir, siteConf)
	if !exists(old) || !exists(site) {
		return ""
	}
	return fmt.Sprintf("warning: %s is not read, because %s exists; remove it", old, site)
}

// convert writes the settings of an earlier release to siteConf and gives the
// old file another name. It returns what to log, which is empty if there was
// nothing to do. After an error the old file is still there, and loadConfig
// refuses to go on without it.
func convert(program, etc string) (string, error) {
	old := filepath.Join(etc, oldSettings)
	if !exists(old) {
		return "", nil
	}
	if why := ignoredSettings(etc); why != "" {
		return why, nil
	}
	var us syscall.Stat_t
	if err := syscall.Stat(program, &us); err != nil {
		return "", err
	}
	if err := trusted(old, us.Uid, 0); err != nil {
		return "", err
	}
	data, err := os.ReadFile(old) //nolint:gosec // checked above
	if err != nil {
		return "", err
	}
	sources, err := readSources(program, etc)
	if err != nil {
		return "", err
	}
	text, err := asConf(data, sources[0])
	if err != nil {
		return "", fmt.Errorf("%s: %w", old, err)
	}
	site := filepath.Join(etc, siteDir, siteConf)
	if err := create(site, text); err != nil {
		return "", err
	}
	kept := old + ".old"
	if err := os.Link(old, kept); err != nil {
		return "", fmt.Errorf("wrote %s, but %s keeps its name: %w", site, old, err)
	}
	if err := os.Remove(old); err != nil {
		return "", err
	}
	return fmt.Sprintf("warning: the settings in %s are now in %s; the old file is %s", old, site, kept), nil
}

// asConf is the settings of an earlier release in HTCondor's configuration.
// It has what a lab decides, and what is not as in the package's file.
func asConf(data []byte, ours source) ([]byte, error) {
	was := &config{IdleSeconds: 900, LeaveSeconds: 10}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(was); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("something follows the settings")
	}
	if len(was.AllowedUsers) == 0 {
		was.AllowedUsers = nil
	}
	base, err := parse([]source{ours})
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "# This Mac's settings, converted from %s. An upgrade does not change this file.\n"+
		"# ../%s describes every setting.\n", oldSettings, packageConf)
	same := base.conf()
	for i, kv := range was.conf() {
		if i < decided || kv != same[i] {
			b.WriteString(strings.TrimSpace(kv[0]+" = "+kv[1]) + "\n")
		}
	}
	is, err := parse([]source{ours, {"(converted)", b.Bytes()}})
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(is, was) {
		return nil, errors.New("a value cannot be written as HTCondor configuration")
	}
	return b.Bytes(), nil
}

// create writes a file that must not exist, in one step.
func create(name string, text []byte) error {
	f, err := os.CreateTemp(filepath.Dir(name), ".new-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(text)
	if err := errors.Join(err, f.Chmod(0o644), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), name)
}
