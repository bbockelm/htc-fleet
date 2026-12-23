package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMetered(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		owner := func(want string) func() bool {
			return func() bool {
				data, _ := os.ReadFile(filepath.Join(w.cfg.runDir, "host/owner"))
				return string(data) == want
			}
		}
		w.until("not metered", time.Second, owner("OwnerPaused = False\nNetworkMetered = False\n"))
		w.mu.Lock()
		w.metered = true
		w.mu.Unlock()
		w.until("metered", 2*meteredEvery, owner("OwnerPaused = False\nNetworkMetered = True\n"))
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("paused and metered", time.Second, owner("OwnerPaused = True\nNetworkMetered = True\n"))
		w.mu.Lock()
		w.metered, w.cost = true, errors.New("NetworkManager: no such name")
		w.mu.Unlock()
		w.until("unknown counts as not metered", 2*meteredEvery, owner("OwnerPaused = True\nNetworkMetered = False\n"))
		w.mu.Lock()
		logged := w.logged.String()
		w.mu.Unlock()
		if !strings.Contains(logged, "no such name") {
			t.Error("the failure was not logged")
		}
	})
}
