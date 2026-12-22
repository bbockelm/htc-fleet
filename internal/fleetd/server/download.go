package server

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/installer"
	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
	"github.com/bbockelm/htc-fleet/release"
)

// distribution returns the agent builds and the script that installs them. If
// this service cannot install machines there is no script, and why says so.
func (s *Server) distribution() (all map[string]*builds.Build, script []byte, why string) {
	all, err := s.builds.All()
	if err != nil {
		s.log.Error("reading the htc-zygote builds", "err", err)
	}
	switch {
	case len(all) == 0:
		return nil, nil, "This service was set up without builds of htc-zygote, so it cannot install machines."
	case s.installer == nil:
		return all, nil, "This build of htc-fleetd has no install script."
	}
	// The address is the configured one, never what the request says.
	p := InstallerParams{ServiceURL: s.cfg.PublicURL, Builds: map[string]InstallerBuild{}}
	for _, k := range s.cfg.Keys() {
		p.ReleaseKeys = append(p.ReleaseKeys, release.FormatPublicKey(k))
	}
	for arch, b := range all {
		p.Builds[arch] = InstallerBuild{URL: s.cfg.PublicURL + api.DownloadPath + b.Name(), SHA256: b.SHA256}
	}
	if script, err = s.installer(p); err != nil {
		return all, nil, "An install script cannot be made with this service's settings: " + err.Error()
	}
	return all, script, ""
}

func (s *Server) downloadAllowed(w http.ResponseWriter, r *http.Request) bool {
	// Caches may keep an answer but must ask whether it is still current, so
	// that a script and the build it names stay together after an upgrade.
	w.Header().Set("Cache-Control", "public, no-cache")
	if s.downloadLimit.allow(s.clientIP(r)) {
		return true
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "60")
	http.Error(w, "Too many downloads from this network. Try again in a minute.", http.StatusTooManyRequests)
	return false
}

