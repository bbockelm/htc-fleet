package dockerproxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// sentCreate is the last create that Docker got.
func (r *rig) sentCreate() (image string, env []string, labels map[string]string) {
	r.t.Helper()
	var sent struct {
		Image  string
		Env    []string
		Labels map[string]string
	}
	if err := json.Unmarshal(r.lastForwarded().Body, &sent); err != nil {
		r.t.Fatal(err)
	}
	return sent.Image, sent.Env, sent.Labels
}

// The image of a job's container is looked at before the container is
// made, as Docker gives the container its labels and environment, and goes
// on by the ID that was looked at.
func TestImagesAreLookedAt(t *testing.T) {
	r := newRig(t)
	add := func(name string, img fakeImage) {
		img.ID, img.RepoTags = fmt.Sprintf("sha256:%064x", 100+len(r.d.images)), []string{name}
		r.d.mu.Lock()
		r.d.images = append(r.d.images, img)
		r.d.mu.Unlock()
	}
	add("chtc-job/component:1", fakeImage{Labels: map[string]string{"org.htcondor.zygote.component": "ep", "org.htcondor.zygote.meta": "{}"}})
	add("chtc-job/case:1", fakeImage{Labels: map[string]string{"Org.HTCondor.Zygote.Jobs": "{}"}})
	add("chtc-job/own-label:1", fakeImage{Labels: map[string]string{"test.job": "true"}})
	add("chtc-job/other-label:1", fakeImage{Labels: map[string]string{"Other.Job": "yes"}})
	add("chtc-job/mig:1", fakeImage{Env: []string{"NVIDIA_MIG_CONFIG_DEVICES=all"}})
	add("chtc-job/cuda:12", fakeImage{Env: []string{"NVIDIA_VISIBLE_DEVICES=all", "NVIDIA_DRIVER_CAPABILITIES=all",
		"NVIDIA_REQUIRE_CUDA=cuda>=12.0", "NVIDIA_PRODUCT_NAME=CUDA", "PATH=/usr/bin"}, Labels: map[string]string{"maintainer": "x"}})
	for image, why := range map[string]string{
		"chtc-job/component:1":   "label",
		"chtc-job/case:1":        "label",
		"chtc-job/own-label:1":   "label",
		"chtc-job/other-label:1": "label",
		"chtc-job/mig:1":         "NVIDIA_MIG_CONFIG_DEVICES",
	} {
		body := r.starter()
		body["Image"] = image
		before := len(r.forwarded())
		if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusForbidden || !strings.Contains(got.body, why) {
			t.Errorf("%s: %d %s", image, got.status, got.body)
		}
		if len(r.forwarded()) != before {
			t.Errorf("%s reached Docker", image)
		}
	}
	body := r.starter()
	body["Image"] = "chtc-job/missing:1"
	if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusNotFound || !strings.Contains(got.body, "No such image") {
		t.Errorf("a missing image: %d %s", got.status, got.body)
	}

	body = r.starter()
	body["Image"] = "chtc-job/cuda:12"
	body["Env"] = []string{"A=1"}
	if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusCreated {
		t.Fatalf("cuda: %d %s", got.status, got.body)
	}
	image, env, _ := r.sentCreate()
	if image != r.d.images[len(r.d.images)-1].ID {
		t.Errorf("image %s", image)
	}
	// The policy gives GPUs: which, the image may say.
	if !slices.Equal(env, []string{"A=1", "NVIDIA_DRIVER_CAPABILITIES=compute,utility"}) {
		t.Errorf("env %v", env)
	}
	r.change(func(p *Policy) { p.GPUs, p.Env = false, nil })
	if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusCreated {
		t.Fatalf("cuda: %d %s", got.status, got.body)
	}
	if _, env, _ := r.sentCreate(); !slices.Equal(env, []string{"A=1", "NVIDIA_VISIBLE_DEVICES=void", "NVIDIA_DRIVER_CAPABILITIES=compute,utility"}) {
		t.Errorf("env without GPUs %v", env)
	}
}

// A job's container may not be named as a component, or its container, and
// may not have the label of another component's jobs.
func TestNamesAndLabelsOfComponents(t *testing.T) {
	r := newRig(t)
	for _, name := range []string{"htc-ep", "htc-anything", "HTC-x", "/htc-x", "ep", "vpn", "VPN", "/htc-vpn"} {
		if got := r.do("POST", api+"/containers/create?name="+name, r.starter()); got.status != http.StatusForbidden {
			t.Errorf("named %s: %d %s", name, got.status, got.body)
		}
	}
	for _, label := range []string{"other.job", "Other.Job", "TEST.JOB"} {
		body := r.starter()
		body["Labels"] = map[string]string{label: "yes"}
		if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusForbidden || !strings.Contains(got.body, "label") {
			t.Errorf("label %s: %d %s", label, got.status, got.body)
		}
	}
	body := r.starter()
	body["Labels"] = map[string]string{"test.job": "false"}
	if got := r.do("POST", api+"/containers/create?name=HTCJob1_0_slot1_1_PID9", body); got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if _, _, labels := r.sentCreate(); labels["test.job"] != "true" {
		t.Errorf("labels %v", labels)
	}
}

