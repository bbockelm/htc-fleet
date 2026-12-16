//go:build embed_frontend

package webui

import (
	"embed"
	"io/fs"
)

// dist is the static export, copied from web/out before the build.
//
//go:embed all:dist
var dist embed.FS

// Export returns the web interface compiled into this program.
func Export() (fs.FS, error) { return fs.Sub(dist, "dist") }
