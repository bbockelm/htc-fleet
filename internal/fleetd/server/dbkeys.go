package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/htcondor/htc-fleet/internal/fleetd/mint"
	"github.com/htcondor/htc-fleet/internal/fleetd/seal"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
)

// signingKeys are the HTCondor signing keys under which the database's key is
// kept: pool_tokens.signing_key_file, if it is set, and
// database.signing_key_files, or in the HTCondor form every key in
// SEC_PASSWORD_DIRECTORY, each once. A named file that cannot be read is an
// error, which names it; but while pool tokens are off,
// pool_tokens.signing_key_file is passed over if it is not there, and with a
// warning if it cannot be used. So is a file of SEC_PASSWORD_DIRECTORY that
// is not a usable key, unless no usable key remains.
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
	named := len(files)
	files = append(files, inDir...)
	var unusable []string
	for i, path := range files {
		if path == "" && i == 0 {
			continue
		}
		material, err := mint.ReadKey(path)
		switch {
		case err != nil && i == 0 && !s.cfg.PoolTokens.Enabled && errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil && i == 0 && s.cfg.PoolTokens.Enabled:
			return fail(fmt.Errorf("%s: %w", s.cfg.Setting("pool_tokens.signing_key_file"), err))
		case err != nil && i > 0 && i < named:
			return fail(fmt.Errorf("%s: %w", s.cfg.Setting("database.signing_key_files"), err))
		case err != nil:
			if !slices.Contains(unusable, path) {
				s.log.Warn("a signing key that cannot be used does not keep the database's key", "file", path, "error", err)
				unusable = append(unusable, path)
			}
			continue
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
	if len(keys) == 0 && len(unusable) > 0 {
		return nil, fmt.Errorf("%s: no signing key can be used: %s", s.cfg.Setting("database.signing_key_files"), strings.Join(unusable, ", "))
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
