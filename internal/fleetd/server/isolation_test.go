package server

import (
	"encoding/json"
	"testing"

	"github.com/bbockelm/htc-fleet/release"
)

func TestIsolationView(t *testing.T) {
	if got := isolation(&release.Release{}); got != nil {
		t.Errorf("without isolation: %+v", got)
	}
	r := &release.Release{
		Networks: []release.Network{{Name: "htc-ep", Driver: "bridge", Options: map[string]string{"com.docker.network.bridge.name": "htc-ep0"}}},
		Isolation: &release.Isolation{
			Zones: []release.Zone{{Name: "ep", Network: "htc-ep", Reach: []release.Reach{
				{Resolvers: true},
				{Host: "cm.test", Pool: true, Ports: []string{"9618/tcp"}},
				{Host: "www.test", Ports: []string{"443/tcp"}},
				{Nets: "10.1.2.0/24,10.9.9.9"},
				{Nets: "192.168.1.0/24", Ports: []string{"443/tcp", "53/udp"}},
			}}},
			Block: &release.Block{Nets: "240.0.0.0/4,", Ports: []string{"25/tcp"}},
		},
	}
	data, err := json.Marshal(isolation(r))
	want := `{"zones":[{"name":"ep","network":"htc-ep","bridge":"htc-ep0","reaches":["the machine's DNS resolvers",` +
		`"the pool, cm.test on 9618/tcp, on the machine's own networks too","www.test on 443/tcp",` +
		`"10.1.2.0/24","10.9.9.9/32","192.168.1.0/24 on 443/tcp, 53/udp"]}],"blocks":["240.0.0.0/4","port 25/tcp anywhere"]}`
	if err != nil || string(data) != want {
		t.Errorf("got  %s\nwant %s", data, want)
	}
	r.Isolation = &release.Isolation{}
	if data, _ := json.Marshal(isolation(r)); string(data) != `{"zones":[],"blocks":[]}` {
		t.Errorf("empty: %s", data)
	}
}
