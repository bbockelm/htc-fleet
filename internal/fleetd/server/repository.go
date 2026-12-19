package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
	"github.com/bbockelm/htc-fleet/internal/fleetd/pkgrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secfile"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/keys"
	"github.com/bbockelm/htc-fleet/release"
)

// The repository of htc-zygote is in repoDir in the data directory. Its key is
// kept in the database, encrypted, or without a database key in
// repoKeyFile.
const (
	repoDir     = "repo"
	repoKeyName = "repository_openpgp"
	repoKeyFile = "repository.key"
	maxKeyFile  = 64 << 10

	// releaseKeysPath serves the release keys, one per line.
	releaseKeysPath = "/release-keys"

	// repoRetryEvery is how often the service tries again to take the
	// repository that another process holds.
	repoRetryEvery = 30 * time.Second
)

// repoTools replaces the programs that write the indexes, in tests.
type repoTools struct {
	createRepo, ftpArchive func(context.Context, string) error
	check                  func(path, format string) error
	// retry replaces the ticker of waitForRepository, which reports on
	// tried whether each try took the repository.
	retry <-chan time.Time
	tried chan<- bool
}

// repoBuilder is what builds the repository once the service holds it.
type repoBuilder struct {
	r       *pkgrepo.Repo
	key     *pkgrepo.Key
	armored []byte // the release keys, one after the other
}

// repository is the apt and dnf repository that the service serves.
type repository struct {
	index *pkgrepo.Index
	root  *os.Root // the index's directory
	key   []byte   // the repository key, public
	// releaseKeys are the keys that sign RPMs of releases, one after the
	// other, if dnf checks the RPMs.
	releaseKeys []byte
	repoFile    []byte
	sources     []byte
	unlock      func() error // releases the repository's directory
}

// serviceHost is the host of the service's address.
func (s *Server) serviceHost() string {
	if u, err := url.Parse(s.cfg.PublicURL); err == nil && u.Host != "" {
		return u.Host
	}
	return s.cfg.PublicURL
}

// openRepository copies the packages that the service offers into the
// repository, and writes its indexes. Without packages or the programs that
// write the indexes, there is no repository; that, and what goes wrong with
// the repository, is logged and leaves the plain downloads. If another
// process holds the repository, waitForRepository builds it once that one
// lets go. Only the repository's key keeps the service from starting.
func (s *Server) openRepository(ctx context.Context) error {
	pkgs := s.packages()
	if len(pkgs) == 0 {
		return nil
	}
	createRepo, ftpArchive, missing := pkgrepo.Tools()
	if s.tools != nil {
		createRepo, ftpArchive, missing = s.tools.createRepo, s.tools.ftpArchive, nil
	}
	if createRepo == nil && ftpArchive == nil {
		s.log.Info("machines are offered packages to download, but no repository: "+strings.Join(missing, " and ")+" are not installed",
			"packages", len(pkgs))
		return nil
	}
	if len(missing) > 0 {
		s.log.Warn("part of the repository of htc-zygote is missing: " + strings.Join(missing, " and ") + " is not installed")
	}
	key, err := s.repositoryKey(ctx)
	if err != nil {
		return err
	}
	releaseKeys := keys.PackageKeys()
	if s.releasePackageKeys != nil {
		releaseKeys = s.releasePackageKeys
	}
	var ring openpgp.EntityList
	var armored []byte
	for _, k := range releaseKeys {
		list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(k.Armored))
		if err != nil {
			s.log.Error("a key that signs RPMs of releases cannot be read", "key", k.Name, "err", err)
			continue
		}
		ring = append(ring, list...)
		armored = append(armored, k.Armored...)
		if !bytes.HasSuffix(armored, []byte("\n")) {
			armored = append(armored, '\n')
		}
	}
	r := &pkgrepo.Repo{Dir: filepath.Join(s.cfg.DataDir, repoDir), Key: key, ReleaseKey: ring, CreateRepo: createRepo, FTPArchive: ftpArchive, Log: s.log}
	if s.tools != nil {
		r.Check = s.tools.check
	}
	b := &repoBuilder{r: r, key: key, armored: armored}
	if !s.buildRepository(ctx, b) {
		s.log.Warn("another process uses the repository of htc-zygote; until it ends, machines are offered the downloads",
			"dir", r.Dir, "retry_every", repoRetryEvery.String())
		s.repoWaiting = b
	}
	return nil
}

