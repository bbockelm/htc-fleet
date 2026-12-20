package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// installed is what install keeps. Fields are only ever added, since an older
// version may read it after an update was taken back.
type installed struct {
	Service     string   `json:"service,omitempty"`
	ReleaseKeys []string `json:"release_keys,omitempty"`
}

// withRemoved is the file with the settings that are no longer read.
type withRemoved struct {
	Config
	DockerSocket    json.RawMessage `json:"docker_socket_path"`
	StateDir        json.RawMessage `json:"state_dir"`
	RunDir          json.RawMessage `json:"run_dir"`
	ContainerPrefix json.RawMessage `json:"container_prefix"`
}

// removedSettings are no longer read. A file may still have them with the
// value that is now fixed.
var removedSettings = []string{"docker_socket_path", "state_dir", "run_dir", "container_prefix"}

// MovedError is a settings file that puts the agent's directories, Docker's
// socket or its containers' names somewhere else than where they now always
// are. Nothing on the machine is touched until the file is fixed: under the
// fixed values the agent would not find its key, its state or its containers.
type MovedError struct {
	File, Name, Value, Fixed string
}

func (e *MovedError) Error() string {
	return fmt.Sprintf("refusing the settings in %s: %s is %s, but it is no longer a setting and is always %q. "+
		"Nothing on this machine was touched. Remove htc-zygote and install it again, or move what %s names to %q; "+
		"then remove %s from the file",
		e.File, e.Name, e.Value, e.Fixed, e.Name, e.Fixed, e.Name)
}

// places are where the settings are. Tests have their own.
type places struct {
	conf      string // ConfigFile
	dir       string // ConfigDir
	keys      string // KeysDir
	json      string // DefaultConfigPath
	installed string // settings.json in the state directory
}

func defaultPlaces(conf string) places {
	return places{conf: conf, dir: ConfigDir, keys: KeysDir, json: DefaultConfigPath, installed: filepath.Join(stateDir, installedFile)}
}

// LoadConfig reads the settings: the configuration in HTCondor's language
// that starts at path, or what install kept if there is no file at path, and
// on top the JSON settings file of earlier releases if an administrator wrote
// one. A path that ends in .json names that JSON file instead, with the
// configuration at ConfigFile. It refuses a file that anyone but root could
// have written.
func LoadConfig(path string) (*Config, error) {
	if strings.HasSuffix(path, ".json") {
		p := defaultPlaces(ConfigFile)
		p.json = path
		return loadConfig(p)
	}
	return loadConfig(defaultPlaces(path))
}

