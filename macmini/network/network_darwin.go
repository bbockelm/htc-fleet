//go:build darwin

// Package network says whether this Mac's network is metered.
package network

/*
#cgo LDFLAGS: -framework Network
#include <Network/Network.h>
#include <dispatch/dispatch.h>
#include <stdatomic.h>

// path_cost is -1 until the first path is seen, then 1 if it is expensive or
// constrained and 0 if not.
static _Atomic int path_cost = -1;

static void watch_path(void) {
	nw_path_monitor_t m = nw_path_monitor_create();
	nw_path_monitor_set_queue(m, dispatch_get_global_queue(QOS_CLASS_UTILITY, 0));
	nw_path_monitor_set_update_handler(m, ^(nw_path_t path) {
		atomic_store(&path_cost, nw_path_is_expensive(path) || nw_path_is_constrained(path));
	});
	nw_path_monitor_start(m);
}

static int path_metered(void) { return atomic_load(&path_cost); }
*/
import "C"

import (
	"sync"
	"time"
)

var start sync.Once

// Metered says whether the network is metered: macOS counts the path as
// expensive, as over a phone's hotspot or a cellular modem, or as
// constrained, by Low Data Mode. Until macOS has said, which it does at
// once, it is not.
func Metered() bool {
	start.Do(func() {
		C.watch_path()
		for range 100 {
			if C.path_metered() >= 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return C.path_metered() > 0
}

// seen says whether macOS has said anything of the path yet.
func seen() bool { return C.path_metered() >= 0 }
