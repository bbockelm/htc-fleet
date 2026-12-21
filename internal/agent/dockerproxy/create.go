package dockerproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/bbockelm/htc-fleet/policy"
)

// object is a JSON object whose keys are spelled as listed, whatever the case
// of the request: Docker matches the names of fields in any case.
type object map[string]json.RawMessage

// fields reads a JSON object. Names in known are given their spelling there;
// any other must have no value, or the object is refused. A name that comes
// twice, in any case, is refused, as nobody can say which Docker would take.
func fields(what string, raw json.RawMessage, known ...string) (object, error) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, refuse("%s is not a JSON object", what)
	}
	out := object{}
	for _, name := range slices.Sorted(maps.Keys(in)) {
		value := in[name]
		i := slices.IndexFunc(known, func(k string) bool { return strings.EqualFold(k, name) })
		if i < 0 {
			if !empty(value) {
				return nil, refuse("%s.%s is not allowed for a job", what, name)
			}
			continue
		}
		if _, twice := out[known[i]]; twice {
			return nil, refuse("%s has %s twice", what, known[i])
		}
		out[known[i]] = value
	}
	return out, nil
}

// maxDepth is how deep the JSON of a body may nest.
const maxDepth = 32

// uniqueKeys checks that data is one JSON value, in which no object has a
// name twice, in any case, at any depth. Docker would take the last of the
// two, and add the entries of an object that comes twice to the first.
func uniqueKeys(what string, data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := walkJSON(what, dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return refuse("%s has more than one JSON value", what)
	}
	return nil
}

// walkJSON reads one value, and checks the names of its objects.
func walkJSON(what string, dec *json.Decoder, depth int) error {
	tok, err := dec.Token()
	if err != nil {
		return refuse("%s is not JSON", what)
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if depth >= maxDepth {
		return refuse("%s nests too deeply", what)
	}
	seen := map[string]bool{}
	for dec.More() {
		if d == '{' {
			tok, err := dec.Token()
			name, ok := tok.(string)
			if err != nil || !ok {
				return refuse("%s is not JSON", what)
			}
			if seen[foldName(name)] {
				return refuse("%s has %s twice", what, name)
			}
			seen[foldName(name)] = true
		}
		if err := walkJSON(what, dec, depth+1); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return refuse("%s is not JSON", what)
	}
	return nil
}

// foldName is the same for names that are the same but for case, as
// strings.EqualFold and Docker's JSON see them.
func foldName(s string) string {
	var b strings.Builder
	for _, r := range s {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		b.WriteRune(least)
	}
	return b.String()
}

// empty reports whether a JSON value is null, false, zero, "", [] or {}:
// what Docker takes as not given.
func empty(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	switch string(t) {
	case "", "null", "false", `""`, "[]", "{}":
		return true
	}
	var a []json.RawMessage
	var o map[string]json.RawMessage
	if json.Unmarshal(t, &a) == nil {
		return len(a) == 0
	}
	if json.Unmarshal(t, &o) == nil {
		return len(o) == 0
	}
	f, err := strconv.ParseFloat(string(t), 64)
	return err == nil && f == 0
}

// emptyStruct reports whether a JSON object has only empty values, as a
// struct with nothing set does.
func emptyStruct(raw json.RawMessage) bool {
	var o map[string]json.RawMessage
	if json.Unmarshal(raw, &o) != nil {
		return empty(raw)
	}
	for _, v := range o {
		if !empty(v) {
			return false
		}
	}
	return true
}

// nullOrNothing is for lists where [] means something other than not given:
// MaskedPaths [] unmasks everything.
func nullOrNothing(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || string(t) == "null"
}

func (o object) str(name string) (string, error) {
	var s string
	if raw, ok := o[name]; ok && !nullOrNothing(raw) {
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", refuse("%s is not a string", name)
		}
	}
	return s, nil
}