// waitForRepository tries again and again to take the repository that
// another process held when the service started, and builds it once it can,
// until ctx ends.
func (s *Server) waitForRepository(ctx context.Context) {
	b := s.repoWaiting
	if b == nil {
		return
	}
	var tick <-chan time.Time
	var tried chan<- bool
	if s.tools != nil && s.tools.retry != nil {
		tick, tried = s.tools.retry, s.tools.tried
	} else {
		t := time.NewTicker(repoRetryEvery)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
		done := s.buildRepository(ctx, b)
		if tried != nil {
			tried <- done
		}
		if done {
			return
		}
	}
}

// buildRepository builds the repository and offers it, if it can take it.
// It reports false only if another process holds it.
func (s *Server) buildRepository(ctx context.Context, b *repoBuilder) bool {
	r, key := b.r, b.key
	unlock, err := r.Lock()
	if errors.Is(err, pkgrepo.ErrLocked) {
		return false
	}
	if err != nil {
		s.log.Error("there is no repository of htc-zygote; machines are offered the downloads", "dir", r.Dir, "err", err)
		return true
	}
	pkgs := s.packages()
	sources := make([]pkgrepo.Source, 0, len(pkgs))
	for _, p := range pkgs {
		sources = append(sources, pkgrepo.Source{Name: p.Name, SHA256: p.SHA256, Open: func() (io.ReadCloser, error) { return p.Open() }})
	}
	x, err := r.Build(ctx, sources)
	if err != nil {
		s.log.Error("the repository of htc-zygote", "dir", r.Dir, "err", err)
	}
	if x == nil {
		_ = unlock() // a file that is only read
		return true
	}
	root, err := os.OpenRoot(x.Dir)
	if err != nil {
		s.log.Error("the repository of htc-zygote", "dir", x.Dir, "err", err)
		_ = unlock() // a file that is only read
		return true
	}
	host := s.serviceHost()
	repo := &repository{index: x, root: root, key: key.Public(), sources: pkgrepo.AptSources(s.cfg.PublicURL, host, key.Public()),
		repoFile: pkgrepo.DNFRepo(s.cfg.PublicURL, host, x.GPGCheck), unlock: unlock}
	if x.GPGCheck {
		repo.releaseKeys = b.armored
	}
	s.pkgRepo.Store(repo)
	s.log.Info("machines are offered a repository of htc-zygote", "dir", r.Dir, "packages", x.Packages, "apt", x.Deb, "dnf", x.RPM,
		"gpgcheck", x.GPGCheck, "key", key.Fingerprint())
	return true
}

// closeRepository releases the repository's directory. waitForRepository
// has returned.
func (s *Server) closeRepository() error {
	repo := s.pkgRepo.Swap(nil)
	if repo == nil {
		return nil
	}
	return errors.Join(repo.root.Close(), repo.unlock())
}

// repositoryKey reads the repository's key, or makes it.
func (s *Server) repositoryKey(ctx context.Context) (*pkgrepo.Key, error) {
	file := filepath.Join(s.cfg.DataDir, repoKeyFile)
	for _, left := range []string{file + ".new", file + ".dead"} {
		if err := os.Remove(left); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	bits := cmp.Or(s.repoKeyBits, pkgrepo.KeyBits)
	newKey := func() ([]byte, error) {
		k, err := pkgrepo.NewKey("htc-fleet repository", s.serviceHost(), bits)
		if err != nil {
			return nil, err
		}
		s.log.Info("made the repository's key", "fingerprint", k.Fingerprint(), "user_id", k.UserID())
		if _, err := os.Lstat(filepath.Join(s.cfg.DataDir, repoDir, "current")); err == nil {
			s.log.Warn("the repository was signed with a key that is lost; machines that use the repository must add the new key "+
				"from "+s.cfg.PublicURL+pkgrepo.Path+pkgrepo.KeyFile, "fingerprint", k.Fingerprint())
		}
		return k.Private()
	}
	data, err := s.store.Blob(ctx, repoKeyName, func() ([]byte, error) {
		data, err := readKeyFile(file, "the repository key file")
		if data != nil {
			s.log.Info("the repository's key is moved into the database", "file", file)
		}
		return data, err
	}, newKey)
	if errors.Is(err, store.ErrNoKey) {
		s.log.Warn("the repository's key is kept unencrypted, in a file: there is neither a signing key nor "+s.cfg.Setting("database.kek_file"), "file", file)
		if data, err = readKeyFile(file, "the repository key file"); err == nil && data == nil {
			if data, err = newKey(); err == nil {
				err = writeKeyFile(file, data)
			}
		}
	} else if err == nil {
		err = removeKeyFile(file)
	}
	if err != nil {
		return nil, fmt.Errorf("the repository's key: %w", err)
	}
	return pkgrepo.ParseKey(data)
}

// readKeyFile returns what a file holds, or nil if there is none. The file
// must be a file, not a link, and the service's own, as secfile.CheckWritten
// checks.
func readKeyFile(name, what string) ([]byte, error) {
	li, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file; remove it", name)
	}
	f, err := os.Open(name) //nolint:gosec // in the configured data directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !os.SameFile(li, fi) {
		return nil, errors.Join(fmt.Errorf("%s changed while it was read", name), err)
	}
	if err := secfile.CheckWritten(f, what); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxKeyFile {
		return nil, fmt.Errorf("%s is damaged; remove it to have it made again", name)
	}
	return data, nil
}

