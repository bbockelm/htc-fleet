//go:build !embed_frontend

package webui

import "io/fs"

// Export returns nil: this program was built without the web interface.
func Export() (fs.FS, error) { return nil, nil }
