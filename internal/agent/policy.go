package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/bbockelm/htc-fleet/policy"
	"github.com/bbockelm/htc-fleet/release"
)

// Policy is what the administrator lets a release do, in the setting allow.
type Policy = policy.Policy

// Bind is a host path that containers may see.
type Bind = policy.Bind

// IsolationPolicy is what the administrator asks of a release's isolation.
type IsolationPolicy = policy.Isolation

// DefaultPolicy is what a machine allows whose settings do not say: the
// policy of defaults.conf.
func DefaultPolicy() (*Policy, error) { return defaultPolicy() }

// checkPolicy reports everything in a rendered release that p does not allow
// on this machine.
func checkPolicy(p *Policy, r *release.Release) error {
	if err := p.Check(r, checkBindSource); err != nil {
		return err
	}
	return checkProcessPaths(r)
}

// checkBind checks one bind mount against p and this machine.
func checkBind(p *Policy, m release.Mount) error { return p.CheckBind(m, checkBindSource) }

// checkBindSource makes sure that the path means what it says, now and later.
// A missing source is left to the moment the container is made.
func checkBindSource(m release.Mount) error {
	err := checkOwnedByRoot(m.Source, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s cannot be shared with a container: %w", m.Source, err)
	}
	return nil
}

// pinned is the reference Docker knows the image by: no tag, since Docker does
// not keep one beside a digest.
func pinned(ref string) string {
	name, digest, _ := strings.Cut(ref, "@")
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name = name[:colon]
	}
	return name + "@" + digest
}