func loadConfig(p places) (*Config, error) {
	jc, given, data, err := readSettingsFile(p.json)
	if err != nil {
		return nil, err
	}
	var inst installed
	kept, err := readInstalled(p.installed, &inst)
	if err != nil {
		return nil, err
	}
	if data != nil && kept != nil && bytes.Equal(data, kept) {
		// The copy that install writes for older versions says only what
		// install kept.
		given = nil
	}
	c := &Config{}
	switch _, err := os.Lstat(p.conf); {
	case err == nil:
		cc, files, err := readChain(p.conf)
		if err != nil {
			return nil, err
		}
		if err := c.fromConf(cc); err != nil {
			return nil, fmt.Errorf("%s: %w", p.conf, err)
		}
		c.file, c.files = p.conf, files
		var unknown []string
		for _, name := range unknownKnobs(cc) {
			bare := strings.ToUpper(name)
			if _, rest, ok := strings.Cut(bare, "."); ok {
				bare = rest
			}
			if strings.HasPrefix(bare, "ZYGOTE_") {
				o, _ := cc.Origin(name)
				unknown = append(unknown, location(o)+": "+name)
				continue
			}
			c.warnings = append(c.warnings, fmt.Sprintf("%s is not a setting of htc-zygote, and is ignored", name))
		}
		if len(unknown) > 0 {
			return nil, fmt.Errorf("not settings of htc-zygote: %s", strings.Join(unknown, ", "))
		}
	case errors.Is(err, fs.ErrNotExist):
		cc := newConf()
		if err := cc.ReadSource(defaultsName, strings.NewReader(defaultsConf)); err != nil {
			return nil, err
		}
		if err := c.fromConf(cc); err != nil {
			return nil, err
		}
		if inst.Service != "" {
			c.Service, c.origins[knobURL] = inst.Service, FromState
		}
		if len(inst.ReleaseKeys) > 0 {
			c.ReleaseKeys, c.origins[knobReleaseKeys] = slices.Clone(inst.ReleaseKeys), FromState
		}
	default:
		return nil, err
	}
	if len(given) > 0 {
		c.jsonFile = p.json
		c.warnings = append(c.warnings, jc.warnings...)
		c.applyJSON(jc, given)
		over := ""
		if c.file != "" {
			over = fmt.Sprintf(", and its settings win over those of %s", c.file)
		}
		c.warnings = append(c.warnings, fmt.Sprintf("%s is read in this release only%s; "+
			"\"sudo htc-zygote status\" shows its settings in HTCondor's configuration. Put them in a file in %s and remove it",
			p.json, over, p.dir))
	}
	if c.Service == "" && len(c.ReleaseKeys) == 0 {
		return nil, fmt.Errorf("this machine is not set up: nothing names a service. " +
			"Run: htc-zygote install -service URL -release-keys FILE")
	}
	if err := c.complete(); err != nil {
		if f := c.File(); f != "" {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		return nil, err
	}
	c.wslDir = findWSL()
	return c, nil
}

// applyJSON puts the settings that the JSON file gives over c's.
func (c *Config) applyJSON(jc *Config, given map[string]bool) {
	for _, name := range jsonSettings {
		if !given[name] {
			continue
		}
		switch name {
		case "service":
			c.Service = jc.Service
		case "release_keys":
			c.ReleaseKeys = jc.ReleaseKeys
		case "allow":
			c.Allow = jc.Allow
		case "self_update":
			c.SelfUpdate = jc.SelfUpdate
		case "send_logs":
			c.SendLogs = jc.SendLogs
		case "log_buffer_mb":
			c.LogBufferMB = jc.LogBufferMB
		}
		for _, k := range jsonKnobs[name] {
			c.origins[k] = c.jsonFile
		}
	}
}

// readInstalled reads what install kept into v, and returns the file's
// content. It is nil if there is no such file.
func readInstalled(path string, v *installed) ([]byte, error) {
	switch err := checkRootFile(path); {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("refusing the settings in %s: %w", path, err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // checked above
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return data, nil
}

// CheckFile checks the JSON settings file, if there is one, on its own.
func CheckFile(path string) error {
	_, _, _, err := readSettingsFile(path)
	return err
}

// readSettingsFile reads the settings file, says which settings it has, and
// returns its content. A file that is not there has none.
func readSettingsFile(path string) (*Config, map[string]bool, []byte, error) {
	if err := checkRootFile(path); errors.Is(err, fs.ErrNotExist) {
		return &Config{}, nil, nil, nil
	} else if err != nil {
		return nil, nil, nil, fmt.Errorf("refusing the settings in %s: %w", path, err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // checked above
	if err != nil {
		return nil, nil, nil, err
	}
	members, err := settingsMembers(data)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var file withRemoved
	if err := dec.Decode(&file); err != nil {
		return nil, nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, nil, fmt.Errorf("%s: something follows the settings", path)
	}
	given := map[string]bool{}
	for name, v := range members {
		given[name] = string(v) != "null"
	}
	c := file.Config
	c.file = path
	fixed := map[string]string{"docker_socket_path": DockerSocket, "state_dir": stateDir, "run_dir": runDir, "container_prefix": containerPrefix}
	for _, name := range removedSettings {
		if !given[name] {
			continue
		}
		if err := checkRemoved(path, name, members[name], fixed[name]); err != nil {
			return nil, nil, nil, err
		}
		c.warnings = append(c.warnings, fmt.Sprintf("%s in %s is no longer a setting; it is %q, as the file says. Remove it",
			name, path, fixed[name]))
	}
	return &c, given, data, nil
}

// checkRemoved accepts a removed setting only with the value that is now
// fixed.
func checkRemoved(file, name string, raw json.RawMessage, fixed string) error {
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return &MovedError{File: file, Name: name, Value: string(raw), Fixed: fixed}
	}
	if name == "container_prefix" && v == fixed {
		return nil
	}
	if name != "container_prefix" && filepath.IsAbs(v) {
		if filepath.Clean(v) == fixed {
			return nil
		}
		// Such as /var/run/docker.sock, where /var/run leads to /run.
		a, aerr := os.Stat(v)
		b, berr := os.Stat(fixed)
		if aerr == nil && berr == nil && os.SameFile(a, b) {
			return nil
		}
	}
	return &MovedError{File: file, Name: name, Value: fmt.Sprintf("%q", v), Fixed: fixed}
}

// settingsMembers returns the members of the settings file. Each must be
// named exactly as a setting is, and be there once: the decoder would take
// another spelling, or the last of two, without a word.
func settingsMembers(data []byte) (map[string]json.RawMessage, error) {
	known := map[string]bool{}
	for _, name := range append(slices.Clone(jsonSettings), removedSettings...) {
		known[name] = true
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("the settings must be a JSON object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, _ := t.(string)
		if !known[name] {
			for k := range known {
				if strings.EqualFold(k, name) {
					return nil, fmt.Errorf("unknown setting %q; it is written %q", name, k)
				}
			}
			return nil, fmt.Errorf("unknown setting %q", name)
		}
		if _, twice := out[name]; twice {
			return nil, fmt.Errorf("%s is given twice", name)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out[name] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("something follows the settings")
	}
	return out, nil
}

// SaveInstalled keeps the service and release keys that install was given. A
// settings file that names them wins over these.
//
// For this release and the next it also writes the same to configPath if
// there is no file there, or if the file there is one that it wrote: a
// version from before settings.json, if an update is taken back, reads only
// that file. A file that anybody else wrote is never changed.
func SaveInstalled(configPath, service string, keys []string) error {
	return saveInstalled(configPath, filepath.Join(stateDir, installedFile), service, keys)
}

func saveInstalled(configPath, installedPath, service string, keys []string) error {
	c := Config{Service: service, ReleaseKeys: keys, stateDir: stateDir, runDir: runDir}
	if err := c.complete(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(&installed{Service: c.Service, ReleaseKeys: keys}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	old, err := os.ReadFile(installedPath) //nolint:gosec // our own file
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	ours, err := installersCopy(configPath, old, data)
	if err != nil {
		return err
	}
	// The copy first: if this stops in between, the next install with the
	// same values still knows the copy as its own.
	if ours {
		if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil { //nolint:gosec // a system directory
			return err
		}
		if err := writeFile(filepath.Dir(configPath), configPath, data, 0o644); err != nil {
			return err
		}
	}
	if err := makeDir(filepath.Dir(installedPath), 0o700); err != nil {
		return err
	}
	return writeFile(filepath.Dir(installedPath), installedPath, data, 0o600)
}

// installersCopy reports whether install may write the settings file: there
// is none, or it is the copy of what install kept before (old) or keeps now
// (data).
func installersCopy(path string, old, data []byte) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return false, err
	}
	now, err := os.ReadFile(path) //nolint:gosec // the administrator's file, only read
	if err != nil {
		return false, err
	}
	return len(old) > 0 && bytes.Equal(now, old) || bytes.Equal(now, data), nil
}