// The cgroup that a job's container may ask for is as Docker's cgroup
// driver names one, as Docker says.
func TestCgroupParentFollowsTheDriver(t *testing.T) {
	for _, c := range []struct {
		asked   string
		systemd bool
		ok      bool
	}{
		{"htc-jobs.slice", true, true},
		{"htc.slice", true, true},
		{"/htc.slice/jobs", true, false},
		{"htc-jobs.slice", false, false},
		{"htc.slice", false, false},
		{"/htc.slice", false, true},
		{"/htc.slice/jobs", false, true},
		{"/htc.slice/../system.slice", false, false},
		{"system.slice", true, false},
	} {
		if _, err := cgroupParent(c.asked, c.systemd); (err == nil) != c.ok {
			t.Errorf("%q with systemd %t: %v", c.asked, c.systemd, err)
		}
	}
	r := newRig(t)
	r.d.mu.Lock()
	r.d.driver = "cgroupfs"
	r.d.mu.Unlock()
	if got := r.do("POST", api+"/containers/create", r.starter()); got.status != http.StatusForbidden || !strings.Contains(got.body, "cgroup") {
		t.Errorf("a slice with cgroupfs: %d %s", got.status, got.body)
	}
	r.d.mu.Lock()
	r.d.driver = "systemd"
	r.d.mu.Unlock()
	r.m.driverMu.Lock()
	r.m.driverAt = time.Time{}
	r.m.driverMu.Unlock()
	if got := r.do("POST", api+"/containers/create", r.starter()); got.status != http.StatusCreated {
		t.Errorf("a slice with systemd: %d %s", got.status, got.body)
	}
}

// Docker's info has only what the docker command and HTCondor use, and a
// job's network shows only the containers of jobs.
func TestInfoAndNetworksShowLittle(t *testing.T) {
	r := newRig(t)
	job := r.d.add("job", true)
	other := r.d.add("htc-vpn", false)
	var info map[string]any
	if err := json.Unmarshal([]byte(r.do("GET", api+"/info", nil).body), &info); err != nil {
		t.Fatal(err)
	}
	if info["CgroupDriver"] != "systemd" || info["ServerVersion"] != "27.0.0" || len(info) != 2 {
		t.Errorf("info %v", info)
	}
	got := r.do("GET", api+"/networks/jobs", nil)
	if got.status != http.StatusOK || !strings.Contains(got.body, job.ID) || strings.Contains(got.body, other.ID) {
		t.Errorf("network %d %s", got.status, got.body)
	}
}

// A container whose image has a VOLUME starts with the volume that Docker
// made for it, and with no other.
func TestImageVolumesStart(t *testing.T) {
	r := newRig(t)
	img := fakeImage{ID: "sha256:" + strings.Repeat("9", 64), RepoTags: []string{"chtc-job/vol:1"}, Volumes: map[string]struct{}{"/data": {}}}
	r.d.mu.Lock()
	r.d.images = append(r.d.images, img)
	r.d.mu.Unlock()
	anonymous := strings.Repeat("e", 64)
	for name, c := range map[string]struct {
		mount map[string]any
		ok    bool
	}{
		"Docker's own":     {map[string]any{"Type": "volume", "Name": anonymous, "Destination": "/data", "Driver": "local"}, true},
		"elsewhere":        {map[string]any{"Type": "volume", "Name": anonymous, "Destination": "/etc", "Driver": "local"}, false},
		"a named volume":   {map[string]any{"Type": "volume", "Name": "data", "Destination": "/data", "Driver": "local"}, false},
		"another driver":   {map[string]any{"Type": "volume", "Name": anonymous, "Destination": "/data", "Driver": "nfs"}, false},
		"a tmpfs":          {map[string]any{"Type": "tmpfs", "Destination": "/data"}, false},
		"a bind over that": {map[string]any{"Type": "bind", "Source": "/", "Destination": "/data", "RW": true}, false},
	} {
		r.d.mu.Lock()
		b := r.d.addLocked(strings.ReplaceAll(name, " ", "_"), true, nil)
		b.Image, b.Mounts = img.ID, []map[string]any{c.mount}
		r.d.mu.Unlock()
		got := r.do("POST", api+"/containers/"+b.ID+"/start", nil)
		if (got.status == http.StatusNoContent) != c.ok {
			t.Errorf("%s: %d %s", name, got.status, got.body)
		}
	}
}
