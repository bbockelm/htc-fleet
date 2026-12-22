// Package dockerproxy serves a component a Docker socket of its own, on which
// it may make and manage the containers of its jobs and nothing else. Each
// request is checked, its body included, before it goes on to Docker.
package dockerproxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bbockelm/htc-fleet/policy"
	"github.com/bbockelm/htc-fleet/release"
)

// Policy is what one component may do through its socket. The agent keeps it
// in a label of the component's container, so that it outlasts a restart.
type Policy struct {
	// Label is the KEY=VALUE label that every container of a job has. Only
	// containers that have it can be seen or touched.
	Label string `json:"label"`
	// Images are the names of jobs' images; one that ends in "/" allows all
	// below it.
	Images []string `json:"images"`
	// OwnImage is the component's own image, by digest, which jobs may use
	// too.
	OwnImage string `json:"own_image,omitempty"`
	// Networks are the networks that a job's container may be on, "none"
	// included.
	Networks []string `json:"networks"`
	// DNS are the name servers that a job's container may be given.
	DNS []string `json:"dns,omitempty"`
	// Binds are the host paths that a job's container may mount, with what is
	// below them.
	Binds []Bind `json:"binds,omitempty"`
	// Devices are the host devices that a job's container may have.
	Devices []string `json:"devices,omitempty"`
	// GPUs: a job's container may have the GPUs.
	GPUs bool `json:"gpus,omitempty"`
	// CapAdd are capabilities that a job's container may get back.
	CapAdd []string `json:"cap_add,omitempty"`
	// Seccomp is the SHA-256 of the compacted seccomp profile that a job's
	// container may have in place of Docker's.
	Seccomp string `json:"seccomp,omitempty"`
	// AppArmor is an AppArmor profile that a job's container may run under in
	// place of Docker's.
	AppArmor string `json:"apparmor,omitempty"`
	// Env are the NAME=VALUE entries starting with NVIDIA_ that a job's
	// container may have; it may have no others that start so.
	Env []string `json:"env,omitempty"`
	// MinUID is the lowest user and group number that a job's container
	// may run as. It is at least 1.
	MinUID int `json:"min_uid,omitempty"`
	// JobLabels are the KEY=VALUE labels of the jobs of every component,
	// this one's included. No other container may have their keys.
	JobLabels []string `json:"job_labels,omitempty"`
	// Reserved are names that a job's container may not have: those of the
	// components and their containers.
	Reserved []string `json:"reserved,omitempty"`
}

// Bind is a host path that jobs' containers may mount, with what is below
// it. Docker is asked for a mount of Volume, a local volume of the path that
// the agent made, with what is below the path as a subpath of the volume:
// Docker then follows no symbolic link below the path.
type Bind struct {
	Path     string `json:"path"`
	Writable bool   `json:"writable,omitempty"`
	Volume   string `json:"volume,omitempty"`
}

// BindVolumePrefix starts the names of the volumes of binds.
const BindVolumePrefix = "htc-bind-"

// BindVolume is the name of the volume of a component's bind of root.
func BindVolume(component, root string) string {
	sum := sha256.Sum256([]byte(root))
	return BindVolumePrefix + component + "-" + hex.EncodeToString(sum[:8])
}

// BindVolumeOptions are the options of the local volume of root.
func BindVolumeOptions(root string) map[string]string {
	return map[string]string{"type": "none", "o": "bind", "device": root}
}

// ForComponent is the policy of a component with docker_jobs. image is the
// component's own image by digest; gpus says that the component has the
// host's GPUs; apparmor is the name of the component's AppArmor profile, if
// it has one in place. The caller fills in JobLabels and Reserved.
func ForComponent(c *release.Component, image string, gpus bool, apparmor string) (*Policy, error) {
	j := c.DockerJobs
	if j == nil {
		return nil, errors.New("the component has no docker_jobs")
	}
	p := &Policy{
		Label: c.JobLabel, Images: j.Images, OwnImage: image, Networks: j.Networks, DNS: j.DNS,
		Devices: j.Devices, GPUs: j.GPUs && gpus, CapAdd: j.CapAdd, Env: j.Env, MinUID: j.MinUID,
		JobLabels: []string{c.JobLabel},
	}
	for _, b := range j.Binds {
		p.Binds = append(p.Binds, Bind{Path: b.Path, Writable: b.Writable, Volume: BindVolume(c.Name, b.Path)})
	}
	if j.Seccomp != "" {
		sum, err := SeccompHash(j.Seccomp)
		if err != nil {
			return nil, err
		}
		p.Seccomp = sum
	}
	if j.AppArmor {
		p.AppArmor = apparmor
	}
	return p, nil
}

