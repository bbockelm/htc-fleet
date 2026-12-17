package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/bbockelm/htc-fleet/internal/fleetd/mint"
	"github.com/bbockelm/htc-fleet/internal/fleetd/seal"
)

// signingKeys are the HTCondor signing keys under which the database's key is
// kept: pool_tokens.signing_key_file, if it is set, and
// database.signing_key_files, each once. A key that cannot be read is left
// out with a warning: if the database needs it, UseKeys refuses and names the
// keys it is kept under, and if not, it should not keep the service from
// starting. unread names the files that could not be read, and why.
func (s *Server) signingKeys() (keys []seal.SigningKey, unread []string) {
	files := append([]string{s.cfg.PoolTokens.SigningKeyFile}, s.cfg.Database.SigningKeyFiles...)
	for i, path := range files {
		if path == "" {
			continue
		}
		material, err := mint.ReadKey(path)
		if err != nil {
			if i > 0 || !errors.Is(err, fs.ErrNotExist) || s.cfg.PoolTokens.Enabled {
				s.log.Warn("a signing key for the database's key cannot be read", "file", path, "err", err)
				unread = append(unread, err.Error())
			}
			continue
		}
		id, dup := filepath.Base(path), false
		for _, k := range keys {
			dup = dup || bytes.Equal(k.Material, material)
			if k.ID == id {
				id = path
			}
		}
		if !dup {
			keys = append(keys, seal.SigningKey{ID: id, Material: material})
		}
	}
	return keys, unread
}

// useKeys opens or makes the database's key.
func (s *Server) useKeys(ctx context.Context) error {
	keys, unread := s.signingKeys()
	setup, err := s.store.UseKeys(ctx, s.cfg.Database.KEKFile, keys)
	for _, k := range keys {
		clear(k.Material)
	}
	if err != nil && len(unread) > 0 {
		return fmt.Errorf("%w. These signing keys could not be read: %s", err, strings.Join(unread, "; "))
	}
	if err != nil {
		return err
	}
	if setup.Source == "" {
		s.log.Warn("sessions are stored unencrypted: there is neither a signing key nor database.kek_file", "unread", unread)
		return nil
	}
	ids := make([]string, len(keys))
	for i, k := range keys {
		ids[i] = k.ID
	}
	s.log.Info("the database's key is ready", "source", setup.Source, "signing_keys", strings.Join(ids, ","),
		"kept_under", strings.Join(setup.WrappedUnder, ","), "added", strings.Join(setup.Added, ","), "encrypted_rows", setup.Sealed)
	return nil
}
