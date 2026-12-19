package pkgrepo

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
)

// The repository's directory holds:
//
//	packages/          every package that was ever copied in; none is replaced
//	index-XXXX/rpm/    links to the RPMs, and repodata/ with repomd.xml.asc
//	index-XXXX/deb/    links to the debs, Packages, Release, Release.gpg, InRelease
//	current            a link to the index in use, replaced at once
//	.lock              locked by the process that uses the repository
const (
	packagesDir  = "packages"
	currentLink  = "current"
	lockFileName = ".lock"
	indexPrefix  = "index-"
	tmpPrefix    = ".tmp-"
	// RPMDir and DebDir are the repositories in an index.
	RPMDir = "rpm"
	DebDir = "deb"
)

// Source is a package to copy into the repository.
type Source struct {
	Name   string // its file name, as builds.ParsePackageName reads it
	SHA256 string
	Open   func() (io.ReadCloser, error)
}

// Repo is a repository in a directory.
type Repo struct {
	Dir string
	Key *Key
	// ReleaseKey is the key that signs RPMs of a release, if any.
	ReleaseKey openpgp.EntityList
	// CreateRepo writes the dnf metadata of the RPMs in a directory, and
	// FTPArchive writes Packages, Packages.gz and Release for the debs in
	// one. A nil one is a tool that is missing.
	CreateRepo, FTPArchive func(ctx context.Context, dir string) error
	// Log takes the warnings about what the repository leaves out, if not
	// nil.
	Log *slog.Logger
	// Check, if not nil, replaces the reading of a package of a format
	// (builds.RPM or builds.Deb) that tells whether the tools can index it.
	Check func(path, format string) error
}

func (r *Repo) log() *slog.Logger {
	if r.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return r.Log
}

// ErrLocked is that another process uses the repository.
var ErrLocked = errors.New("another process uses the repository")

// Lock takes the repository for this process until unlock is called, or the
// process ends. Build switches the index and removes the others, which
// another process may be serving: only the process that holds the lock may
// build, and serve what it built. It fails at once with ErrLocked if another
// process holds it.
func (r *Repo) Lock() (unlock func() error, err error) {
	if err := os.MkdirAll(r.Dir, 0o755); err != nil { //nolint:gosec // public files, in a private directory
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(r.Dir, lockFileName), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the repository's own
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f.Close, nil
}

// Tools returns the programs that write the indexes, and names those that
// are missing.
func Tools() (createRepo, ftpArchive func(context.Context, string) error, missing []string) {
	if _, err := exec.LookPath("createrepo_c"); err == nil {
		createRepo = createRepoC
	} else {
		missing = append(missing, "createrepo_c")
	}
	if _, err := exec.LookPath("apt-ftparchive"); err == nil {
		ftpArchive = aptFTPArchive
	} else {
		missing = append(missing, "apt-ftparchive")
	}
	return createRepo, ftpArchive, missing
}

func run(ctx context.Context, dir string, stdout io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // the two tools Tools found
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func createRepoC(ctx context.Context, dir string) error {
	return run(ctx, dir, io.Discard, "createrepo_c", "--no-database", "--quiet", ".")
}

func aptFTPArchive(ctx context.Context, dir string) error {
	var packages bytes.Buffer
	if err := run(ctx, dir, &packages, "apt-ftparchive", "packages", "."); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "Packages"), packages.Bytes(), 0o644); err != nil { //nolint:gosec // public
		return err
	}
	var gz bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression) // a valid level
	_, _ = zw.Write(packages.Bytes())                       // to memory
	_ = zw.Close()
	if err := os.WriteFile(filepath.Join(dir, "Packages.gz"), gz.Bytes(), 0o644); err != nil { //nolint:gosec // public
		return err
	}
	var release bytes.Buffer
	if err := run(ctx, dir, &release, "apt-ftparchive",
		"-o", "APT::FTPArchive::Release::Origin=htc-fleet",
		"-o", "APT::FTPArchive::Release::Label=htc-fleet",
		"-o", "APT::FTPArchive::Release::Description=htc-zygote, from an htc-fleet service",
		"release", "."); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "Release"), release.Bytes(), 0o644) //nolint:gosec // public
}

