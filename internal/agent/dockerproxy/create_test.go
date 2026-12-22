package dockerproxy

import (
	"encoding/json"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// starter is what the starter, through the docker wrapper, asks for: the
// request that the docker command makes of it.
func (r *rig) starter() map[string]any {
	sandbox := filepath.Join(r.execute, "dir_1", "scratch")
	return map[string]any{
		"Image": "chtc-job/ubuntu:24.04", "User": "1900000001:1900000001", "Hostname": "slot1",
		"Env": []string{"A=1", "NVIDIA_DRIVER_CAPABILITIES=compute,utility"}, "Cmd": []string{"./run"},
		"WorkingDir": sandbox, "Entrypoint": nil, "ExposedPorts": map[string]any{}, "Volumes": nil,
		"Labels": map[string]string{"org.htcondorproject": "True", "test.job": "true"},
		"HostConfig": map[string]any{
			"Binds":         []string{sandbox + ":" + sandbox},
			"NetworkMode":   "jobs",
			"CapDrop":       []string{"ALL"},
			"SecurityOpt":   []string{"no-new-privileges"},
			"Init":          true,
			"LogConfig":     map[string]any{"Type": "none", "Config": map[string]string{}},
			"RestartPolicy": map[string]any{"Name": "no", "MaximumRetryCount": 0},
			"IpcMode":       "private",
			"PidsLimit":     8192,
			"ShmSize":       8 << 30,
			"OomScoreAdj":   1000,
			"Memory":        1 << 30, "MemorySwap": 1 << 30, "CpuShares": 100,
			"CgroupParent": "htc-jobs.slice",
			"Mounts":       []map[string]any{{"Type": "bind", "Source": r.cache, "Target": r.cache, "ReadOnly": true}},
			"Privileged":   false, "PidMode": "", "UTSMode": "", "UsernsMode": "", "PortBindings": map[string]any{},
			"Dns": []string{}, "DnsOptions": []string{}, "ExtraHosts": nil, "Sysctls": nil, "MaskedPaths": nil,
			"ReadonlyPaths": nil, "BlkioWeight": 0, "Ulimits": []any{}, "DeviceRequests": nil, "Devices": []any{},
			"ConsoleSize": []int{0, 0}, "Runtime": "", "Isolation": "",
		},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{"jobs": map[string]any{"IPAMConfig": nil, "Aliases": nil}}},
	}
}

func host(body map[string]any) map[string]any { return body["HostConfig"].(map[string]any) }

