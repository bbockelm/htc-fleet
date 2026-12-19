//go:build !darwin

package agent

const (
	defaultStateDir = "/var/lib/htc-zygote"
	defaultRunDir   = "/run/htc-zygote"
)

// systemLinks are links that only the operating system can change.
var systemLinks []string