// Index is what the repository serves.
type Index struct {
	Dir      string // holds RPMDir and DebDir
	RPM, Deb bool   // whether each has an index
	// Current names the packages to copy in that the repository holds
	// unchanged.
	Current map[string]bool
	// GPGCheck is that the RPMs to copy in are all signed by the release
	// key, so that dnf can check them.
	GPGCheck bool
	// Packages is how many packages the repository holds.
	Packages int
}

// Offers reports whether the index of a format (builds.Deb or builds.RPM)
// holds every one of names unchanged.
func (x *Index) Offers(format string, names []string) bool {
	if x == nil || (format == builds.RPM && !x.RPM) || (format == builds.Deb && !x.Deb) || len(names) == 0 {
		return false
	}
	for _, n := range names {
		if !x.Current[n] {
			return false
		}
	}
	return true
}

// Build copies the packages in current into the repository, then writes the
// indexes of all that it holds in a new directory and switches to it. A
// package already there under the same name is kept, and one with other
// contents is refused. The indexes leave out the versions newer than the
// newest in current, and, with a warning, the packages that cannot be read;
// a package of current that cannot be read is an error, and the index of its
// format does not offer it. With no current package it builds nothing. The
// index is nil if there is none; the error lists what went wrong, also beside
// an index.
func (r *Repo) Build(ctx context.Context, current []Source) (*Index, error) {
	if len(current) == 0 {
		return nil, errors.New("there is no current package")
	}
	pool := filepath.Join(r.Dir, packagesDir)
	if err := os.MkdirAll(pool, 0o755); err != nil { //nolint:gosec // public files, in a private directory
		return nil, err
	}
	if err := removeLeftovers(r.Dir, pool); err != nil {
		return nil, err
	}
	var errs []error
	x := &Index{Current: map[string]bool{}}
	for _, src := range current {
		if err := r.add(pool, src); err != nil {
			errs = append(errs, err)
			continue
		}
		x.Current[src.Name] = true
	}
	rpms, debs, err := held(pool)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	x.Packages = len(rpms) + len(debs)
	rpms, err = r.indexable(pool, builds.RPM, rpms, newestVersion(builds.RPM, current), x)
	errs = append(errs, err)
	debs, err = r.indexable(pool, builds.Deb, debs, newestVersion(builds.Deb, current), x)
	errs = append(errs, err)
	dir, err := os.MkdirTemp(r.Dir, indexPrefix)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // public files
		return nil, errors.Join(append(errs, err)...)
	}
	x.Dir = dir
	if len(rpms) > 0 && r.CreateRepo != nil {
		if err := r.index(builds.RPM, func(names []string) error {
			return r.indexRPMs(ctx, pool, filepath.Join(dir, RPMDir), names)
		}, filepath.Join(dir, RPMDir), rpms, x.Current); err != nil {
			errs = append(errs, fmt.Errorf("the dnf repository: %w", err))
		} else {
			x.RPM = true
		}
	}
	if len(debs) > 0 && r.FTPArchive != nil {
		if err := r.index(builds.Deb, func(names []string) error {
			return r.indexDebs(ctx, pool, filepath.Join(dir, DebDir), names, x.Current)
		}, filepath.Join(dir, DebDir), debs, x.Current); err != nil {
			errs = append(errs, fmt.Errorf("the apt repository: %w", err))
		} else {
			x.Deb = true
		}
	}
	if !x.RPM && !x.Deb {
		return nil, errors.Join(append(errs, os.RemoveAll(dir))...)
	}
	if err := r.use(dir); err != nil {
		return nil, errors.Join(append(errs, err, os.RemoveAll(dir))...)
	}
	if x.RPM {
		signed, err := r.releaseSigned(pool, current)
		errs = append(errs, err)
		x.GPGCheck = signed
	}
	return x, errors.Join(errs...)
}

// newestVersion is the newest version of the packages in current, of either
// format, as the package manager of format orders them, or "" if there is
// none.
func newestVersion(format string, current []Source) string {
	newest := ""
	for _, src := range current {
		if p := builds.ParsePackageName(src.Name); p != nil && (newest == "" || compareVersions(format, p.Version, newest) > 0) {
			newest = p.Version
		}
	}
	return newest
}

