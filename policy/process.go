package policy

import (
	"fmt"
	"path/filepath"
	"slices"

	"github.com/bbockelm/htc-fleet/release"
)

func (p *Policy) validateProcesses() error {
	for name, paths := range map[string][]string{"programs": p.Programs, "config_dirs": p.ConfigDirs} {
		for _, path := range paths {
			if !filepath.IsAbs(path) || filepath.Clean(path) != path {
				return fmt.Errorf("allow.%s has %q, which is not a clean absolute path", name, path)
			}
		}
	}
	return nil
}

// checkProcess reports what of a process the policy does not allow. Whether
// the host's paths are safe to use is for the host to say.
func (p *Policy) checkProcess(c *release.Component) (errs []error) {
	for _, program := range c.HostPrograms() {
		if !slices.Contains(p.Programs, program) {
			errs = append(errs, fmt.Errorf("running %s is not allowed", program))
		}
	}
	for _, dir := range c.HostDirs() {
		if !slices.Contains(p.ConfigDirs, dir) {
			errs = append(errs, fmt.Errorf("owning %s is not allowed", dir))
		}
	}
	return errs
}