func TestTheStartersContainerIsMade(t *testing.T) {
	r := newRig(t)
	got := r.do("POST", api+"/containers/create?name=HTCJob1_0_slot1_1_PID9", r.starter())
	if got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	var sent struct {
		Labels     map[string]string
		HostConfig map[string]json.RawMessage
	}
	last := r.lastForwarded()
	if err := json.Unmarshal(last.Body, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Labels["test.job"] != "true" || sent.Labels["org.htcondorproject"] != "True" {
		t.Errorf("labels %v", sent.Labels)
	}
	for k, want := range map[string]string{
		"CapDrop": `["ALL"]`, "SecurityOpt": `["no-new-privileges"]`, "CgroupParent": `"htc-jobs.slice"`, "NetworkMode": `"jobs"`,
	} {
		if string(sent.HostConfig[k]) != want {
			t.Errorf("%s = %s, want %s", k, sent.HostConfig[k], want)
		}
	}
	// Fields with nothing in them are left out, for Docker's defaults.
	for _, k := range []string{"Sysctls", "MaskedPaths", "PortBindings", "Ulimits", "Privileged"} {
		if _, ok := sent.HostConfig[k]; ok {
			t.Errorf("%s was passed on", k)
		}
	}
	if !strings.Contains(last.Query, "name=HTCJob1_0_slot1_1_PID9") {
		t.Errorf("query %s", last.Query)
	}
}

func TestCreateRequests(t *testing.T) {
	r := newRig(t)
	sandbox := filepath.Join(r.execute, "dir_1", "scratch")
	profile := `{ "defaultAction" : "SCMP_ACT_ERRNO" }`
	type change func(body, h map[string]any)
	set := func(k string, v any) change { return func(_, h map[string]any) { h[k] = v } }
	top := func(k string, v any) change { return func(b, _ map[string]any) { b[k] = v } }
	for _, c := range []struct {
		name   string
		change change
		ok     bool
		why    string // in the refusal
	}{
		{"as the starter asks", func(map[string]any, map[string]any) {}, true, ""},
		{"privileged", set("Privileged", true), false, "Privileged"},
		{"privileged in lower case", func(_, h map[string]any) { delete(h, "Privileged"); h["privileged"] = true }, false, "Privileged"},
		{"privileged in lower case as well", set("privileged", true), false, "twice"},
		{"privileged twice", func(_, h map[string]any) { h["privileged"] = false; h["PRIVILEGED"] = true }, false, "twice"},
		{"host config in lower case", func(b, h map[string]any) { delete(b, "HostConfig"); h["Privileged"] = true; b["hostconfig"] = h }, false, "Privileged"},
		{"host PID", set("PidMode", "host"), false, "PidMode"},
		{"another container's PID", set("PidMode", "container:x"), false, "PidMode"},
		{"host IPC", set("IpcMode", "host"), false, "IpcMode"},
		{"host UTS", set("UTSMode", "host"), false, "UTSMode"},
		{"host user namespace", set("UsernsMode", "host"), false, "UsernsMode"},
		{"host cgroup namespace", set("CgroupnsMode", "host"), false, "CgroupnsMode"},
		{"host network", set("NetworkMode", "host"), false, "network"},
		{"default bridge", set("NetworkMode", "bridge"), false, "network"},
		{"no network named", set("NetworkMode", ""), false, "network"},
		{"another container's network", set("NetworkMode", "container:x"), false, "network"},
		{"another network as well", top("NetworkingConfig", map[string]any{"EndpointsConfig": map[string]any{"owners": map[string]any{}}}), false, "network"},
		{"an address on the network", top("NetworkingConfig", map[string]any{"EndpointsConfig": map[string]any{"jobs": map[string]any{"IPAddress": "10.0.0.9"}}}), false, "network"},
		{"no network", func(b, h map[string]any) {
			h["NetworkMode"] = "none"
			b["NetworkingConfig"] = map[string]any{"EndpointsConfig": map[string]any{"none": map[string]any{"IPAMConfig": nil, "Aliases": nil}}}
		}, true, ""},
		{"the VPN's name server", set("Dns", []string{"10.77.0.1"}), true, ""},
		{"another name server", set("Dns", []string{"192.168.1.1"}), false, "name server"},
		{"a bind of the sandbox read-only", set("Binds", []string{sandbox + ":/s:ro"}), true, ""},
		{"a bind outside", set("Binds", []string{"/etc:/etc"}), false, "may not mount /etc"},
		{"a bind of the root", set("Binds", []string{"/:/host"}), false, "may not mount /"},
		{"a bind with ..", set("Binds", []string{r.execute + "/../../etc:/e"}), false, "clean"},
		{"a bind with a slash at its end", set("Binds", []string{sandbox + "/:/s"}), false, "clean"},
		{"a bind beside the sandboxes", set("Binds", []string{r.execute + "x/y:/x"}), false, "may not mount"},
		// Docker opens what is below a bind with no link followed, and
		// refuses what is not there, as it starts the container.
		{"a bind through a link", set("Binds", []string{filepath.Join(r.execute, "dir_1", "link") + ":/x"}), true, ""},
		{"a bind of what is missing", set("Binds", []string{filepath.Join(r.execute, "dir_9") + ":/x"}), true, ""},
		{"a bind of all the sandboxes", set("Binds", []string{r.execute + ":/x"}), true, ""},
		{"a named volume", set("Binds", []string{"data:/data"}), false, "clean absolute"},
		{"the volume of a bind by name", set("Binds", []string{r.policy.Binds[0].Volume + ":/x"}), false, "clean absolute"},
		{"the volume of a bind by name, within it", set("Binds", []string{r.policy.Binds[0].Volume + "/dir_1:/x"}), false, "clean absolute"},
		{"a bind with no target", set("Binds", []string{sandbox}), false, "may not mount"},
		{"a bind to a relative target", set("Binds", []string{sandbox + ":s"}), false, "may not mount at"},
		{"a bind to a target with a slash at its end", set("Binds", []string{sandbox + ":/s/"}), false, "may not mount at"},
		{"a bind to a target with ..", set("Binds", []string{sandbox + ":/a/../s"}), false, "may not mount at"},
		{"a bind to a target with .", set("Binds", []string{sandbox + ":/s/."}), false, "may not mount at"},
		{"a mount at a target not clean", set("Mounts", []map[string]any{{"Type": "bind", "Source": r.cache, "Target": "//c", "ReadOnly": true}}), false, "may not mount at"},
		{"a mount at a relative target", set("Mounts", []map[string]any{{"Type": "bind", "Source": r.cache, "Target": "c", "ReadOnly": true}}), false, "may not mount at"},
		{"a bind shared", set("Binds", []string{sandbox + ":/s:rshared"}), false, "option"},
		{"a bind relabelled", set("Binds", []string{sandbox + ":/s:z"}), false, "option"},
		{"the cache writable", set("Binds", []string{r.cache + ":/c"}), false, "read-only"},
		{"a mount outside", set("Mounts", []map[string]any{{"Type": "bind", "Source": "/var/run/docker.sock", "Target": "/d"}}), false, "may not mount"},
		{"a mount of the cache writable", set("Mounts", []map[string]any{{"Type": "bind", "Source": r.cache, "Target": "/c"}}), false, "read-only"},
		{"a mount through a link", set("Mounts", []map[string]any{{"Type": "bind", "Source": filepath.Join(r.execute, "dir_1", "link"), "Target": "/x", "ReadOnly": true}}), true, ""},
		{"a mount of the cache with options", set("Mounts", []map[string]any{{"Type": "bind", "Source": r.cache, "Target": "/c", "ReadOnly": true,
			"BindOptions": map[string]any{"Propagation": "rprivate", "NonRecursive": true, "ReadOnlyForceRecursive": true}}}), true, ""},
		{"a volume mount", set("Mounts", []map[string]any{{"Type": "volume", "Source": "data", "Target": "/d"}}), false, "type"},
		{"a mount of the volume of a bind", set("Mounts", []map[string]any{{"Type": "volume", "Source": r.policy.Binds[0].Volume, "Target": "/d"}}), false, "type"},
		{"a mount of a path within the volume of a bind", set("Mounts", []map[string]any{{"Type": "volume", "Source": r.policy.Binds[0].Volume, "Target": "/d",
			"VolumeOptions": map[string]any{"Subpath": "dir_1"}}}), false, "VolumeOptions"},
		{"a bind mount with volume options", set("Mounts", []map[string]any{{"Type": "bind", "Source": sandbox, "Target": "/s",
			"VolumeOptions": map[string]any{"DriverConfig": map[string]any{"Name": "local"}}}}), false, "VolumeOptions"},
		{"a volume driver", set("VolumeDriver", "local"), false, "VolumeDriver"},
		{"a tmpfs mount", set("Mounts", []map[string]any{{"Type": "tmpfs", "Target": "/d"}}), false, "type"},
		{"a mount shared", set("Mounts", []map[string]any{{"Type": "bind", "Source": sandbox, "Target": "/s", "BindOptions": map[string]any{"Propagation": "rshared"}}}), false, "propagation"},
		{"a mount that makes its source", set("Mounts", []map[string]any{{"Type": "bind", "Source": sandbox, "Target": "/s", "BindOptions": map[string]any{"CreateMountpoint": true}}}), false, "CreateMountpoint"},
		{"tmpfs", set("Tmpfs", map[string]string{"/t": ""}), false, "Tmpfs"},
		{"a device allowed", set("Devices", []map[string]any{{"PathOnHost": "/dev/fuse", "PathInContainer": "/dev/fuse", "CgroupPermissions": "rwm"}}), true, ""},
		{"another device", set("Devices", []map[string]any{{"PathOnHost": "/dev/sda", "PathInContainer": "/dev/sda", "CgroupPermissions": "rwm"}}), false, "device"},
		{"device rules", set("DeviceCgroupRules", []string{"c *:* rwm"}), false, "DeviceCgroupRules"},
		{"the GPUs", set("DeviceRequests", []map[string]any{{"Driver": "", "Count": -1, "Capabilities": [][]string{{"gpu"}}, "Options": map[string]string{}}}), true, ""},
		{"GPUs with options", set("DeviceRequests", []map[string]any{{"Count": -1, "Capabilities": [][]string{{"gpu"}}, "Options": map[string]string{"x": "y"}}}), false, "Options"},
		{"other devices by request", set("DeviceRequests", []map[string]any{{"Count": -1, "Capabilities": [][]string{{"tpu"}}}}), false, "only for GPUs"},
		{"a capability", set("CapAdd", []string{"SYS_ADMIN"}), false, "capability"},
		{"every capability", set("CapAdd", []string{"ALL"}), false, "capability"},
		{"no capabilities dropped", set("CapDrop", nil), true, ""},
		{"seccomp unconfined", set("SecurityOpt", []string{"seccomp=unconfined"}), false, "security option"},
		{"seccomp unconfined, old spelling", set("SecurityOpt", []string{"seccomp:unconfined"}), false, "security option"},
		{"another seccomp profile", set("SecurityOpt", []string{`seccomp={"defaultAction":"SCMP_ACT_ALLOW"}`}), false, "seccomp"},
		{"the release's seccomp profile", set("SecurityOpt", []string{"seccomp=" + profile}), true, ""},
		{"AppArmor unconfined", set("SecurityOpt", []string{"apparmor=unconfined"}), false, "security option"},
		{"the component's AppArmor profile", set("SecurityOpt", []string{"apparmor=htc-ep"}), true, ""},
		{"another AppArmor profile", set("SecurityOpt", []string{"apparmor=docker-default"}), false, "security option"},
		{"SELinux off", set("SecurityOpt", []string{"label=disable"}), false, "security option"},
		{"privileges gained", set("SecurityOpt", []string{"no-new-privileges=false"}), false, "security option"},
		{"writable cgroups", set("SecurityOpt", []string{"writable-cgroups=true"}), false, "security option"},
		{"system paths unmasked", set("MaskedPaths", []string{}), false, "MaskedPaths"},
		{"system paths writable", set("ReadonlyPaths", []string{}), false, "ReadonlyPaths"},
		{"sysctls", set("Sysctls", map[string]string{"net.ipv4.ip_forward": "1"}), false, "Sysctls"},
		{"ports on the host", set("PortBindings", map[string]any{"80/tcp": []map[string]string{{"HostPort": "80"}}}), false, "PortBindings"},
		{"all ports", set("PublishAllPorts", true), false, "PublishAllPorts"},
		{"annotations", set("Annotations", map[string]string{"x": "y"}), false, "Annotations"},
		{"another runtime", set("Runtime", "runc-unsafe"), false, "Runtime"},
		{"a field Docker may add some day", set("Futuristic", "x"), false, "Futuristic"},
		{"an empty unknown field", set("Futuristic", map[string]any{}), true, ""},
		{"an unknown map with a key", set("Futuristic", map[string]any{"a": ""}), false, "Futuristic"},
		{"links", set("Links", []string{"db:db"}), false, "Links"},
		{"volumes from another", set("VolumesFrom", []string{"db"}), false, "VolumesFrom"},
		{"extra hosts", set("ExtraHosts", []string{"a:1.2.3.4"}), false, "ExtraHosts"},
		{"ulimits", set("Ulimits", []map[string]any{{"Name": "nofile", "Soft": 1, "Hard": 2}}), false, "Ulimits"},
		{"restarted by Docker", set("RestartPolicy", map[string]any{"Name": "always"}), false, "restarted"},
		{"logs to the network", set("LogConfig", map[string]any{"Type": "syslog", "Config": map[string]string{"syslog-address": "tcp://10.0.0.1:514"}}), false, "log"},
		{"local logs", set("LogConfig", map[string]any{"Type": "local", "Config": map[string]string{"max-size": "10m"}}), true, ""},
		{"spared by the OOM killer", set("OomScoreAdj", -1000), false, "OomScoreAdj"},
		{"OOM killer off", set("OomKillDisable", true), false, "OomKillDisable"},
		{"no limit on processes", set("PidsLimit", 0), false, "processes"},
		{"a cgroup outside htc.slice", set("CgroupParent", "system.slice"), false, "htc.slice"},
		{"a cgroup path outside htc.slice", set("CgroupParent", "/htc.slice/../system.slice"), false, "htc.slice"},
		{"no cgroup named", set("CgroupParent", ""), true, ""},
		{"another image", top("Image", "ubuntu:24.04"), false, "image"},
		{"an image by ID", top("Image", "sha256:"+strings.Repeat("c", 64)), false, "image"},
		{"an image by a short ID", top("Image", "abc123"), false, "image"},
		{"an image of the job's user", top("Image", "htcondor.org/alice/ubuntu:24.04"), true, ""},
		{"an image like a job's elsewhere", top("Image", "ghcr.io/chtc-job/x:1"), false, "image"},
		{"the component's own image", top("Image", r.policy.OwnImage), true, ""},
		{"as root", top("User", "0:0"), false, "user"},
		{"by name", top("User", "slot1_1"), false, "user"},
		{"as the image says", top("User", ""), false, "user"},
		{"as the owner", top("User", "1000:1000"), false, "user"},
		{"in the group root", top("User", "1900000001:0"), false, "user"},
		{"NVIDIA devices by environment", top("Env", []string{"NVIDIA_VISIBLE_DEVICES=all"}), false, "NVIDIA_VISIBLE_DEVICES"},
		{"NVIDIA capabilities in lower case", top("Env", []string{"nvidia_driver_capabilities=all"}), false, "nvidia_driver_capabilities"},
		{"a reserved label", top("Labels", map[string]string{"org.htcondor.zygote.component": "ep"}), false, "label"},
		{"no labels", top("Labels", nil), true, ""},
		{"anonymous volumes", top("Volumes", map[string]any{"/data": map[string]any{}}), false, "Volumes"},
		{"a health check", top("Healthcheck", map[string]any{"Test": []string{"CMD", "x"}}), false, "Healthcheck"},
		{"a hostname with a slash", top("Hostname", "a/b"), false, "hostname"},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := r.starter()
			c.change(body, host(body))
			if c.name == "the release's seccomp profile" {
				sum, err := SeccompHash(profile)
				if err != nil {
					t.Fatal(err)
				}
				r.change(func(p *Policy) { p.Seccomp = sum })
			}
			before := len(r.forwarded())
			got := r.do("POST", api+"/containers/create", body)
			if c.ok {
				if got.status != http.StatusCreated {
					t.Fatalf("refused: %d %s", got.status, got.body)
				}
				return
			}
			if got.status != http.StatusForbidden || !strings.Contains(got.body, c.why) {
				t.Fatalf("got %d %s, want a refusal about %q", got.status, got.body, c.why)
			}
			if len(r.forwarded()) != before {
				t.Fatal("it reached Docker")
			}
		})
	}
}

