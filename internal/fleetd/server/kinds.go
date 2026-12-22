package server

import (
	"strings"

	"github.com/bbockelm/htc-fleet/release"
)

// What a setting's value means, beyond its type, so that the page can offer
// a fitting field. Only the variables of a release whose variables are
// HTCondor knobs have one.
const (
	kindDuration  = "duration"  // int: seconds
	kindMegabytes = "megabytes" // int: MB as HTCondor counts them, of 1024 * 1024 bytes
	kindNetworks  = "networks"  // string: IPv4 or IPv6 networks, separated by commas
	kindPool      = "pool"      // string: a central manager, host[:port]
	kindBroker    = "broker"    // string: a broker's wss:// address
	kindHours     = "hours"     // string: hours of the week, as internal/lending reads them
)

// knobKinds are the kinds of the knobs that releases are known to declare:
// HTCondor's own, and those of chtc-spark. The release format has no field
// for this, and hosts refuse a release with a field that they do not know.
var knobKinds = map[string]struct {
	kind, typ string
}{
	"CONDOR_HOST":           {kindPool, "string"},
	"CCB_OUTBOUND_NEXT_HOP": {kindBroker, "string"},
	"RESERVED_MEMORY":       {kindMegabytes, "int"},
	"RESERVED_DISK":         {kindMegabytes, "int"},

	"STARTIDLETIME":             {kindDuration, "int"},
	"DRAINRETIREMENT":           {kindDuration, "int"},
	"STARTFREEMEMORY":           {kindMegabytes, "int"},
	"EVICTFREEMEMORY":           {kindMegabytes, "int"},
	"HURRYFREEMEMORY":           {kindMegabytes, "int"},
	"KILLFREEMEMORY":            {kindMegabytes, "int"},
	"HTC_EP_PELICAN_CACHE_SIZE": {kindMegabytes, "int"},
	"HTC_EP_ALLOWED_NETWORKS":   {kindNetworks, "string"},
	"HTC_EP_BLOCKED_NETWORKS":   {kindNetworks, "string"},
	"HTC_EP_LENDING_HOURS":      {kindHours, "string"},
}

// knobKind is the kind of a release's variable, or "" if it has none or
// its type is not the one that the kind needs.
func knobKind(format int, name string, v release.Variable) string {
	k, ok := knobKinds[strings.ToUpper(name)]
	if format != release.FormatConf || !ok || k.typ != v.Type {
		return ""
	}
	return k.kind
}
