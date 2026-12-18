package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/bbockelm/htc-fleet/internal/fleetd/mint"
	"github.com/bbockelm/htc-fleet/internal/fleetd/seal"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// signingKeys are the HTCondor signing keys under which the database's key is
// kept: pool_tokens.signing_key_file, if it is set, and
// database.signing_key_files, or in the HTCondor form every key in
// SEC_PASSWORD_DIRECTORY, each once. A file that is named and cannot be read
// is an error, which names it; but for pool_tokens.signing_key_file that does
// not exist while pool tokens are off.
func (s *Server) signingKeys() ([]seal.SigningKey, error) {
	var keys []seal.SigningKey
	fail := func(err error) ([]seal.SigningKey, error) {
		for _, k := range keys {
			clear(k.Material)
		}
		return nil, err
	}
	inDir, err := s.cfg.Database.DirectoryKeys()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.cfg.Setting("database.signing_key_files"), err)
	}
	files := append([]string{s.cfg.PoolTokens.SigningKeyFile}, s.cfg.Database.SigningKeyFiles...)
	files = append(files, inDir...)
	for i, path := range files {
		if path == "" && i == 0 {
			continue
		}
		material, err := mint.ReadKey(path)
		switch {
		case err != nil && i == 0 && !s.cfg.PoolTokens.Enabled && errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil && i == 0:
			return fail(fmt.Errorf("%s: %w", s.cfg.Setting("pool_tokens.signing_key_file"), err))
		case err != nil:
			return fail(fmt.Errorf("%s: %w", s.cfg.Setting("database.signing_key_files"), err))
		}
		id, dup := filepath.Base(path), false
		for _, k := range keys {
			dup = dup || subtle.ConstantTimeCompare(k.Material, material) == 1
			if k.ID == id {
				id = path
			}
		}
		if dup {
			clear(material)
			continue
		}
		keys = append(keys, seal.SigningKey{ID: id, Material: material})
	}
	return keys, nil
}

// useKeys opens or makes the database's key.
func (s *Server) useKeys(ctx context.Context) error {
	keys, err := s.signingKeys()
	if err != nil {
		return err
	}
	s.store.Settings = store.KeySettings{KEKFile: s.cfg.Setting("database.kek_file"),
		IssuerKey: s.cfg.Setting("pool_tokens.signing_key_file"), SigningKeys: s.cfg.Setting("database.signing_key_files")}
	setup, err := s.store.UseKeys(ctx, s.cfg.Database.KEKFile, keys)
	for _, k := range keys {
		clear(k.Material)
	}
	if err != nil {
		return err
	}
	if setup.Source == "" {
		s.log.Warn("sessions are stored unencrypted: there is neither a signing key nor " + s.cfg.Setting("database.kek_file"))
		return nil
	}
	ids := make([]string, len(keys))
	for i, k := range keys {
		ids[i] = k.ID
	}
	s.log.Info("the database's key is ready", "source", setup.Source, "signing_keys", strings.Join(ids, ","),
		"kept_under", strings.Join(setup.WrappedUnder, ","), "added", strings.Join(setup.Added, ","),
		"encrypted_rows", setup.Sealed, "dropped_unencrypted_rows", setup.Dropped)
	return nil
}
