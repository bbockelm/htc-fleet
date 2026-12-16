// Package version holds what the build was stamped with.
package version

// Version and Commit are set with -ldflags -X.
var (
	Version = "dev"
	Commit  = ""
)