// SeccompHash is how Policy.Seccomp names a profile.
func SeccompHash(profile string) (string, error) {
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(profile)); err != nil {
		return "", err
	}
	sum := sha256.Sum256(b.Bytes())
	return hex.EncodeToString(sum[:]), nil
}

// labelKV is the label as a key and a value.
func (p *Policy) labelKV() (string, string) {
	k, v, _ := strings.Cut(p.Label, "=")
	return k, v
}

// refusal is a request that the policy does not allow. Its text is for
// people, and goes back to the client; code is the same for every refusal
// for the same reason, whatever the request had in it.
type refusal struct{ why, code string }

func (r *refusal) Error() string { return r.why }

// maxReason is the most of a reason that is kept, as what the client sent
// may be in it.
const maxReason = 256

func refuse(format string, args ...any) error { return refusalOf(format, args...) }

func refusalOf(format string, args ...any) *refusal {
	return &refusal{why: clip(fmt.Sprintf(format, args...), maxReason), code: format}
}

// clip cuts s to at most n bytes, at the start of a character, and marks the
// cut.
func clip(s string, n int) string { //nolint:unparam // maxReason and maxRequest are the same for now
	if len(s) <= n {
		return s
	}
	cut := n - len("...")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.ToValidUTF8(s[:cut], "") + "..."
}

// isRefusal returns err as a refusal, if it is one.
func isRefusal(err error) (*refusal, bool) {
	var r *refusal
	if errors.As(err, &r) {
		return r, true
	}
	return nil, false
}

// imageRE is an image reference as Docker reads one, with nothing more.
var imageRE = regexp.MustCompile(`^(?:[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)*(?::[0-9]{1,5})?/)?` +
	`[a-z0-9]+(?:(?:\.|__?|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|__?|-+)[a-z0-9]+)*)*` +
	`(?::[A-Za-z0-9_][A-Za-z0-9._-]{0,127})?(?:@sha256:[0-9a-f]{64})?$`)

// jobImage reports whether ref names a job's image: one below Images. An
// image ID never does.
func (p *Policy) jobImage(ref string) bool {
	if !imageRE.MatchString(ref) || !strings.Contains(ref, "/") {
		return false
	}
	return (&policy.Policy{Images: p.Images}).AllowsImage(policy.Repository(ref))
}

// image reports whether a job may use the image that ref names.
func (p *Policy) image(ref string) bool {
	return (p.OwnImage != "" && ref == p.OwnImage) || p.jobImage(ref)
}

// bindOf finds the bind that src is, or is below: the narrowest, if binds
// nest. sub is the rest of src, "" for the bind itself.
func (p *Policy) bindOf(src string) (b Bind, sub string, err error) {
	if !path.IsAbs(src) || path.Clean(src) != src {
		return b, "", refuse("a job may not mount %q, which is not a clean absolute path", src)
	}
	found := false
	for _, c := range p.Binds {
		rest, ok := "", src == c.Path
		if !ok {
			rest, ok = strings.CutPrefix(src, strings.TrimSuffix(c.Path, "/")+"/")
		}
		if ok && (!found || len(c.Path) > len(b.Path)) {
			b, sub, found = c, rest, true
		}
	}
	if !found {
		return b, "", refuse("a job may not mount %s", src)
	}
	if sub != "" && !validSubpath(sub) {
		return b, "", refuse("a job may not mount %s, which is not a clean path below %s", src, b.Path)
	}
	return b, sub, nil
}

// validSubpath reports whether sub is a path within a volume as Docker
// takes one, and as nothing else: relative, clean, and with no part that is
// empty, "." or "..".
func validSubpath(sub string) bool {
	if sub == "" || path.IsAbs(sub) || path.Clean(sub) != sub {
		return false
	}
	return !slices.ContainsFunc(strings.Split(sub, "/"), func(part string) bool {
		return part == "" || part == "." || part == ".."
	})
}

// capability is a capability's name without CAP_, in capitals.
func capability(name string) string { return strings.TrimPrefix(strings.ToUpper(name), "CAP_") }

func (p *Policy) capAllowed(name string) bool {
	return slices.ContainsFunc(p.CapAdd, func(a string) bool { return capability(a) == capability(name) })
}

// slicePattern is a systemd slice below htc.slice, or htc.slice itself.
var slicePattern = regexp.MustCompile(`^htc(-[A-Za-z0-9_]+)*\.slice$`)