// What a job may never have is added whatever the request says.
func TestCreateAddsWhatIsAlwaysThere(t *testing.T) {
	r := newRig(t)
	body := r.starter()
	delete(body, "Labels")
	h := host(body)
	delete(h, "CapDrop")
	delete(h, "SecurityOpt")
	delete(h, "CgroupParent")
	h["CapAdd"] = nil
	if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	var sent struct {
		Labels     map[string]string
		HostConfig struct {
			CapDrop, SecurityOpt []string
			CgroupParent         string
		}
	}
	if err := json.Unmarshal(r.lastForwarded().Body, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Labels["test.job"] != "true" || !slices.Equal(sent.HostConfig.CapDrop, []string{"ALL"}) ||
		!slices.Equal(sent.HostConfig.SecurityOpt, []string{"no-new-privileges"}) || sent.HostConfig.CgroupParent != "htc.slice" {
		t.Fatalf("sent %+v", sent)
	}
	r.d.mu.Lock()
	r.d.driver = "cgroupfs"
	r.d.mu.Unlock()
	r.m.factsMu.Lock()
	r.m.factsAt = time.Time{} // as when factsPeriod has passed
	r.m.factsMu.Unlock()
	if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if err := json.Unmarshal(r.lastForwarded().Body, &sent); err != nil || sent.HostConfig.CgroupParent != "/htc.slice" {
		t.Fatalf("cgroup %q, %v", sent.HostConfig.CgroupParent, err)
	}
}

// A policy without GPUs, seccomp, AppArmor or devices refuses them.
func TestNarrowerPolicy(t *testing.T) {
	r := newRig(t)
	r.change(func(p *Policy) { p.GPUs, p.Seccomp, p.AppArmor, p.Devices = false, "", "", nil })
	for name, opt := range map[string]any{
		"DeviceRequests": []map[string]any{{"Count": -1, "Capabilities": [][]string{{"gpu"}}}},
		"SecurityOpt":    []string{"apparmor=htc-ep"},
		"Devices":        []map[string]any{{"PathOnHost": "/dev/fuse", "CgroupPermissions": "rwm"}},
	} {
		body := r.starter()
		host(body)[name] = opt
		if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, got.status, got.body)
		}
	}
	body := r.starter()
	host(body)["SecurityOpt"] = []string{`seccomp={"defaultAction":"SCMP_ACT_ERRNO"}`}
	if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusForbidden {
		t.Errorf("seccomp: %d %s", got.status, got.body)
	}
}

// Before a container starts, what it was made with is looked at again.
func TestStartLooksAgain(t *testing.T) {
	r := newRig(t)
	for name, hc := range map[string]map[string]any{
		"privileged": {"NetworkMode": "jobs", "Privileged": true},
		"host PID":   {"NetworkMode": "jobs", "PidMode": "host"},
		"network":    {"NetworkMode": "host"},
		"capability": {"NetworkMode": "jobs", "CapAdd": []string{"SYS_ADMIN"}},
		"device":     {"NetworkMode": "jobs", "Devices": []map[string]string{{"PathOnHost": "/dev/sda"}}},
	} {
		r.d.mu.Lock()
		b := r.d.addLocked(name, true, maps.Clone(hc))
		r.d.mu.Unlock()
		if got := r.do("POST", api+"/containers/"+b.ID+"/start", nil); got.status != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, got.status, got.body)
		}
	}
}