// indexable returns the packages of a format in the pool that the index
// holds: those not newer than newest, unless it is "", that can be read. A
// package of x.Current that cannot be read is an error, and leaves
// x.Current.
func (r *Repo) indexable(pool, format string, names []string, newest string, x *Index) ([]string, error) {
	check := r.Check
	if check == nil {
		check = checkPackage
	}
	var out, newer []string
	var errs []error
	for _, n := range names {
		if p := builds.ParsePackageName(n); newest != "" && compareVersions(format, p.Version, newest) > 0 {
			newer = append(newer, n)
			continue
		}
		if err := check(filepath.Join(pool, n), format); err != nil {
			if x.Current[n] {
				delete(x.Current, n)
				errs = append(errs, fmt.Errorf("%s cannot be indexed: %w", n, err))
			} else {
				r.log().Warn("a package in the repository cannot be read, and is left out of the index", "package", n, "err", err)
			}
			continue
		}
		out = append(out, n)
	}
	if len(newer) > 0 {
		r.log().Info("packages newer than the version that the service offers are left out of the index", "packages", newer, "version", newest)
	}
	return out, errors.Join(errs...)
}

// index writes the index of a format, of names, in dir. If that fails, and
// some of names are not current, it writes the index of those that are.
func (r *Repo) index(format string, write func(names []string) error, dir string, names []string, current map[string]bool) error {
	err := write(names)
	if err == nil {
		return nil
	}
	var only []string
	for _, n := range names {
		if current[n] {
			only = append(only, n)
		}
	}
	if len(only) == 0 || len(only) == len(names) {
		return err
	}
	r.log().Warn("the index of every version cannot be written; it holds only the version that the service offers", "format", format, "err", err)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return write(only)
}

// removeLeftovers removes what a build that was cut short left, and the
// indexes not in use.
func removeLeftovers(dir, pool string) error {
	inUse, _ := os.Readlink(filepath.Join(dir, currentLink))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if (strings.HasPrefix(e.Name(), indexPrefix) && e.Name() != inUse) || strings.HasPrefix(e.Name(), tmpPrefix) {
			errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	entries, err = os.ReadDir(pool)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tmpPrefix) {
			errs = append(errs, os.Remove(filepath.Join(pool, e.Name())))
		}
	}
	return errors.Join(errs...)
}

// add copies a package into the pool, unless one of its name is there.
func (r *Repo) add(pool string, src Source) error {
	if builds.ParsePackageName(src.Name) == nil || filepath.Base(src.Name) != src.Name {
		return fmt.Errorf("%s is not the name of a package of htc-zygote", src.Name)
	}
	dst := filepath.Join(pool, src.Name)
	if same, err := holds(dst, src.SHA256); err == nil {
		if !same {
			return fmt.Errorf("%s is refused: the repository holds another package of that name, which is kept", src.Name)
		}
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	in, err := src.Open()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	tmp, err := os.CreateTemp(pool, tmpPrefix)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), in)
	if err == nil {
		err = tmp.Sync()
	}
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != src.SHA256 {
		return fmt.Errorf("%s changed while it was copied", src.Name)
	}
	// A link, unlike a rename, never replaces a file that is there.
	if err := os.Link(tmp.Name(), dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return r.add(pool, src)
		}
		return err
	}
	return nil
}

// holds reports whether the file at path, which must be a regular file, has
// the SHA-256 sum. It returns an error that is fs.ErrNotExist if there is
// none.
func holds(path, sum string) (bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, nil
	}
	f, err := os.Open(path) //nolint:gosec // in the repository
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == sum, nil
}

// held returns the packages in the pool: regular files with the names of
// packages of htc-zygote.
func held(pool string) (rpms, debs []string, err error) {
	entries, err := os.ReadDir(pool)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		p := builds.ParsePackageName(e.Name())
		if p == nil || !e.Type().IsRegular() {
			continue
		}
		if p.Format == builds.RPM {
			rpms = append(rpms, e.Name())
		} else {
			debs = append(debs, e.Name())
		}
	}
	return rpms, debs, nil
}

// place links the named files of the pool into dir.
func place(pool, dir string, names []string) error {
	if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // public files
		return err
	}
	for _, n := range names {
		if err := os.Link(filepath.Join(pool, n), filepath.Join(dir, n)); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) indexRPMs(ctx context.Context, pool, dir string, names []string) error {
	if err := place(pool, dir, names); err != nil {
		return err
	}
	if err := r.CreateRepo(ctx, dir); err != nil {
		return err
	}
	repomd := filepath.Join(dir, "repodata", "repomd.xml")
	data, err := os.ReadFile(repomd) //nolint:gosec // what createrepo_c wrote
	if err != nil {
		return err
	}
	sig, err := r.Key.SignDetached(data)
	if err != nil {
		return err
	}
	return os.WriteFile(repomd+".asc", sig, 0o644) //nolint:gosec // public
}

