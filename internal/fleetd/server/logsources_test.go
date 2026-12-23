package server

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetclient"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
)

// Staff read every source of a machine's logs. Its owner reads htc-zygote's
// and those of the components that see only the machine, as sent, and is
// refused HTCondor's, the cache's and any other, each way of reading them.
func TestLogSourcesByViewer(t *testing.T) {
	f, _ := newAppFleet(t)
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "mac")
	line := "StartLog: 12/22/26 10:00:01 slot1_1: Remote owner is alice@example.org at <10.0.0.5:9618>"
	all := []string{"agent", "cache", "condor", "ep", "guard", "other", "watch", "windows"}
	for _, source := range all {
		l := testhost.NewLog(source)
		l.Add(time.Now(), line)
		if err := l.Push(t.Context(), h); err != nil {
			t.Fatal(err)
		}
	}
	id := h.Token.HostID
	sessions := map[*browser]string{olive: f.connectApp(olive).Access, stan: f.connectApp(stan).Access}
	for _, p := range []*browser{olive, stan} {
		staff := p == stan
		want := all
		if !staff {
			want = []string{"agent", "guard", "watch", "windows"}
		}
		var page webMachineInfo
		p.get("/machines/"+id, &page)
		var listed []string
		for _, s := range page.Logs {
			listed = append(listed, s.Name)
		}
		if slices.Sort(listed); !slices.Equal(listed, want) {
			t.Errorf("staff %t: the machine's page lists %v, want %v", staff, listed, want)
		}
		r := f.reader(p)
		var logs mcpLogsOut
		if e := call(t, f.mcpSession(sessions[p]), "machine_logs", map[string]any{"id": id, "source": "agent"}, &logs); e != "" {
			t.Fatal(e)
		}
		if slices.Sort(logs.Sources); !slices.Equal(logs.Sources, want) {
			t.Errorf("staff %t: MCP lists %v, want %v", staff, logs.Sources, want)
		}
		for _, source := range all {
			may := slices.Contains(want, source)
			q := url.Values{"source": {source}}
			status, text := p.request("GET", webPrefix+logsPath(h, q), nil)
			if may && (status != http.StatusOK || !strings.Contains(text, "Remote owner is alice@example.org")) ||
				!may && (status != http.StatusForbidden || strings.Contains(text, "alice")) {
				t.Errorf("staff %t, %s, the page: %d %s", staff, source, status, text)
			}
			status, text = p.request("GET", webPrefix+"/machines/"+id+"/logs/download?source="+source, nil)
			if may != (status == http.StatusOK && strings.Contains(text, "alice")) || !may && status != http.StatusForbidden {
				t.Errorf("staff %t, %s, the page's download: %d %s", staff, source, status, text)
			}
			lp, err := r.Logs(t.Context(), id, fleetclient.LogQuery{Source: source})
			if may != (err == nil && len(lp.Lines) == 1 && lp.Lines[0].Text == line) {
				t.Errorf("staff %t, %s, the API: %+v %v", staff, source, lp, err)
			}
			var out strings.Builder
			err = r.Download(t.Context(), id, fleetclient.LogQuery{Source: source}, &out)
			if may != (err == nil && strings.Contains(out.String(), line)) {
				t.Errorf("staff %t, %s, the API's download: %q %v", staff, source, out.String(), err)
			}
			logs = mcpLogsOut{}
			e := call(t, f.mcpSession(sessions[p]), "machine_logs", map[string]any{"id": id, "source": source}, &logs)
			if may != (e == "" && len(logs.Lines) == 1 && logs.Lines[0].Text == line) || !may && e != staffOnlyLogs {
				t.Errorf("staff %t, %s, MCP: %q %+v", staff, source, e, logs.Lines)
			}
		}
	}
}
