package dockerproxy

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strings"
)

// The files of an image archive that name its images.
const (
	archiveManifest = "manifest.json"
	archiveRepos    = "repositories"
	archiveIndex    = "index.json"
)

// maxNames is the most that a file naming images may hold.
const maxNames = 1 << 20

// load copies an image archive from src to dst, and fails at the first thing
// that the policy does not allow: a name that is not a job's, or an entry
// that could change what the names are once Docker unpacks the archive. What
// failed is never written.
func (p *Policy) load(dst io.Writer, src io.Reader) error {
	tr := tar.NewReader(src)
	tw := tar.NewWriter(dst)
	seen := map[string]bool{}
	links := map[string]bool{} // entries that are symbolic links
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return tw.Close()
		}
		if err != nil {
			return refuse("the image is not an uncompressed tar archive: %v", err)
		}
		name := path.Clean(h.Name)
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return refuse("the image archive has the entry %q", h.Name)
		}
		if seen[name] && h.Typeflag != tar.TypeDir {
			return refuse("the image archive has %s twice", name)
		}
		seen[name] = true
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if links[dir] {
				return refuse("the image archive has %s below a symbolic link", name)
			}
		}
		top := name == archiveManifest || name == archiveRepos || name == archiveIndex
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeDir:
		case tar.TypeSymlink:
			target := path.Join(path.Dir(name), h.Linkname) //nolint:gosec // checked here, not followed
			if top || path.IsAbs(h.Linkname) || target == ".." || strings.HasPrefix(target, "../") {
				return refuse("the image archive has a symbolic link %s to %s", name, h.Linkname)
			}
			links[name] = true
		default:
			return refuse("the image archive has %s, which is not a file or a directory", name)
		}
		if err := tw.WriteHeader(h); err != nil { //nolint:gosec // passed on to Docker, not written here; names are checked above
			return err
		}
		if !top {
			if _, err := io.Copy(tw, tr); err != nil { //nolint:gosec // passed on as it comes, not expanded
				return err
			}
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxNames+1))
		if err != nil {
			return err
		}
		if len(data) > maxNames {
			return refuse("the image archive's %s is too big", name)
		}
		if err := p.archiveNames(name, data); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
}

// archiveNames checks the names that one of the files of an archive gives
// its images.
func (p *Policy) archiveNames(file string, data []byte) error {
	var names []string
	switch file {
	case archiveManifest:
		var m []struct{ RepoTags []string }
		if err := json.Unmarshal(data, &m); err != nil {
			return refuse("the image archive's %s cannot be read", file)
		}
		for _, image := range m {
			names = append(names, image.RepoTags...)
		}
	case archiveRepos:
		var m map[string]map[string]string
		if err := json.Unmarshal(data, &m); err != nil {
			return refuse("the image archive's %s cannot be read", file)
		}
		for repo, tags := range m {
			for tag := range tags {
				names = append(names, repo+":"+tag)
			}
		}
	case archiveIndex:
		var idx struct {
			Manifests []struct{ Annotations map[string]string }
		}
		if err := json.Unmarshal(data, &idx); err != nil {
			return refuse("the image archive's %s cannot be read", file)
		}
		for _, m := range idx.Manifests {
			for _, key := range []string{"io.containerd.image.name", "org.opencontainers.image.ref.name"} {
				if n, ok := m.Annotations[key]; ok {
					names = append(names, n)
				}
			}
		}
	}
	for _, n := range names {
		if !p.jobImage(n) {
			return refuse("the image archive names %q, which is not a name for a job's image", n)
		}
	}
	return nil
}