// cgroupParent is what a job's container gets: within htc.slice, as the
// container of the component is. systemd says that Docker's cgroup driver
// is systemd, which takes a slice's name; cgroupfs takes a path.
func cgroupParent(asked string, systemd bool) (string, error) {
	switch {
	case asked == "" && systemd:
		return "htc.slice", nil
	case asked == "":
		return "/htc.slice", nil
	case systemd && slicePattern.MatchString(asked):
		return asked, nil
	case !systemd && strings.HasPrefix(asked, "/") && path.Clean(asked) == asked &&
		(asked == "/htc.slice" || strings.HasPrefix(asked, "/htc.slice/")):
		return asked, nil
	}
	return "", refuse("a job's container may not be in cgroup %s, which is not within htc.slice as Docker's cgroup driver names it", asked)
}

// env checks a container's environment.
func (p *Policy) env(entries []string) error {
	for _, e := range entries {
		name, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(strings.ToUpper(name), "NVIDIA_") && !slices.Contains(p.Env, e) {
			return refuse("a job may not set %s", name)
		}
	}
	return nil
}

// The variables of NVIDIA's container runtime that say which GPUs and
// which of their drivers' libraries a container gets.
const (
	nvidiaDevices      = "NVIDIA_VISIBLE_DEVICES"
	nvidiaCapabilities = "NVIDIA_DRIVER_CAPABILITIES"
)

// nvidiaHarmless are variables of NVIDIA's container runtime that an image
// may set: they only ask that the driver be recent enough, or name the
// image. Images for CUDA set them.
var nvidiaHarmless = []string{"NVIDIA_REQUIRE_", "NVIDIA_DISABLE_REQUIRE", "NVIDIA_PRODUCT_NAME"}

// jobEnv adds to a container's environment, which env has checked, what
// NVIDIA's container runtime would otherwise take from the image: no GPUs
// unless the policy gives them, and only the driver capabilities that it
// allows.
func (p *Policy) jobEnv(entries []string) []string {
	has := func(name string) bool {
		return slices.ContainsFunc(entries, func(e string) bool { return strings.HasPrefix(e, name+"=") })
	}
	out := slices.Clone(entries)
	if !p.GPUs && !has(nvidiaDevices) {
		out = append(out, nvidiaDevices+"=void")
	}
	if !has(nvidiaCapabilities) {
		caps := nvidiaCapabilities + "=compute,utility"
		if i := slices.IndexFunc(p.Env, func(e string) bool { return strings.HasPrefix(e, nvidiaCapabilities+"=") }); i >= 0 {
			caps = p.Env[i]
		}
		out = append(out, caps)
	}
	return out
}

// imageEnv checks the environment that an image gives its containers.
// NVIDIA's variables are as for a job's own, but for those that jobEnv
// sets in its place, and those that are harmless.
func (p *Policy) imageEnv(entries []string) error {
	for _, e := range entries {
		name, _, _ := strings.Cut(e, "=")
		upper := strings.ToUpper(name)
		switch {
		case !strings.HasPrefix(upper, "NVIDIA_"), slices.Contains(p.Env, e):
		case name == nvidiaCapabilities, name == nvidiaDevices:
		case slices.ContainsFunc(nvidiaHarmless, func(h string) bool { return strings.HasPrefix(name, h) }):
		default:
			return refuse("a job's image may not set %s", name)
		}
	}
	return nil
}

// imageLabels checks the labels that an image gives its containers: none
// with the agent's prefix, nor the key of a job's label, which only the
// proxy gives.
func (p *Policy) imageLabels(labels map[string]string) error {
	for k := range labels {
		if strings.HasPrefix(strings.ToLower(k), policy.ReservedLabelPrefix) {
			return refuse("a job's image may not have label %s", k)
		}
		for _, l := range p.JobLabels {
			if key, _, _ := strings.Cut(l, "="); strings.EqualFold(k, key) {
				return refuse("a job's image may not have label %s, which marks the containers of jobs", k)
			}
		}
	}
	return nil
}

// containerName checks the name that a job's container is to have.
func (p *Policy) containerName(name string) error {
	n := strings.TrimPrefix(name, "/")
	if strings.HasPrefix(strings.ToLower(n), "htc-") || slices.ContainsFunc(p.Reserved, func(r string) bool { return strings.EqualFold(r, n) }) {
		return refuse("a job's container may not be named %s", n)
	}
	return nil
}

// user checks the user that a container runs as: numbers, at least MinUID.
func (p *Policy) user(u string) error {
	uid, gid, ok := strings.Cut(u, ":")
	least := max(p.MinUID, 1)
	for _, n := range []string{uid, gid} {
		v, err := atoiStrict(n)
		if !ok || err != nil || v < least {
			return refuse("a job's container may not run as user %q: it must be UID:GID, %d or more", u, least)
		}
	}
	return nil
}

func atoiStrict(s string) (int, error) {
	if s == "" || len(s) > 10 || strings.TrimLeft(s, "0123456789") != "" {
		return 0, errors.New("not a number")
	}
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n, nil
}