func (o object) strs(name string) ([]string, error) {
	var s []string
	if raw, ok := o[name]; ok && !nullOrNothing(raw) {
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, refuse("%s is not a list of strings", name)
		}
	}
	return s, nil
}

func (o object) num(name string) (int64, error) {
	var n int64
	if raw, ok := o[name]; ok && !nullOrNothing(raw) {
		if err := json.Unmarshal(raw, &n); err != nil {
			return 0, refuse("%s is not a whole number", name)
		}
	}
	return n, nil
}

func (o object) boolean(name string) (bool, error) {
	var b bool
	if raw, ok := o[name]; ok && !nullOrNothing(raw) {
		if err := json.Unmarshal(raw, &b); err != nil {
			return false, refuse("%s is not true or false", name)
		}
	}
	return b, nil
}

func (o object) set(name string, v any) { o[name] = mustJSON(v) }

// The fields of a create request, by what may be done with them. A field of
// none of these lists must be empty, and is left out.
var (
	configFields = []string{
		"Hostname", "User", "AttachStdin", "AttachStdout", "AttachStderr", "Tty", "OpenStdin", "StdinOnce",
		"Env", "Cmd", "Image", "WorkingDir", "Entrypoint", "Labels", "StopSignal", "StopTimeout", "ArgsEscaped",
		"NetworkDisabled", "HostConfig", "NetworkingConfig",
	}
	// Docker's own limits and settings, which a job may have as it likes.
	freeHostFields = []string{
		"AutoRemove", "ConsoleSize", "ReadonlyRootfs", "Init", "CpuShares", "Memory", "NanoCpus", "CpuPeriod",
		"CpuQuota", "CpusetCpus", "CpusetMems", "MemoryReservation", "MemorySwap", "MemorySwappiness", "ShmSize",
	}
	checkedHostFields = []string{
		"Binds", "Mounts", "LogConfig", "NetworkMode", "RestartPolicy", "CapAdd", "CapDrop", "CgroupnsMode", "Dns",
		"IpcMode", "OomScoreAdj", "PidMode", "UTSMode", "UsernsMode", "Cgroup", "Privileged", "SecurityOpt",
		"Runtime", "CgroupParent", "Devices", "DeviceRequests", "PidsLimit", "OomKillDisable", "MaskedPaths",
		"ReadonlyPaths",
	}
)

// imageInfo is what the proxy needs to know of an image.
type imageInfo struct {
	ID     string `json:"Id"`
	Config struct {
		Labels  map[string]string
		Env     []string
		Volumes map[string]struct{}
	}
}

// creating is what a create request is checked against, besides the
// policy.
type creating struct {
	// image inspects an image.
	image func(ref string) (*imageInfo, error)
	// volume checks that the volume of a bind is as the agent made it.
	volume func(b Bind) error
	// systemd says that Docker's cgroup driver is systemd.
	systemd bool
	// subpaths says that Docker mounts a path within a volume: Docker 26
	// and later, with API 1.45.
	subpaths bool

	// subpath is set once the request has a mount of a path within a
	// volume, which Docker takes only with a version of the API that has
	// subpaths.
	subpath bool
}

// subpathAPI is the first version of the API, as its minor number, with
// which Docker mounts a path within a volume.
const subpathAPI = 45

