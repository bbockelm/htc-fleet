package dockerproxy

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// createWith is a create request of the starter's, with host added to its
// HostConfig and network as its NetworkingConfig, as JSON written out so that
// names may come twice.
func createWith(host, network string) string {
	return `{"Image":"chtc-job/ubuntu:24.04","User":"1900000001:1900000001","HostConfig":{"NetworkMode":"jobs","PidsLimit":100` +
		host + `},"NetworkingConfig":` + network + `}`
}

// A name that comes twice in an object, at any depth and in any case, is
// refused: Docker would take the last, and add the entries of an object that
// comes twice to those of the first.
func TestNamesTwiceAreRefused(t *testing.T) {
	r := newRig(t)
	dir := filepath.Join(r.execute, "dir_1")
	for name, c := range map[string]struct{ host, network string }{
		"another network":    {"", `{"EndpointsConfig":{"owners":{}},"EndpointsConfig":{}}`},
		"an address":         {"", `{"EndpointsConfig":{"jobs":{"IPAMConfig":{"IPv4Address":"10.77.0.9"},"IPAMConfig":{}}}}`},
		"driver options":     {"", `{"EndpointsConfig":{"jobs":{"DriverOpts":{"x":"y"},"DriverOpts":{}}}}`},
		"endpoint in case":   {"", `{"EndpointsConfig":{"jobs":{},"JOBS":{}}}`},
		"propagation":        {`,"Mounts":[{"Type":"bind","Source":"` + dir + `","Target":"/x","BindOptions":{"Propagation":"rshared"},"BindOptions":{}}]`, `{}`},
		"log options":        {`,"LogConfig":{"Type":"json-file","Config":{"labels-regex":".*"},"Config":{}}`, `{}`},
		"device options":     {`,"DeviceRequests":[{"Driver":"nvidia","Count":-1,"Options":{"x":"y"},"Options":{}}]`, `{}`},
		"in another case":    {`,"privileged":false,"PRIVILEGED":true`, `{}`},
		"by Unicode folding": {`,"SecurityOpt":[],"ſecurityOpt":["seccomp=unconfined"]`, `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(r.forwarded())
			got := r.do("POST", api+"/containers/create", createWith(c.host, c.network))
			if got.status != http.StatusForbidden || !strings.Contains(got.body, "twice") {
				t.Fatalf("%d %s", got.status, got.body)
			}
			if len(r.forwarded()) != before {
				t.Fatal("it reached Docker")
			}
		})
	}
	for _, body := range []string{createWith("", "{}") + `{"HostConfig":{"Privileged":true}}`, `{"Image":"x"`, strings.Repeat("[", 100) + strings.Repeat("]", 100)} {
		if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusForbidden {
			t.Errorf("%.40s: %d %s", body, got.status, got.body)
		}
	}
}

// What goes on to Docker is made from what was checked: only the fields that
// are known, each once, and the one network.
func TestNestedObjectsAreRebuilt(t *testing.T) {
	r := newRig(t)
	dir := filepath.Join(r.execute, "dir_1")
	got := r.do("POST", api+"/containers/create", createWith(
		`,"Mounts":[{"Type":"bind","Source":"`+dir+`","Target":"/x","ReadOnly":true,"BindOptions":{"Propagation":"rprivate","NonRecursive":false},"VolumeOptions":{}}]`+
			`,"LogConfig":{"Type":"local","Config":{"max-size":"1m"}},"RestartPolicy":{"Name":"no","MaximumRetryCount":0}`+
			`,"DeviceRequests":[{"Driver":"nvidia","Count":-1,"Capabilities":[["gpu"]],"Options":{}}]`+
			`,"Devices":[{"PathOnHost":"/dev/fuse","PathInContainer":"/dev/fuse","CgroupPermissions":"rwm"}]`,
		`{"EndpointsConfig":{"jobs":{"IPAMConfig":null,"Aliases":[],"DriverOpts":{}}}}`))
	if got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	var sent struct {
		HostConfig       map[string]json.RawMessage
		NetworkingConfig json.RawMessage
	}
	if err := json.Unmarshal(r.lastForwarded().Body, &sent); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"Mounts":         `[{"ReadOnly":true,"Source":"` + r.policy.Binds[0].Volume + `","Target":"/x","Type":"volume","VolumeOptions":{"NoCopy":true,"Subpath":"dir_1"}}]`,
		"LogConfig":      `{"Config":{"max-size":"1m"},"Type":"local"}`,
		"DeviceRequests": `[{"Capabilities":[["gpu"]],"Count":-1,"Driver":"nvidia"}]`,
		"Devices":        `[{"CgroupPermissions":"rwm","PathInContainer":"/dev/fuse","PathOnHost":"/dev/fuse"}]`,
	} {
		if string(sent.HostConfig[k]) != want {
			t.Errorf("%s = %s, want %s", k, sent.HostConfig[k], want)
		}
	}
	if _, ok := sent.HostConfig["RestartPolicy"]; ok {
		t.Errorf("RestartPolicy = %s", sent.HostConfig["RestartPolicy"])
	}
	if string(sent.NetworkingConfig) != `{"EndpointsConfig":{"jobs":{}}}` {
		t.Errorf("NetworkingConfig = %s", sent.NetworkingConfig)
	}
}
