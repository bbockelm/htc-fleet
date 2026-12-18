package agent

import (
	"crypto/mldsa"
	"slices"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

// knobbed is a release whose variables are knobs, with the layers the host
// writes.
func knobbed() *release.Release {
	def, start := "900", "$(START)"
	return &release.Release{
		Format: release.FormatConf, Name: "knobbed", Version: "1", Epoch: 1,
		Variables: map[string]release.Variable{
			"START":         {Type: release.TypeExpr, Default: &start},
			"StartIdleTime": {Type: "int", Default: &def},
		},
		Components: []release.Component{{
			Name: "ep", Image: image("ep-1"), Network: "bridge", ConfigDir: "/config",
			Files: []release.File{
				{Path: "condor.d/30-defaults.conf", Layer: release.LayerDefaults},
				{Path: "condor.d/40-profile.conf", Layer: release.LayerProfile},
				{Path: "condor.d/50-machine.conf", Layer: release.LayerMachine},
			},
		}},
	}
}

func TestPlanLayers(t *testing.T) {
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	e, err := release.Sign(knobbed(), key)
	if err != nil {
		t.Fatal(err)
	}
	keys := []*mldsa.PublicKey{key.PublicKey()}
	allow := &Policy{Images: []string{"reg.test/"}, HostNetwork: true, DockerSocket: true}
	profile := map[string]string{"START": "$(START) && (TARGET.WantDemo =?= true)", "StartIdleTime": "120"}
	machine := map[string]string{"StartIdleTime": "300"}
	d := &api.Desired{Release: e, Values: map[string]string{"START": profile["START"], "StartIdleTime": "300"},
		ProfileValues: profile, MachineValues: machine}
	p, err := makePlan(d, keys, allow, 0)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, f := range p.rel.Components[0].Files {
		texts = append(texts, f.Template)
	}
	want := []string{
		"# Written by htc-zygote: the release's defaults.\nSTART = $(START)\nStartIdleTime = 900\n",
		"# Written by htc-zygote: the values of the machine's profile.\nSTART = $(START) && (TARGET.WantDemo =?= true)\nStartIdleTime = 120\n",
		"# Written by htc-zygote: the machine's own values.\nStartIdleTime = 300\n",
	}
	if !slices.Equal(texts, want) {
		t.Errorf("files:\n%q\nwant\n%q", texts, want)
	}

	// The layers are part of what the plan is.
	same := *d
	same.ProfileValues = map[string]string{"START": profile["START"]}
	if planKey(&same) == planKey(d) {
		t.Error("the plan's key does not cover the layers")
	}

	// The layers must come to the values.
	for name, change := range map[string]func(*api.Desired){
		"machine value differs": func(d *api.Desired) { d.MachineValues = map[string]string{"StartIdleTime": "60"} },
		"value in no layer":     func(d *api.Desired) { d.Values = map[string]string{"START": "true", "StartIdleTime": "300"} },
		"layer with no value":   func(d *api.Desired) { d.ProfileValues = map[string]string{"START": "true", "Other": "1"} },
	} {
		bad := *d
		change(&bad)
		if _, err := makePlan(&bad, keys, allow, 0); err == nil || !strings.Contains(err.Error(), "cannot be filled in") {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A release of the first format has one map of values.
	e, err = release.Sign(sample("1"), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := makePlan(&api.Desired{Release: e, Values: map[string]string{"cores": "2"}}, keys, allow, 0); err != nil {
		t.Errorf("format 1: %v", err)
	}
	old := &api.Desired{Release: e, Values: map[string]string{"cores": "2"}, MachineValues: map[string]string{"cores": "2"}}
	if _, err := makePlan(old, keys, allow, 0); err == nil {
		t.Error("format 1 took a machine layer")
	}
}

func TestReportsReleaseFormats(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		if got := w.fleet.Status().ReleaseFormats; !slices.Equal(got, []int{release.Format, release.FormatConf}) {
			t.Errorf("formats %v", got)
		}
	})
}
