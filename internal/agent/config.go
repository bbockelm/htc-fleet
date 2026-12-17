package agent

import (
	"bytes"
	"cmp"
	"crypto/mldsa"
	_ "embed" // for the default policy
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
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