// create checks the body of a create request, and returns what goes on to
// Docker: the image by the ID that was checked, the job's label added, and
// no-new-privileges, every capability dropped but those allowed, a cgroup
// within htc.slice, and each bind as a mount of its volume.
func (p *Policy) create(body []byte, how *creating) ([]byte, error) {
	if err := uniqueKeys("the container", body); err != nil {
		return nil, err
	}
	top, err := fields("the container", body, configFields...)
	if err != nil {
		return nil, err
	}
	image, err := top.str("Image")
	if err != nil {
		return nil, err
	}
	if !p.image(image) {
		return nil, refuse("a job may not use image %q", image)
	}
	// Docker gives the container the image's labels and environment. The
	// image is checked, and goes on by its ID, so that the name cannot be
	// given to another in between.
	img, err := how.image(image)
	if err != nil {
		return nil, err
	}
	if err := p.imageLabels(img.Config.Labels); err != nil {
		return nil, err
	}
	if err := p.imageEnv(img.Config.Env); err != nil {
		return nil, err
	}
	user, err := top.str("User")
	if err != nil {
		return nil, err
	}
	if err := p.user(user); err != nil {
		return nil, err
	}
	env, err := top.strs("Env")
	if err != nil {
		return nil, err
	}
	if err := p.env(env); err != nil {
		return nil, err
	}
	if hostname, err := top.str("Hostname"); err != nil || strings.ContainsAny(hostname, " \t\n/") {
		return nil, refuse("the hostname %q is not allowed", hostname)
	}
	if err := p.labels(top); err != nil {
		return nil, err
	}
	host, err := p.hostConfig(top["HostConfig"], how)
	if err != nil {
		return nil, err
	}
	network, err := host.str("NetworkMode")
	if err != nil {
		return nil, err
	}
	nc, err := networking(top["NetworkingConfig"], network)
	if err != nil {
		return nil, err
	}
	delete(top, "NetworkingConfig")
	if nc != nil {
		top.set("NetworkingConfig", nc)
	}
	top.set("Image", img.ID)
	top.set("User", user)
	top.set("Env", p.jobEnv(env))
	top.set("HostConfig", host)
	return json.Marshal(top)
}

// labels checks the container's labels and adds the job's.
func (p *Policy) labels(top object) error {
	labels := map[string]string{}
	if raw, ok := top["Labels"]; ok && !nullOrNothing(raw) {
		if err := json.Unmarshal(raw, &labels); err != nil {
			return refuse("Labels is not an object of strings")
		}
	}
	key, value := p.labelKV()
	for k := range labels {
		if strings.HasPrefix(strings.ToLower(k), policy.ReservedLabelPrefix) {
			return refuse("a job's container may not have label %s", k)
		}
		for _, l := range p.JobLabels {
			if other, _, _ := strings.Cut(l, "="); strings.EqualFold(k, other) && k != key {
				return refuse("a job's container may not have label %s, which marks the containers of jobs", k)
			}
		}
	}
	labels[key] = value
	top.set("Labels", labels)
	return nil
}

// networking checks that the only network named is the container's, with
// nothing set for it, and returns NetworkingConfig as it goes to Docker: nil
// for none.
func networking(raw json.RawMessage, network string) (object, error) {
	if raw == nil || nullOrNothing(raw) {
		return nil, nil
	}
	nc, err := fields("NetworkingConfig", raw, "EndpointsConfig")
	if err != nil {
		return nil, err
	}
	var endpoints map[string]json.RawMessage
	if raw, ok := nc["EndpointsConfig"]; ok && !nullOrNothing(raw) {
		if err := json.Unmarshal(raw, &endpoints); err != nil {
			return nil, refuse("NetworkingConfig.EndpointsConfig is not an object")
		}
	}
	if len(endpoints) == 0 {
		return nil, nil
	}
	out := map[string]object{}
	for name, settings := range endpoints {
		if name != network {
			return nil, refuse("a job's container may join no network but %s", network)
		}
		// An address of its own, aliases, a MAC address, links or options
		// are all left to Docker.
		ep, err := fields("the settings for network "+name, settings, "IPAMConfig")
		if err != nil {
			return nil, err
		}
		if raw, ok := ep["IPAMConfig"]; ok && !emptyStruct(raw) {
			return nil, refuse("a job's container may have no address of its own on network %s", name)
		}
		out[name] = object{}
	}
	return object{"EndpointsConfig": mustJSON(out)}, nil
}

func mustJSON(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain data comes here
	}
	return data
}

