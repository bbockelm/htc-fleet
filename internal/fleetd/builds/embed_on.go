//go:build embed_zygote

package builds

import (
	"bytes"
	"compress/gzip"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"
)

// staged holds htc-zygote-linux-<arch>.gz files and update.json, and in
// PackagesDir the Mac package, the MSI and the setup program, if they are
// there.
//
//go:embed staged
var staged embed.FS

// embedded returns the staged files by name, with the builds unpacked.
var embedded = sync.OnceValues(func() (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, arch := range Arches {
		name := "staged/" + Prefix + arch + ".gz"
		raw, err := staged.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		z, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if out[Prefix+arch], err = io.ReadAll(z); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	update, err := staged.ReadFile("staged/" + UpdateFile)
	if err == nil {
		out[UpdateFile] = update
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return out, nil
})

// embeddedPackages returns the files in staged/PackagesDir, as they are.
func embeddedPackages() fs.FS {
	sub, err := fs.Sub(staged, "staged/"+PackagesDir)
	if err != nil {
		panic(err) // a constant name
	}
	return sub
}
