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

// staged holds htc-zygote-linux-<arch>.gz files.
//
//go:embed staged
var staged embed.FS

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
		if out[arch], err = io.ReadAll(z); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	return out, nil
})