// hostConfig checks HostConfig, and returns it as it goes to Docker.
func (p *Policy) hostConfig(raw json.RawMessage, how *creating) (object, error) {
	if raw == nil {
		raw = json.RawMessage("{}")
	}
	h, err := fields("HostConfig", raw, slices.Concat(freeHostFields, checkedHostFields)...)
	if err != nil {
		return nil, err
	}
	if err := defaultsOnly(h); err != nil {
		return nil, err
	}
	network, err := h.str("NetworkMode")
	if err != nil || !slices.Contains(p.Networks, network) {
		return nil, refuse("a job's container may not be on network %q", network)
	}
	dns, err := h.strs("Dns")
	if err != nil {
		return nil, err
	}
	for _, d := range dns {
		if !slices.Contains(p.DNS, d) {
			return nil, refuse("a job's container may not ask name server %s", d)
		}
	}
	delete(h, "Dns")
	if len(dns) > 0 {
		h.set("Dns", dns)
	}
	if adj, err := h.num("OomScoreAdj"); err != nil || adj < 0 || adj > 1000 {
		return nil, refuse("HostConfig.OomScoreAdj %d is not allowed for a job", adj)
	}
	if n, err := h.num("PidsLimit"); err != nil || n <= 0 {
		return nil, refuse("a job's container must have a limit on its processes")
	}
	steps := []func(object) error{p.restartPolicy, p.logConfig, p.caps, p.securityOpt, p.devices, p.deviceRequests}
	for _, step := range steps {
		if err := step(h); err != nil {
			return nil, err
		}
	}
	if err := p.jobMounts(h, how); err != nil {
		return nil, err
	}
	asked, err := h.str("CgroupParent")
	if err != nil {
		return nil, err
	}
	parent, err := cgroupParent(asked, how.systemd)
	if err != nil {
		return nil, err
	}
	h.set("CgroupParent", parent)
	return h, nil
}

// defaultsOnly checks the fields of HostConfig that a job may only leave as
// Docker has them, or as private, and leaves out those that it need not pass
// on.
func defaultsOnly(h object) error {
	for _, name := range []string{"PidMode", "UTSMode", "UsernsMode", "Cgroup", "Runtime"} {
		if v, err := h.str(name); err != nil || v != "" {
			return refuse("HostConfig.%s %q is not allowed for a job", name, v)
		}
	}
	for _, name := range []string{"MaskedPaths", "ReadonlyPaths"} {
		if !nullOrNothing(h[name]) {
			return refuse("HostConfig.%s is not allowed for a job", name)
		}
		delete(h, name)
	}
	for _, name := range []string{"Privileged", "OomKillDisable"} {
		if b, err := h.boolean(name); err != nil || b {
			return refuse("HostConfig.%s is not allowed for a job", name)
		}
	}
	for _, name := range []string{"PidMode", "UTSMode", "UsernsMode", "Cgroup", "Runtime", "Privileged", "OomKillDisable"} {
		delete(h, name) // Docker's defaults, which the checks above leave
	}
	if v, err := h.str("IpcMode"); err != nil || !slices.Contains([]string{"", "private", "none"}, v) {
		return refuse("HostConfig.IpcMode %q is not allowed for a job", v)
	}
	if v, err := h.str("CgroupnsMode"); err != nil || !slices.Contains([]string{"", "private"}, v) {
		return refuse("HostConfig.CgroupnsMode %q is not allowed for a job", v)
	}
	return nil
}

func (p *Policy) restartPolicy(h object) error {
	raw, ok := h["RestartPolicy"]
	delete(h, "RestartPolicy") // Docker's default is no
	if !ok || emptyStruct(raw) {
		return nil
	}
	rp, err := fields("HostConfig.RestartPolicy", raw, "Name")
	if err != nil {
		return err
	}
	if name, err := rp.str("Name"); err != nil || (name != "" && name != "no") {
		return refuse("a job's container may not be restarted by Docker")
	}
	return nil
}