// installScript serves the script that a person pipes into a shell.
func (s *Server) installScript(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	_, script, why := s.distribution()
	if why != "" {
		http.Error(w, why, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(script))
}

// windowsScript is the script that installs a Windows PC, with the MSI that
// it downloads from this service, or why there is none.
func (s *Server) windowsScript() (msi *builds.Package, script []byte, why string) {
	if msi, why = s.windowsPackage(); msi == nil {
		return nil, nil, why
	}
	p := installer.WindowsParams{ServiceURL: s.cfg.PublicURL, MSI: installer.Build{URL: s.cfg.PublicURL + packagesPath + msi.Name, SHA256: msi.SHA256}}
	for _, k := range s.cfg.Keys() {
		p.ReleaseKeys = append(p.ReleaseKeys, release.FormatPublicKey(k))
	}
	script, err := installer.RenderWindows(p)
	if err != nil {
		return nil, nil, "An install script cannot be made with this service's settings: " + err.Error()
	}
	return msi, script, ""
}

// windowsPackage returns the MSI that this program was built with, if it is
// beside the builds, or why it is not offered.
func (s *Server) windowsPackage() (*builds.Package, string) {
	if s.windows == nil {
		return nil, "This service was set up without a package for Windows."
	}
	msi, err := s.builds.Installer(s.windows.Name, s.windows.SHA256)
	s.installerProblem(builds.MSI, "the MSI is not offered", s.windows.Name, err)
	switch {
	case err != nil:
		return nil, "This service was built with " + s.windows.Name + ", but cannot offer its copy of it. Its log says why."
	case msi == nil:
		return nil, "This service was built with " + s.windows.Name + ", but does not have the file."
	}
	return msi, ""
}

// windowsSetup returns the setup program that this program was built with,
// if it is beside the builds and the MSI is offered.
func (s *Server) windowsSetup() *builds.Package {
	if s.windows == nil || s.windows.Setup == nil {
		return nil
	}
	if msi, _ := s.windowsPackage(); msi == nil {
		return nil
	}
	name := s.windows.Setup.Name
	p, err := s.builds.Installer(name, s.windows.Setup.SHA256)
	if p == nil && err == nil {
		err = errors.New("it is not beside the builds")
	}
	s.installerProblem(builds.Exe, "the setup program for Windows is not offered", name, err)
	return p
}

// macPackage returns the Mac package that this service serves, and whether
// it is signed: the one that the update lists, or else the one that this
// program was built with. It is nil if neither is beside the builds.
func (s *Server) macPackage() (*builds.Package, bool) {
	if p := s.listedMacPackage(); p != nil {
		return p, true
	}
	if s.mac == nil {
		return nil, false
	}
	p, err := s.builds.Installer(s.mac.Name, s.mac.SHA256)
	s.installerProblem(builds.Pkg, "the Mac package is not offered", s.mac.Name, err)
	if p == nil {
		return nil, false
	}
	return p, s.mac.Signed
}

// listedMacPackage returns the Mac package that the update lists, which Macs
// install themselves.
func (s *Server) listedMacPackage() *builds.Package {
	p, err := s.builds.MacPackage(s.cfg.Keys())
	s.installerProblem("listed "+builds.Pkg, "the Mac package that the update lists is not offered", "", err)
	return p
}

// installerProblem logs a problem with the Mac package, the MSI or the setup
// program when it is not the one it logged last for that kind.
func (s *Server) installerProblem(kind, what, name string, err error) {
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	s.packagesMu.Lock()
	defer s.packagesMu.Unlock()
	if problem == s.installerProblems[kind] {
		return
	}
	if s.installerProblems == nil {
		s.installerProblems = map[string]string{}
	}
	s.installerProblems[kind] = problem
	if problem == "" {
		return
	}
	if name != "" {
		s.log.Warn(what, "package", name, "err", err)
	} else {
		s.log.Warn(what, "err", err)
	}
}

// installerFile returns the Mac package, the MSI or the setup program of
// that name that this service serves, or nil.
func (s *Server) installerFile(name string) *builds.Package {
	if p := s.listedMacPackage(); p != nil && p.Name == name {
		return p
	}
	if p, _ := s.macPackage(); p != nil && p.Name == name {
		return p
	}
	if p, _ := s.windowsPackage(); p != nil && p.Name == name {
		return p
	}
	if p := s.windowsSetup(); p != nil && p.Name == name {
		return p
	}
	return nil
}

// installWindows serves the script that a person pipes into PowerShell.
func (s *Server) installWindows(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	_, script, why := s.windowsScript()
	if why != "" {
		http.Error(w, why, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(script))
}

// download serves the builds and their digests.
func (s *Server) download(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	w = newMoving(w, s)
	all, _, why := s.distribution()
	if len(all) == 0 {
		http.Error(w, why, http.StatusNotFound)
		return
	}
	file := r.PathValue("file")
	if file == "SHA256SUMS" {
		var out bytes.Buffer
		for _, arch := range builds.Arches {
			if b := all[arch]; b != nil {
				fmt.Fprintf(&out, "%s  %s\n", b.SHA256, b.Name())
			}
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(out.Bytes()))
		return
	}
	arch, ok := strings.CutPrefix(file, builds.Prefix)
	if b := all[arch]; ok && b != nil {
		if err := b.Serve(w, r); err != nil {
			s.log.Error("serving a build", "file", file, "err", err)
			http.Error(w, "The file could not be read.", http.StatusInternalServerError)
		}
		return
	}
	var have []string
	for _, a := range builds.Arches {
		if all[a] != nil {
			have = append(have, builds.Prefix+a)
		}
	}
	slices.Sort(have)
	http.Error(w, "There is no such file. There is "+strings.Join(have, ", ")+" and SHA256SUMS.", http.StatusNotFound)
}

// packagesPath is followed by a package's file name.
const packagesPath = api.DownloadPath + builds.PackagesDir + "/"

// packages returns the packages of htc-zygote that machines may install. It
// logs a problem when it is not the one it logged last.
func (s *Server) packages() []*builds.Package {
	all, err := s.builds.Packages(s.cfg.Keys())
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	s.packagesMu.Lock()
	defer s.packagesMu.Unlock()
	if problem != s.packagesProblem {
		if problem != "" {
			s.log.Warn("some packages of htc-zygote are not offered", "err", err)
		} else {
			s.log.Info("the packages of htc-zygote are as they should be")
		}
		s.packagesProblem = problem
	}
	return all
}

// downloadPackage serves the packages and their digests. It serves only the
// files that Packages names, and the Mac package, the MSI and the setup
// program that installerFile finds.
func (s *Server) downloadPackage(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	w = newMoving(w, s)
	if file := r.PathValue("file"); strings.HasSuffix(file, ".pkg") || strings.HasSuffix(file, ".msi") || strings.HasSuffix(file, ".exe") {
		p := s.installerFile(file)
		if p == nil {
			http.Error(w, "This service offers no such package.", http.StatusNotFound)
			return
		}
		if err := p.Serve(w, r); err != nil {
			s.log.Error("serving a package", "file", file, "err", err)
			http.Error(w, "The file could not be read.", http.StatusInternalServerError)
		}
		return
	}
	all := s.packages()
	if len(all) == 0 {
		http.Error(w, "This service offers no packages of htc-zygote.", http.StatusNotFound)
		return
	}
	file := r.PathValue("file")
	if file == "SHA256SUMS" {
		var out bytes.Buffer
		for _, p := range all {
			fmt.Fprintf(&out, "%s  %s\n", p.SHA256, p.Name)
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(out.Bytes()))
		return
	}
	var have []string
	for _, p := range all {
		if p.Name == file {
			if err := p.Serve(w, r); err != nil {
				s.log.Error("serving a package", "file", file, "err", err)
				http.Error(w, "The file could not be read.", http.StatusInternalServerError)
			}
			return
		}
		have = append(have, p.Name)
	}
	http.Error(w, "There is no such file. There is "+strings.Join(have, ", ")+" and SHA256SUMS.", http.StatusNotFound)
}

// minDownloadRate is the slowest, in bytes a second, that a download may go
// on average once its first writeTimeout is over.
const minDownloadRate = 64 << 10

// moving gives a download more time for as long as it moves: writeTimeout
// after each write, up to writeTimeout and the time that its Content-Length
// takes at minDownloadRate, from the start.
type moving struct {
	http.ResponseWriter
	s     *Server
	start time.Time
	end   time.Time // set at the first write
}

func newMoving(w http.ResponseWriter, s *Server) *moving {
	return &moving{ResponseWriter: w, s: s, start: time.Now()}
}

func (m *moving) Write(b []byte) (int, error) {
	if m.end.IsZero() {
		size, err := strconv.ParseInt(m.Header().Get("Content-Length"), 10, 64)
		if err != nil || size < 0 {
			size = 0
		}
		m.end = m.start.Add(m.s.writeTimeout + time.Duration(size)*time.Second/minDownloadRate)
	}
	deadline := time.Now().Add(m.s.writeTimeout)
	if deadline.After(m.end) {
		deadline = m.end
	}
	if err := http.NewResponseController(m.ResponseWriter).SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	return m.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection.
func (m *moving) Unwrap() http.ResponseWriter { return m.ResponseWriter }
