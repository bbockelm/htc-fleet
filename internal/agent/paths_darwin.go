package agent

// On a Mac, /var is a link to /private/var, and /run does not exist.
const (
	defaultStateDir = "/private/var/db/htc-zygote"
	defaultRunDir   = "/private/var/run/htc-zygote"
)

// systemLinks lead into /private. They are on the system volume, which
// nobody can change.
var systemLinks = []string{"/etc", "/tmp", "/var"}