func (p *Policy) logConfig(h object) error {
	raw, ok := h["LogConfig"]
	delete(h, "LogConfig")
	if !ok || emptyStruct(raw) {
		return nil
	}
	lc, err := fields("HostConfig.LogConfig", raw, "Type", "Config")
	if err != nil {
		return err
	}
	kind, err := lc.str("Type")
	if err != nil || !slices.Contains([]string{"", "none", "local", "json-file"}, kind) {
		return refuse("a job's container may not log with %q", kind)
	}
	var cfg map[string]string
	if raw, ok := lc["Config"]; ok && !nullOrNothing(raw) {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return refuse("HostConfig.LogConfig.Config is not an object of strings")
		}
	}
	for k := range cfg {
		if k != "max-size" && k != "max-file" {
			return refuse("a job's container may not log with option %s", k)
		}
	}
	out := object{}
	out.set("Type", kind)
	if len(cfg) > 0 {
		out.set("Config", cfg)
	}
	h.set("LogConfig", out)
	return nil
}

func (p *Policy) caps(h object) error {
	add, err := h.strs("CapAdd")
	if err != nil {
		return err
	}
	for _, c := range add {
		if !p.capAllowed(c) {
			return refuse("a job's container may not have capability %s", c)
		}
	}
	delete(h, "CapAdd")
	if len(add) > 0 {
		h.set("CapAdd", add)
	}
	h.set("CapDrop", []string{"ALL"})
	return nil
}

// securityOpt allows the profiles of the policy, and adds no-new-privileges.
func (p *Policy) securityOpt(h object) error {
	opts, err := h.strs("SecurityOpt")
	if err != nil {
		return err
	}
	out := []string{"no-new-privileges"}
	for _, o := range opts {
		k, v, ok := strings.Cut(o, "=")
		if !ok {
			k, v, ok = strings.Cut(o, ":")
		}
		switch {
		case k == "no-new-privileges" && (!ok || v == "true"):
			continue
		case k == "seccomp" && v != "unconfined" && p.Seccomp != "":
			if sum, err := SeccompHash(v); err == nil && sum == p.Seccomp {
				out = append(out, "seccomp="+v)
				continue
			}
			return refuse("a job's container may not have that seccomp profile")
		case k == "apparmor" && p.AppArmor != "" && v == p.AppArmor:
			out = append(out, "apparmor="+v)
			continue
		}
		what := o
		if k == "seccomp" && len(o) > 40 {
			what = "seccomp=..."
		}
		return refuse("a job's container may not have security option %s", what)
	}
	h.set("SecurityOpt", out)
	return nil
}

// jobMounts checks HostConfig.Binds and HostConfig.Mounts, which may only
// be binds, and puts each in HostConfig.Mounts as a mount of the volume of
// the bind that it is below: see jobMount.
func (p *Policy) jobMounts(h object, how *creating) error {
	binds, err := h.strs("Binds")
	if err != nil {
		return err
	}
	delete(h, "Binds")
	var out []object
	for _, b := range binds {
		// SOURCE:TARGET[:OPTIONS], where SOURCE is a host path
		parts := strings.Split(b, ":")
		if len(parts) < 2 || len(parts) > 3 {
			return refuse("a job may not mount %q", b)
		}
		readOnly := false
		if len(parts) == 3 {
			for _, o := range strings.Split(parts[2], ",") {
				switch o {
				case "ro":
					readOnly = true
				case "rw", "private", "rprivate":
				default:
					return refuse("a job may not mount with option %q", o)
				}
			}
		}
		m, err := p.jobMount(parts[0], parts[1], readOnly, how)
		if err != nil {
			return err
		}
		out = append(out, m)
	}
	raw, ok := h["Mounts"]
	delete(h, "Mounts")
	var list []json.RawMessage
	if ok && !nullOrNothing(raw) {
		if err := json.Unmarshal(raw, &list); err != nil {
			return refuse("HostConfig.Mounts is not a list")
		}
	}
	for _, item := range list {
		m, err := fields("a mount", item, "Type", "Source", "Target", "ReadOnly", "Consistency", "BindOptions")
		if err != nil {
			return err
		}
		kind, err := m.str("Type")
		if err != nil || kind != "bind" {
			return refuse("a job may not have a mount of type %q", kind)
		}
		readOnly, err := m.boolean("ReadOnly")
		if err != nil {
			return err
		}
		if _, err := m.str("Consistency"); err != nil {
			return err // for Docker Desktop's file sharing, which has none here
		}
		if raw, ok := m["BindOptions"]; ok && !emptyStruct(raw) {
			// What they ask is so of a volume's mount: no propagation, and
			// nothing mounted below it.
			if err := bindOptions(raw); err != nil {
				return err
			}
		}
		src, err := m.str("Source")
		if err != nil {
			return err
		}
		target, err := m.str("Target")
		if err != nil {
			return err
		}
		mount, err := p.jobMount(src, target, readOnly, how)
		if err != nil {
			return err
		}
		out = append(out, mount)
	}
	if len(out) > 0 {
		h.set("Mounts", out)
	}
	return nil
}