func (r *Repo) indexDebs(ctx context.Context, pool, dir string, names []string, current map[string]bool) error {
	if err := place(pool, dir, names); err != nil {
		return err
	}
	if err := r.FTPArchive(ctx, dir); err != nil {
		return err
	}
	// apt-ftparchive leaves out, with a warning, a file that it cannot read.
	packages, err := os.ReadFile(filepath.Join(dir, "Packages")) //nolint:gosec // what apt-ftparchive wrote
	if err != nil {
		return err
	}
	listed := map[string]bool{}
	for line := range strings.Lines(string(packages)) {
		if f, ok := strings.CutPrefix(strings.TrimRight(line, "\n"), "Filename: "); ok {
			listed[path.Base(f)] = true
		}
	}
	var missing, missingCurrent []string
	for _, n := range names {
		if !listed[n] {
			missing = append(missing, n)
			if current[n] {
				missingCurrent = append(missingCurrent, n)
			}
		}
	}
	if len(missingCurrent) > 0 {
		return fmt.Errorf("the Packages index leaves out %s", strings.Join(missingCurrent, ", "))
	}
	if len(missing) > 0 {
		r.log().Warn("the Packages index leaves out packages that apt-ftparchive cannot read", "packages", missing)
	}
	release, err := os.ReadFile(filepath.Join(dir, "Release")) //nolint:gosec // what apt-ftparchive wrote
	if err != nil {
		return err
	}
	detached, err := r.Key.SignDetached(release)
	if err != nil {
		return err
	}
	inline, err := r.Key.ClearSign(release)
	if err != nil {
		return err
	}
	return errors.Join(os.WriteFile(filepath.Join(dir, "Release.gpg"), detached, 0o644), //nolint:gosec // public
		os.WriteFile(filepath.Join(dir, "InRelease"), inline, 0o644)) //nolint:gosec // public
}

// use makes dir the index in use, at once, and removes the one before.
func (r *Repo) use(dir string) error {
	link := filepath.Join(r.Dir, currentLink)
	before, _ := os.Readlink(link)
	tmp := filepath.Join(r.Dir, tmpPrefix+currentLink)
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Base(dir), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		return err
	}
	if before != "" && before != filepath.Base(dir) && strings.HasPrefix(before, indexPrefix) && !strings.Contains(before, "/") {
		return os.RemoveAll(filepath.Join(r.Dir, before))
	}
	return nil
}

// releaseSigned reports whether every RPM of current is signed by a release
// key: then dnf can check them. It warns of RPMs whose signatures none of the
// release keys verifies.
func (r *Repo) releaseSigned(pool string, current []Source) (bool, error) {
	if len(r.ReleaseKey) == 0 {
		return false, nil
	}
	n := 0
	var unsigned, others []string
	for _, src := range current {
		if p := builds.ParsePackageName(src.Name); p == nil || p.Format != builds.RPM {
			continue
		}
		n++
		f, err := os.Open(filepath.Join(pool, src.Name)) //nolint:gosec // in the repository
		if err != nil {
			return false, err
		}
		sig, err := CheckRPM(f, r.ReleaseKey, time.Now())
		_ = f.Close()
		if err != nil {
			return false, fmt.Errorf("%s: %w", src.Name, err)
		}
		if sig != KeySignature {
			unsigned = append(unsigned, src.Name)
		}
		if sig == OtherSignature {
			others = append(others, src.Name)
		}
	}
	if len(others) > 0 {
		slices.Sort(others)
		r.log().Warn("RPMs carry signatures that none of the release keys verifies", "rpms", others)
	}
	if len(unsigned) > 0 && len(unsigned) < n {
		slices.Sort(unsigned)
		return false, fmt.Errorf("only some RPMs are signed by a release key; dnf checks none. Not signed: %s", strings.Join(unsigned, ", "))
	}
	return n > 0 && len(unsigned) == 0, nil
}