// writeKeyFile writes a file that only the service may read, at once.
func writeKeyFile(name string, data []byte) error {
	tmp := name + ".new"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

// releaseKeys serves the keys that the service trusts to sign releases, one
// per line, for htc-zygote install -release-keys -.
func (s *Server) releaseKeys(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	var out bytes.Buffer
	for _, k := range s.cfg.Keys() {
		out.WriteString(release.FormatPublicKey(k) + "\n")
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(out.Bytes()))
}

const noRepository = "This service has no repository of htc-zygote."

// repoFile serves the files that set up the repository on a machine, and
// the keys.
func (s *Server) repoFile(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	repo := s.pkgRepo.Load()
	if repo == nil {
		http.Error(w, noRepository, http.StatusNotFound)
		return
	}
	var body []byte
	kind := "text/plain; charset=utf-8"
	switch r.PathValue("file") {
	case pkgrepo.RepoFile:
		if repo.index.RPM {
			body = repo.repoFile
		}
	case pkgrepo.SourcesFile:
		if repo.index.Deb {
			body = repo.sources
		}
	case pkgrepo.KeyFile:
		body, kind = repo.key, "application/pgp-keys"
	case pkgrepo.ReleaseKeyFile:
		body, kind = repo.releaseKeys, "application/pgp-keys"
	}
	if body == nil {
		http.Error(w, "There is no such file.", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", kind)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

// repoContent serves a file of the dnf or apt repository.
func (s *Server) repoContent(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	repo := s.pkgRepo.Load()
	if repo == nil {
		http.Error(w, noRepository, http.StatusNotFound)
		return
	}
	dir, file := pkgrepo.RPMDir, r.PathValue("rpm")
	if !strings.HasPrefix(r.URL.Path, pkgrepo.Path+pkgrepo.RPMDir+"/") {
		dir, file = pkgrepo.DebDir, r.PathValue("deb")
	}
	if (dir == pkgrepo.RPMDir && !repo.index.RPM) || (dir == pkgrepo.DebDir && !repo.index.Deb) {
		http.Error(w, noRepository, http.StatusNotFound)
		return
	}
	name := path.Join(dir, file)
	if file == "" || !fs.ValidPath(name) || name != dir+"/"+file {
		http.Error(w, "There is no such file.", http.StatusNotFound)
		return
	}
	f, err := repo.root.Open(name)
	if err != nil {
		http.Error(w, "There is no such file.", http.StatusNotFound)
		return
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.Error(w, "There is no such file.", http.StatusNotFound)
		return
	}
	switch path.Ext(name) {
	case ".rpm":
		w.Header().Set("Content-Type", "application/x-rpm")
	case ".deb":
		w.Header().Set("Content-Type", "application/vnd.debian.binary-package")
	case ".asc", ".gpg":
		w.Header().Set("Content-Type", "application/pgp-signature")
	case "":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	http.ServeContent(w, r, path.Base(name), fi.ModTime(), f)
}

// repositoryOffers reports, for the session, which repositories hold the
// packages that the service offers now: by format, the address of the file
// that sets it up on a machine.
func (s *Server) repositoryOffers(pkgs []*builds.Package) map[string]string {
	repo := s.pkgRepo.Load()
	if repo == nil {
		return nil
	}
	byFormat := map[string][]string{}
	for _, p := range pkgs {
		byFormat[p.Format] = append(byFormat[p.Format], p.Name)
	}
	out := map[string]string{}
	if repo.index.Offers(builds.Deb, byFormat[builds.Deb]) {
		out[builds.Deb] = s.cfg.PublicURL + pkgrepo.Path + pkgrepo.SourcesFile
	}
	if repo.index.Offers(builds.RPM, byFormat[builds.RPM]) {
		out[builds.RPM] = s.cfg.PublicURL + pkgrepo.Path + pkgrepo.RepoFile
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
