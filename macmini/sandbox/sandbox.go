// Package sandbox confines the calling process, and all that it starts, to
// one directory, the system's own files and, if asked, the GPU.
package sandbox

import (
	_ "embed"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed job.sb
var template string

// Options says what a job gets beyond its own directory.
type Options struct {
	Dir      string // the job's directory
	Software string // a directory of programs that all jobs may read; may be empty
	GPU      bool
	Port     int // a local TCP port that the job may listen on and connect to; 0 for none
	Proxy    int // the local TCP port of the proxy that leads to the network; 0 for no network
}

// Profile returns the sandbox profile and its parameters. Paths travel as
// parameters, so that no name can add a rule.
func (o Options) Profile() (string, map[string]string, error) {
	if o.Software == "" {
		o.Software = "/var/empty/none"
	}
	params := map[string]string{"PORT": strconv.Itoa(o.Port), "PROXY": strconv.Itoa(o.Proxy)}
	for name, dir := range map[string]string{"JOB": o.Dir, "SOFTWARE": o.Software} {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || strings.Count(dir, "/") < 2 {
			return "", nil, fmt.Errorf("%s directory %q is not a clean path below a top directory", name, dir)
		}
		params[name] = dir
	}
	if o.Port < 0 || o.Port > 65535 || o.Proxy < 0 || o.Proxy > 65535 {
		return "", nil, errors.New("port out of range")
	}
	on := map[string]bool{"gpu": o.GPU, "port": o.Port != 0, "proxy": o.Proxy != 0}
	var out strings.Builder
	for line := range strings.Lines(template) {
		if rest, ok := strings.CutPrefix(line, ";@"); ok {
			name, rule, _ := strings.Cut(rest, " ")
			wanted, known := on[name]
			if !known {
				return "", nil, fmt.Errorf("unknown option %q in the profile", name)
			}
			if !wanted {
				continue
			}
			line = rule
		}
		out.WriteString(line)
	}
	return out.String(), params, nil
}
