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

	"github.com/bbockelm/htc-zygote/release"
)

// DefaultConfigPath is where the administrator's settings are.
const DefaultConfigPath = "/etc/htc-zygote/config.json"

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

	// These have defaults and are seldom set.
	DockerSocket    string `json:"docker_socket_path,omitempty"`
	StateDir        string `json:"state_dir,omitempty"`
	RunDir          string `json:"run_dir,omitempty"`
	ContainerPrefix string `json:"container_prefix,omitempty"`

	keys []*mldsa.PublicKey // ReleaseKeys
}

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
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.complete(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// DefaultPaths are the settings that say where things are.
func DefaultPaths() *Config {
	return &Config{
		DockerSocket: "/run/docker.sock", StateDir: "/var/lib/htc-zygote", RunDir: "/run/htc-zygote",
		ContainerPrefix: "htc-",
	}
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
	def := DefaultPaths()
	c.DockerSocket = cmp.Or(c.DockerSocket, def.DockerSocket)
	c.StateDir = cmp.Or(c.StateDir, def.StateDir)
	c.RunDir = cmp.Or(c.RunDir, def.RunDir)
	c.ContainerPrefix = cmp.Or(c.ContainerPrefix, def.ContainerPrefix)
	if c.LogBufferMB = cmp.Or(c.LogBufferMB, 64); c.LogBufferMB < 4 || c.LogBufferMB > 64<<10 {
		return fmt.Errorf("log_buffer_mb is %d; it must be at least 4 and at most 65536", c.LogBufferMB)
	}
	for _, p := range []string{c.DockerSocket, c.StateDir, c.RunDir} {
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
