package server

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleetd/builds"
	"github.com/bbockelm/htc-zygote/release"
)

// distribution returns the agent builds if this service can install machines,
// and otherwise says why it cannot.
func (s *Server) distribution() (map[string]*builds.Build, string) {
	all, err := s.builds.All()
	if err != nil {
		s.log.Error("reading the htc-zygote builds", "err", err)
	}
	switch {
	case len(all) == 0:
		return nil, "This service was set up without builds of htc-zygote, so it cannot install machines."
	case s.installer == nil:
		return all, "This build of htc-fleetd has no install script."
	}
	return all, ""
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
	all, why := s.distribution()
	if why != "" {
		http.Error(w, why, http.StatusNotFound)
		return
	}
	// The address is the configured one, never what the request says.
	p := InstallerParams{ServiceURL: s.cfg.PublicURL, Builds: map[string]InstallerBuild{}}
	for _, k := range s.cfg.Keys() {
		p.ReleaseKeys = append(p.ReleaseKeys, release.FormatPublicKey(k))
	}
	for arch, b := range all {
		p.Builds[arch] = InstallerBuild{URL: s.cfg.PublicURL + api.DownloadPath + b.Name(), SHA256: b.SHA256}
	}
	script, err := s.installer(p)
	if err != nil {
		s.log.Error("making the install script", "err", err)
		http.Error(w, "The install script could not be made. Tell the people who run this service.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(script))
}

// download serves the builds and their digests.
func (s *Server) download(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	all, why := s.distribution()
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