// jobMount is the mount that goes to Docker for a bind of the host path src
// at target: the volume that the agent made of the bind that src is below,
// with the rest of src as a path within the volume. Docker opens that path
// one part at a time, below the volume, and follows no symbolic link on the
// way. Nothing from the image is copied into the volume.
func (p *Policy) jobMount(src, target string, readOnly bool, how *creating) (object, error) {
	if !cleanPath(target) {
		return nil, refuse("a job may not mount at %q", target)
	}
	b, sub, err := p.bindOf(src)
	if err != nil {
		return nil, err
	}
	switch {
	case !readOnly && !b.Writable:
		return nil, refuse("a job may mount %s only read-only", src)
	case b.Volume == "":
		return nil, refuse("a job may not mount %s: the machine has made no volume of %s", src, b.Path)
	case sub != "" && !how.subpaths:
		return nil, refuse("a job may mount what is below %s only with Docker 26 or later", b.Path)
	}
	if err := how.volume(b); err != nil {
		return nil, err
	}
	options := object{}
	options.set("NoCopy", true)
	if sub != "" {
		options.set("Subpath", sub)
		how.subpath = true
	}
	m := object{}
	m.set("Type", "volume")
	m.set("Source", b.Volume)
	m.set("Target", target)
	m.set("ReadOnly", readOnly)
	m.set("VolumeOptions", options)
	return m, nil
}

// cleanPath reports whether p is an absolute path as path.Clean leaves it.
func cleanPath(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p
}

// bindOptions checks the options of a bind mount.
func bindOptions(raw json.RawMessage) error {
	bo, err := fields("a mount's BindOptions", raw, "Propagation", "NonRecursive", "ReadOnlyForceRecursive")
	if err != nil {
		return err
	}
	prop, err := bo.str("Propagation")
	if err != nil || !slices.Contains([]string{"", "private", "rprivate"}, prop) {
		return refuse("a job may not mount with propagation %q", prop)
	}
	for _, name := range []string{"NonRecursive", "ReadOnlyForceRecursive"} {
		if _, err := bo.boolean(name); err != nil {
			return err
		}
	}
	return nil
}

func (p *Policy) devices(h object) error {
	raw, ok := h["Devices"]
	delete(h, "Devices")
	if !ok || nullOrNothing(raw) {
		return nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return refuse("HostConfig.Devices is not a list")
	}
	var out []object
	for _, item := range list {
		d, err := fields("a device", item, "PathOnHost", "PathInContainer", "CgroupPermissions")
		if err != nil {
			return err
		}
		host, err := d.str("PathOnHost")
		if err != nil || !slices.Contains(p.Devices, host) {
			return refuse("a job's container may not have device %q", host)
		}
		perms, err := d.str("CgroupPermissions")
		if err != nil || strings.Trim(perms, "rwm") != "" {
			return refuse("a job's container may not have device %s with %q", host, perms)
		}
		target, err := d.str("PathInContainer")
		if err != nil || (target != "" && !path.IsAbs(target)) {
			return refuse("a job's container may not have device %s at %q", host, target)
		}
		out = append(out, object{"PathOnHost": mustJSON(host), "PathInContainer": mustJSON(target), "CgroupPermissions": mustJSON(perms)})
	}
	if len(out) > 0 {
		h.set("Devices", out)
	}
	return nil
}

