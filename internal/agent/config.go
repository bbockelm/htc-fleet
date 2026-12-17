package agent

import (
	"bytes"
	"cmp"
	"crypto/mldsa"
	_ "embed" // for the default policy
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bbockelm/htc-fleet/release"
)

// DefaultConfigPath is where the administrator's settings are, if they have
// any. The file is optional, for configuration management: each setting that
// it has wins over what `htc-zygote install` kept.
const DefaultConfigPath = "/etc/htc-zygote/config.json"

// installedFile, in the state directory, holds what `htc-zygote install` was
// given. Only install writes it; the agent only reads it, so nothing that the
// service sends can change it.
const installedFile = "settings.json"

// DockerSocket is where Docker is reached.
const DockerSocket = "/run/docker.sock"

// Where the agent keeps its files, and the start of its containers' names.
// They are fixed; the end-to-end tests change them with -ldflags -X.
var (
	stateDir        = "/var/lib/htc-zygote"
	runDir          = "/run/htc-zygote"
	containerPrefix = "htc-"
)

// Config belongs to the machine's administrator. The service can neither read
// nor change it. It comes from the settings file, from what install kept, and
// from defaults, in that order.
type Config struct {
	Service     string   `json:"service"`      // base URL, https
	ReleaseKeys []string `json:"release_keys"` // as release.FormatPublicKey writes them
	// Allow replaces the whole of DefaultPolicy.
	Allow *Policy `json:"allow,omitempty"`

	// SelfUpdate set to false keeps this program as it is until the owner or a
	// package manager replaces it.
	SelfUpdate *bool `json:"self_update,omitempty"`

	// SendLogs set to false keeps the logs of this program and of the components
	// on the machine. LogBufferMB limits the space they take until the service
	// has them.
	SendLogs    *bool `json:"send_logs,omitempty"`
	LogBufferMB int   `json:"log_buffer_mb,omitempty"`

	keys []*mldsa.PublicKey // ReleaseKeys
	// Tests set these to directories of their own.
	stateDir, runDir, containerPrefix string
	warnings                          []string
	file                              string            // the settings file, if there is one
	origins                           map[string]string // by setting
}

// Where a setting came from.
const (
	FromFile    = "file"    // the settings file
	FromState   = "state"   // what htc-zygote install kept
	FromDefault = "default" // neither has it
)

// Settings are the names of the settings, in order.
var Settings = []string{"service", "release_keys", "allow", "self_update", "send_logs", "log_buffer_mb"}

// installed is what install keeps. Fields are only ever added, since an older
// version may read it after an update was taken back.
type installed struct {
	Service     string   `json:"service,omitempty"`
	ReleaseKeys []string `json:"release_keys,omitempty"`
}

// withRemoved is the file with the settings that are no longer read. A file
// that has them is still accepted, with a warning for each.
type withRemoved struct {
	Config
	DockerSocket    json.RawMessage `json:"docker_socket_path"`
	StateDir        json.RawMessage `json:"state_dir"`
	RunDir          json.RawMessage `json:"run_dir"`
	ContainerPrefix json.RawMessage `json:"container_prefix"`
}

// StateDir is where the agent keeps what it knows.
func (c *Config) StateDir() string { return c.stateDir }

// RunDir is where the agent keeps what lasts until the machine starts again.
func (c *Config) RunDir() string { return c.runDir }

// Warnings are about settings in the file that are no longer read.
func (c *Config) Warnings() []string { return c.warnings }

// File is the settings file that was read, or empty if there was none.
func (c *Config) File() string { return c.file }

// Origins say where each setting came from: FromFile, FromState or
// FromDefault.
func (c *Config) Origins() map[string]string { return maps.Clone(c.origins) }

func (c *Config) sendsLogs() bool { return c.SendLogs == nil || *c.SendLogs }

//go:embed default-policy.json
var defaultPolicy []byte

// DefaultPolicy is what a machine allows whose settings do not say.
func DefaultPolicy() (*Policy, error) {
	var p Policy
	dec := json.NewDecoder(bytes.NewReader(defaultPolicy))
	dec.DisallowUnknownFields()
	return &p, dec.Decode(&p)
}

// LoadConfig reads the settings file at path, if there is one, and what
// install kept. It refuses a file that anyone but root could have written.
func LoadConfig(path string) (*Config, error) {
	return loadConfig(path, filepath.Join(stateDir, installedFile))
}

