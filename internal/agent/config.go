package agent

import (
	"bytes"
	"cmp"
	"crypto/mldsa"
	_ "embed" // for the default policy
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/bbockelm/htc-fleet/release"
)

// DefaultConfigPath is where the administrator's settings are.
const DefaultConfigPath = "/etc/htc-zygote/config.json"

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
// nor change it.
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

// LoadConfig reads the settings, and refuses a file that anyone but root could
// have written.
func LoadConfig(path string) (*Config, error) {
	if err := checkOwnedByRoot(path, true); err != nil {
		return nil, fmt.Errorf("refusing the settings in %s: %w", path, err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // checked above
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var file withRemoved
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c := file.Config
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
	if err := c.complete(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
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
