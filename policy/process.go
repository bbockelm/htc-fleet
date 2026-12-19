package policy

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/bbockelm/htc-fleet/release"
)

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (p *Policy) validateProcesses() error {
	for name, paths := range map[string][]string{"programs": p.Programs, "config_dirs": p.ConfigDirs} {
		for _, path := range paths {
			if !filepath.IsAbs(path) || filepath.Clean(path) != path || !release.ASCIIPath(path) {
				return fmt.Errorf("allow.%s has %q, which is not a clean absolute path in ASCII", name, path)
			}
		}
	}
	for _, program := range p.Programs {
		for _, dir := range p.ConfigDirs {
			if release.Below(program, dir) {
				return fmt.Errorf("allow.programs has %s, which lies in %s of allow.config_dirs", program, dir)
			}
		}
	}
	for _, name := range p.Users {
		if !release.ValidUser(name) {
			return fmt.Errorf("allow.users has %q, which is not an account's name", name)
		}
	}
	for list, names := range map[string][]string{"condor_settings": p.CondorSettings, "condor_expressions": p.CondorExpressions} {
		for _, name := range names {
			if !release.SettingNameRE.MatchString(name) || release.StatementWord(name) {
				return fmt.Errorf("allow.%s has %q, which is not the name of a setting", list, name)
			}
		}
	}
	for _, name := range p.Environment {
		switch {
		case !envNameRE.MatchString(name):
			return fmt.Errorf("allow.environment has %q, which is not a name", name)
		case release.RefusedEnv(name):
			return fmt.Errorf("allow.environment has %s, which a process may never set", name)
		}
	}
	return nil
}

// checkProcess reports what of a process the policy does not allow. Whether
// the host's paths are safe to use is for the host to say.
func (p *Policy) checkProcess(c *release.Component) (errs []error) {
	if c.User != "" && !slices.Contains(p.Users, c.User) {
		errs = append(errs, fmt.Errorf("running as %s is not allowed", c.User))
	}
	for _, program := range c.HostPrograms() {
		if !slices.ContainsFunc(p.Programs, func(a string) bool { return release.SamePath(a, program) }) {
			errs = append(errs, fmt.Errorf("running %s is not allowed", program))
		}
		for _, dir := range p.ConfigDirs {
			if release.Below(program, dir) {
				errs = append(errs, fmt.Errorf("running %s is not allowed: it lies in %s", program, dir))
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Env)) {
		switch {
		case release.RefusedEnv(name):
			errs = append(errs, fmt.Errorf("setting %s is never allowed", name))
		case !slices.Contains(p.Environment, name):
			errs = append(errs, fmt.Errorf("setting %s is not allowed", name))
		}
	}
	for _, f := range c.Files {
		errs = append(errs, p.checkSettings(f)...)
	}
	for _, dir := range c.HostDirs() {
		if !slices.ContainsFunc(p.ConfigDirs, func(a string) bool { return release.SamePath(a, dir) }) {
			errs = append(errs, fmt.Errorf("owning %s is not allowed", dir))
		}
	}
	return errs
}

// checkSettings reports what of a process's file of HTCondor configuration
// the policy does not allow.
func (p *Policy) checkSettings(f release.File) (errs []error) {
	settings, err := release.Settings(f.Template)
	if err != nil {
		return []error{fmt.Errorf("file %s: %w", f.Path, err)}
	}
	var refused []string
	for _, s := range settings {
		switch {
		case containsFold(p.CondorExpressions, s.Name):
			if err := release.CheckSubexpression(s.Value); err != nil {
				errs = append(errs, fmt.Errorf("file %s: line %d: %s: %w", f.Path, s.Line, s.Name, err))
			}
		case containsFold(p.CondorSettings, s.Name):
			if err := release.CheckPlainValue(s.Value); err != nil {
				errs = append(errs, fmt.Errorf("file %s: line %d: %s: %w", f.Path, s.Line, s.Name, err))
			}
		case !containsFold(refused, s.Name):
			refused = append(refused, s.Name)
			errs = append(errs, fmt.Errorf("file %s: setting %s is not allowed", f.Path, s.Name))
		}
	}
	return errs
}