func loadConfig(path, installedPath string) (*Config, error) {
	c, given, err := readSettingsFile(path)
	if err != nil {
		return nil, err
	}
	var inst installed
	switch err := checkOwnedByRoot(installedPath, true); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("refusing the settings in %s: %w", installedPath, err)
	default:
		if err := readJSON(installedPath, &inst); err != nil {
			return nil, err
		}
	}
	c.origins = map[string]string{}
	for _, name := range Settings {
		c.origins[name] = FromDefault
		if given[name] {
			c.origins[name] = FromFile
		}
	}
	if !given["service"] && inst.Service != "" {
		c.Service, c.origins["service"] = inst.Service, FromState
	}
	if !given["release_keys"] && len(inst.ReleaseKeys) > 0 {
		c.ReleaseKeys, c.origins["release_keys"] = slices.Clone(inst.ReleaseKeys), FromState
	}
	if c.Service == "" && len(c.ReleaseKeys) == 0 {
		return nil, fmt.Errorf("this machine is not set up: neither %s nor %s names a service. "+
			"Run: htc-zygote install -service URL -release-keys FILE", path, installedPath)
	}
	if err := c.complete(); err != nil {
		if c.file != "" {
			return nil, fmt.Errorf("%s: %w", c.file, err)
		}
		return nil, err
	}
	return c, nil
}

// readSettingsFile reads the settings file, and says which settings it has. A
// file that is not there has none.
func readSettingsFile(path string) (*Config, map[string]bool, error) {
	if err := checkOwnedByRoot(path, true); errors.Is(err, fs.ErrNotExist) {
		return &Config{}, nil, nil
	} else if err != nil {
		return nil, nil, fmt.Errorf("refusing the settings in %s: %w", path, err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // checked above
	if err != nil {
		return nil, nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var file withRemoved
	if err := dec.Decode(&file); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	given := map[string]bool{}
	for name, v := range members {
		given[name] = string(v) != "null"
	}
	c := file.Config
	c.file = path
	for _, r := range []struct {
		name, fixed string
		given       json.RawMessage
	}{
		{"docker_socket_path", DockerSocket, file.DockerSocket},
		{"state_dir", stateDir, file.StateDir},
		{"run_dir", runDir, file.RunDir},
		{"container_prefix", containerPrefix, file.ContainerPrefix},
	} {
		if r.given != nil {
			c.warnings = append(c.warnings, fmt.Sprintf("%s in %s is no longer a setting and is ignored (it is always %s); remove it",
				r.name, path, r.fixed))
		}
	}
	return &c, given, nil
}

// SaveInstalled keeps the service and release keys that install was given. A
// settings file that names them wins over these.
func SaveInstalled(service string, keys []string) error {
	return saveInstalled(filepath.Join(stateDir, installedFile), service, keys)
}

func saveInstalled(path, service string, keys []string) error {
	c := Config{Service: service, ReleaseKeys: keys, stateDir: stateDir, runDir: runDir}
	if err := c.complete(); err != nil {
		return err
	}
	if err := makeDir(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeJSON(path, &installed{Service: c.Service, ReleaseKeys: keys})
}

// DefaultPaths are settings that say only where things are.
func DefaultPaths() *Config {
	return &Config{stateDir: stateDir, runDir: runDir, containerPrefix: containerPrefix}
}

// complete checks the settings and fills in defaults.
func (c *Config) complete() error {
	u, err := url.Parse(c.Service)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("service %q is not an https address", c.Service)
	}
	c.Service = strings.TrimRight(c.Service, "/")
	if len(c.ReleaseKeys) == 0 {
		return errors.New("release_keys is empty, so no release could be trusted")
	}
	c.keys = nil
	for _, k := range c.ReleaseKeys {
		key, err := release.ParsePublicKey(k)
		if err != nil {
			return fmt.Errorf("release_keys has an entry that cannot be used: %w", err)
		}
		c.keys = append(c.keys, key)
	}
	c.stateDir = cmp.Or(c.stateDir, stateDir)
	c.runDir = cmp.Or(c.runDir, runDir)
	c.containerPrefix = cmp.Or(c.containerPrefix, containerPrefix)
	if c.LogBufferMB = cmp.Or(c.LogBufferMB, 64); c.LogBufferMB < 4 || c.LogBufferMB > 64<<10 {
		return fmt.Errorf("log_buffer_mb is %d; it must be at least 4 and at most 65536", c.LogBufferMB)
	}
	for _, p := range []string{c.stateDir, c.runDir} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("%q is not a clean absolute path", p)
		}
	}
	if c.Allow == nil {
		var err error
		if c.Allow, err = DefaultPolicy(); err != nil {
			return err
		}
	}
	return c.Allow.validate()
}