// gpuWords are what a request for GPUs may ask of them.
var gpuWords = []string{"gpu", "nvidia", "compute", "utility"}

func (p *Policy) deviceRequests(h object) error {
	raw, ok := h["DeviceRequests"]
	delete(h, "DeviceRequests")
	if !ok || nullOrNothing(raw) {
		return nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return refuse("HostConfig.DeviceRequests is not a list")
	}
	var out []object
	for _, item := range list {
		if !p.GPUs {
			return refuse("a job's container may not have the GPUs")
		}
		r, err := fields("a device request", item, "Driver", "Count", "DeviceIDs", "Capabilities")
		if err != nil {
			return err
		}
		driver, err := r.str("Driver")
		if err != nil || (driver != "" && driver != "nvidia") {
			return refuse("a job's container may not have devices of driver %q", driver)
		}
		count, err := r.num("Count")
		if err != nil {
			return err
		}
		ids, err := r.strs("DeviceIDs")
		if err != nil {
			return err
		}
		var caps [][]string
		if raw, ok := r["Capabilities"]; ok && !nullOrNothing(raw) {
			if err := json.Unmarshal(raw, &caps); err != nil {
				return refuse("a device request's Capabilities is not a list of lists of strings")
			}
		}
		for _, set := range caps {
			if !slices.Contains(set, "gpu") {
				return refuse("a job's container may ask only for GPUs")
			}
			for _, c := range set {
				if !slices.Contains(gpuWords, c) {
					return refuse("a job's container may not ask GPUs for %q", c)
				}
			}
		}
		req := object{"Driver": mustJSON(driver), "Count": mustJSON(count)}
		if len(ids) > 0 {
			req.set("DeviceIDs", ids)
		}
		if len(caps) > 0 {
			req.set("Capabilities", caps)
		}
		out = append(out, req)
	}
	if len(out) > 0 {
		h.set("DeviceRequests", out)
	}
	return nil
}

// exec checks the body of a request to run a command in a job's container.
func (p *Policy) exec(body []byte) ([]byte, error) {
	if err := uniqueKeys("the command", body); err != nil {
		return nil, err
	}
	e, err := fields("the command", body,
		"AttachStdin", "AttachStdout", "AttachStderr", "ConsoleSize", "DetachKeys", "Tty", "Env", "Cmd", "WorkingDir", "Privileged", "User")
	if err != nil {
		return nil, err
	}
	if b, err := e.boolean("Privileged"); err != nil || b {
		return nil, refuse("a command in a job's container may not be privileged")
	}
	if u, err := e.str("User"); err != nil || u != "" {
		return nil, refuse("a command in a job's container runs as the container's user")
	}
	env, err := e.strs("Env")
	if err != nil {
		return nil, err
	}
	if err := p.env(env); err != nil {
		return nil, err
	}
	delete(e, "Privileged")
	delete(e, "User")
	return json.Marshal(e)
}

// execStart checks the body of a request to start a command in a job's
// container. The command's streams go through the request's connection, so
// that the proxy sees the end of it: it may not be detached.
func execStart(body []byte) ([]byte, error) {
	if err := uniqueKeys("the start of the command", body); err != nil {
		return nil, err
	}
	s, err := fields("the start of the command", body, "Detach", "Tty", "ConsoleSize")
	if err != nil {
		return nil, err
	}
	if b, err := s.boolean("Detach"); err != nil || b {
		return nil, refuse("a command in a job's container is started attached")
	}
	delete(s, "Detach")
	return json.Marshal(s)
}
