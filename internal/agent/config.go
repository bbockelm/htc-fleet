package agent

import (
	"cmp"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

// DefaultConfigPath is the settings file of earlier releases, in JSON. It is
// optional, for configuration management: each setting that it has wins over
// the configuration in HTCondor's language and over what install kept. This
// release reads it with a warning.
const DefaultConfigPath = "/etc/htc-zygote/config.json"

// installedFile, in the state directory, holds what `htc-zygote install` was
// given. Only install writes it; the agent only reads it, so nothing that the
// service sends can change it. Without ConfigFile it is read; with, it is
// there for an earlier version.
const installedFile = "settings.json"

// DockerSocket is where Docker is reached.
const DockerSocket = "/run/docker.sock"

// Where the agent keeps its files, and the start of its containers' names.
// They are fixed; the end-to-end tests change them with -ldflags -X.
var (
	stateDir        = defaultStateDir
	runDir          = defaultRunDir
	containerPrefix = "htc-"
)

// Config belongs to the machine's administrator. The service can neither read
// nor change it. It comes from the configuration in HTCondor's language, from
// the JSON settings file of earlier releases, from what install kept, and from
// the defaults in defaults.conf.
type Config struct {
	Service     string   `json:"service"`      // base URL, https
	ReleaseKeys []string `json:"release_keys"` // as release.FormatPublicKey writes them
	// Allow is the policy. In the JSON file it replaces the whole of the
	// default.
	Allow *Policy `json:"allow,omitempty"`

	// SelfUpdate set to false keeps this program as it is until the owner or a
	// package manager replaces it.
	SelfUpdate *bool `json:"self_update,omitempty"`

	// SendLogs set to false keeps the logs of this program and of the components
	// on the machine. LogBufferMB limits the space they take until the service
	// has them.
	SendLogs    *bool `json:"send_logs,omitempty"`
	LogBufferMB int   `json:"log_buffer_mb,omitempty"`

	platform string // GOOS/GOARCH, set by tests

	keys []*mldsa.PublicKey // ReleaseKeys
	// The file of AUTH_SSL_CLIENT_CAFILE, what it holds, and the roots for
	// the service's certificate: the system's and those. roots is nil
	// without a file.
	caFile string
	caPEM  []byte
	roots  *x509.CertPool
	// Tests set these to directories of their own.
	stateDir, runDir, containerPrefix string
	wslDir                            string // where htc-wsl-link writes; empty on any other machine
	warnings                          []string
	file                              string            // ConfigFile, if it was read
	jsonFile                          string            // the JSON settings file, if one was read
	files                             []string          // the files of the configuration in HTCondor's language
	origins                           map[string]string // by knob
}

// Where a setting came from, besides a file and line.
const (
	FromState   = api.FromInstall // what htc-zygote install kept, in JSON
	FromDefault = api.FromDefault // nothing set it
)

// jsonSettings are the names of the settings in the JSON file.
var jsonSettings = []string{"service", "release_keys", "allow", "self_update", "send_logs", "log_buffer_mb"}

// StateDir is where the agent keeps what it knows.
func (c *Config) StateDir() string { return c.stateDir }

// RunDir is where the agent keeps what lasts until the machine starts again.
func (c *Config) RunDir() string { return c.runDir }

// Warnings are about settings that are ignored or read for this release
// only.
func (c *Config) Warnings() []string { return c.warnings }

// File is ConfigFile if it was read, or the JSON settings file if that was
// read instead, or empty.
func (c *Config) File() string { return cmp.Or(c.file, c.jsonFile) }

// JSONFile is the JSON settings file of earlier releases, if it was read.
func (c *Config) JSONFile() string { return c.jsonFile }

// Files are the files of the configuration in HTCondor's language that were
// read, in order.
func (c *Config) Files() []string { return slices.Clone(c.files) }

// Origins say where each knob came from: a file and line, FromState or
// FromDefault.
func (c *Config) Origins() map[string]string { return maps.Clone(c.origins) }

// Report is what the service is told about the settings.
func (c *Config) Report() *api.Settings {
	return &api.Settings{File: c.File(), Origins: c.Origins(), Allow: c.Allow, AllowLacks: c.AllowLacks()}
}

// customPolicy reports whether any knob of the policy is set.
func (c *Config) customPolicy() bool {
	return slices.ContainsFunc(policyKnobs, func(k string) bool { return c.origins[k] != FromDefault })
}

// AllowLacks says what the policy lacks of the built-in one, when it is set
// and lacks something. It is empty otherwise.
func (c *Config) AllowLacks() string {
	if !c.customPolicy() || c.Allow == nil {
		return ""
	}
	def, err := DefaultPolicy()
	if err != nil {
		return ""
	}
	lacks := c.Allow.Lacks(def)
	if len(lacks) == 0 {
		return ""
	}
	if c.jsonFile != "" && c.origins[knobImages] == c.jsonFile {
		return fmt.Sprintf("allow in %s lacks these entries of the built-in policy: %s. Releases that need them are refused.",
			c.jsonFile, strings.Join(lacks, "; "))
	}
	return fmt.Sprintf("The ZYGOTE_ALLOW settings lack these entries of the built-in policy: %s. Releases that need them are refused.",
		strings.Join(lacks, "; "))
}

func (c *Config) sendsLogs() bool { return c.SendLogs == nil || *c.SendLogs }

// DefaultPaths are settings that say only where things are.
func DefaultPaths() *Config {
	return &Config{stateDir: stateDir, runDir: runDir, containerPrefix: containerPrefix}
}

// fleetAddress is the service's address as endorsements name it.
func (c *Config) fleetAddress() string {
	if a, err := release.FleetAddress(c.Service); err == nil {
		return a
	}
	return c.Service
}

// complete checks the settings and fills in defaults.
func (c *Config) complete() error {
	if _, err := release.FleetAddress(c.Service); err != nil {
		return fmt.Errorf("the service (FLEETD_URL) %q is not an https address", c.Service)
	}
	c.Service = strings.TrimRight(c.Service, "/")
	if len(c.ReleaseKeys) == 0 {
		return errors.New("there are no release keys (FLEET_RELEASE_KEYS), so no release could be trusted")
	}
	c.keys = nil
	for _, k := range c.ReleaseKeys {
		key, err := release.ParsePublicKey(k)
		if err != nil {
			return fmt.Errorf("a release key cannot be used: %w", err)
		}
		c.keys = append(c.keys, key)
	}
	c.stateDir = cmp.Or(c.stateDir, stateDir)
	c.runDir = cmp.Or(c.runDir, runDir)
	c.containerPrefix = cmp.Or(c.containerPrefix, containerPrefix)
	c.LogBufferMB = cmp.Or(c.LogBufferMB, 64)
	if err := checkLogBuffer(c.LogBufferMB); err != nil {
		return err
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
	if err := c.Allow.Validate(); err != nil {
		return err
	}
	return nil
}

// transport reaches the service, trusting the certificate authorities of
// AUTH_SSL_CLIENT_CAFILE besides the system's. It is nil without them.
func (c *Config) transport() http.RoundTripper {
	if c.roots == nil {
		return nil
	}
	t := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // it is one
	t.TLSClientConfig = &tls.Config{RootCAs: c.roots, MinVersion: tls.VersionTLS12}
	return t
}

// checkLogBuffer checks the size of the log buffer.
func checkLogBuffer(mb int) error {
	if mb < 4 || mb > 64<<10 {
		return fmt.Errorf("the log buffer (ZYGOTE_LOG_BUFFER_MB) is %d; it must be at least 4 and at most 65536", mb)
	}
	return nil
}
