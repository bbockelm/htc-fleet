package server

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/parser"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/lending"
	"github.com/bbockelm/htc-fleet/release"
)

// An owner may only give the fleet as much as the profile does, or less: the
// profile's value of a knob below is a limit on the owner's. Staff may set
// anything. Like the kinds, the directions are kept here: hosts refuse a
// release with a field that they do not know.

// way is how values of a knob compare in what they give the fleet.
type way string

const (
	wayAtLeast  way = "at_least" // int: a higher value gives less
	wayAtMost   way = "at_most"  // int: a lower value gives less
	waySubset   way = "subset"   // networks that jobs may reach: fewer give less
	waySuperset way = "superset" // networks that jobs may not reach: more give less
	wayOrder    way = "order"    // one of a list, ordered from what gives least
	wayHours    way = "hours"    // hours of the week when the machine is lent: fewer give less
	// An expression that refers to itself: only $(NAME) && (conditions).
	wayAdds way = "adds"
	// Only the limit's value: a knob with a direction but not of the type
	// that its direction needs.
	wayExact way = "exact"
)

type giving struct {
	way   way
	order []string // wayOrder: from the value that gives least to the one that gives most
}

// knobGiving are the directions of the knobs that releases are known to
// declare. The others, such as CONDOR_HOST, CCB_OUTBOUND_NEXT_HOP and
// HTC_EP_DEFAULT_IMAGE, have none.
var knobGiving = map[string]giving{
	"START": {way: wayAdds},

	"STARTIDLETIME":   {way: wayAtLeast},
	"DRAINRETIREMENT": {way: wayAtMost},
	"RESERVED_MEMORY": {way: wayAtLeast},
	"RESERVED_DISK":   {way: wayAtLeast},
	"STARTFREEMEMORY": {way: wayAtLeast},
	"EVICTFREEMEMORY": {way: wayAtLeast},
	"HURRYFREEMEMORY": {way: wayAtLeast},
	"KILLFREEMEMORY":  {way: wayAtLeast},

	"HTC_EP_PELICAN_CACHE_SIZE": {way: wayAtMost}, // 0: no cache

	"HTC_EP_ALLOWED_NETWORKS": {way: waySubset},
	"HTC_EP_BLOCKED_NETWORKS": {way: waySuperset},
	// none: nothing; vpn: what the broker's exit allows, from its address;
	// nat: the internet, from the owner's address, over the owner's network.
	"HTC_EP_JOB_NETWORK": {way: wayOrder, order: []string{"none", "vpn", "nat"}},

	"HTC_EP_LENDING_HOURS": {way: wayHours}, // empty: every hour
}

// limit is what the profile allows of one knob.
type limit struct {
	giving
	name  string
	kind  string
	value string // the profile's value, or the release's default
	// fromProfile is unset if value is the release's default.
	fromProfile bool
	enum        []string
	// unset says that neither the profile nor the release gives the knob a
	// value, so that only staff may set it.
	unset bool
}

// limitOf is the limit on an owner's value of a release's variable, if it
// has one: in a release whose variables are knobs, a knob with a direction.
// Its value is the profile's or the release's; with neither, the limit is
// unset. A knob whose type does not fit its direction may only have the
// limit's value.
func (a *assignment) limitOf(name string) (*limit, bool) {
	if a.Profile == nil || a.Release == nil || a.Release.Format != release.FormatConf {
		return nil, false
	}
	v, ok := a.Release.Variables[name]
	if !ok {
		return nil, false
	}
	g, ok := knobGiving[strings.ToUpper(name)]
	if !ok {
		return nil, false
	}
	switch g.way {
	case wayAtLeast, wayAtMost:
		ok = v.Type == "int"
	case waySubset, waySuperset, wayHours:
		ok = v.Type == "string"
	case wayOrder:
		ok = v.Type == "string" || v.Type == "enum"
	case wayAdds:
		ok = v.Type == release.TypeExpr
	}
	if !ok {
		g = giving{way: wayExact}
	}
	l := &limit{giving: g, name: name, kind: knobKind(a.Release.Format, name, v), enum: v.Enum}
	if p, set := a.Profile.Values[name]; set {
		l.value, l.fromProfile = p, true
	} else if v.Default != nil {
		l.value = *v.Default
	} else {
		l.unset = true
	}
	return l, true
}

// within reports whether value gives the same as the limit or less. A value
// that cannot be compared must be the limit's.
func (l *limit) within(value string) bool {
	if l.unset {
		return false
	}
	if value == l.value {
		return true
	}
	switch l.way {
	case wayAdds:
		return addsConditions(l.name, value)
	case wayAtLeast, wayAtMost:
		v, err1 := strconv.ParseInt(value, 10, 64)
		edge, err2 := strconv.ParseInt(l.value, 10, 64)
		if err1 != nil || err2 != nil {
			return false
		}
		return l.way == wayAtLeast && v >= edge || l.way == wayAtMost && v <= edge
	case wayOrder:
		v, edge := slices.Index(l.order, value), slices.Index(l.order, l.value)
		return v >= 0 && edge >= 0 && v <= edge
	case waySubset, waySuperset:
		_, ok := l.outside(value)
		return ok
	case wayHours:
		v, err1 := lending.Parse(value)
		edge, err2 := lending.Parse(l.value)
		return err1 == nil && err2 == nil && v.Within(edge)
	}
	return false
}

// outside is, for a list of networks, a network that keeps value from being
// within the limit: one of value's that the limit's do not cover, or one of
// the limit's that value's do not cover. It is "" if value cannot be read.
func (l *limit) outside(value string) (string, bool) {
	nets, items, ok1 := parseNetList(value)
	edge, edgeItems, ok2 := parseNetList(l.value)
	if !ok1 || !ok2 {
		return "", false
	}
	inner, outer := nets, edge
	if l.way == waySuperset {
		inner, outer, items = edge, nets, edgeItems
	}
	for i, n := range inner {
		if !covered(n, outer) {
			return items[i], false
		}
	}
	return "", true
}

// tighter is the value in effect for an owner's value that is not within the
// limit: the limit's, or for networks, those that both allow or that either
// blocks, and for hours, those of both.
func (l *limit) tighter(value string) string {
	if l.way == wayHours {
		v, err1 := lending.Parse(value)
		edge, err2 := lending.Parse(l.value)
		if err1 != nil || err2 != nil {
			return l.value
		}
		return v.Intersect(edge).String()
	}
	nets, _, ok1 := parseNetList(value)
	edge, _, ok2 := parseNetList(l.value)
	if !ok1 || !ok2 {
		return l.value
	}
	var out []netip.Prefix
	switch l.way {
	case waySubset:
		for _, n := range nets {
			for _, m := range edge {
				switch {
				case m.Bits() <= n.Bits() && m.Contains(n.Addr()):
					out = append(out, n)
				case n.Bits() < m.Bits() && n.Contains(m.Addr()):
					out = append(out, m)
				}
			}
		}
	case waySuperset:
		out = append(out, nets...)
		for _, m := range edge {
			if !covered(m, nets) {
				out = append(out, m)
			}
		}
	default:
		return l.value
	}
	return joinNets(out)
}

// refusal says why an owner may not choose value.
func (l *limit) refusal(value string) string {
	whose := "The profile's value is "
	if !l.fromProfile {
		whose = "The default is "
	}
	switch {
	case l.unset:
		return "Only staff can set this: the profile has no value for it."
	case l.way == wayAdds:
		return "You can only add conditions to the " + map[bool]string{true: "profile's", false: "default"}[l.fromProfile] + " " + l.name +
			", written as $(" + l.name + ") && (conditions)."
	case l.way == wayExact:
		return whose + showKnob(l.kind, l.value) + ". You can only choose the same value."
	}
	text := whose + showKnob(l.kind, l.value) + ". You can only choose a value that gives the same or less: " + l.choices() + "."
	if _, err := lending.Parse(value); err != nil && l.way == wayHours {
		text += " " + sentence(err.Error()) + "."
	} else if bad := badNet(value); bad != "" && (l.way == waySubset || l.way == waySuperset) {
		text += " " + bad + " is not an IPv4 or IPv6 network."
	} else if n, _ := l.outside(value); n != "" {
		if l.way == waySubset {
			text += " " + n + " is not within it."
		} else {
			text += " " + n + " is missing."
		}
	}
	return text
}

// choices says what an owner may choose.
func (l *limit) choices() string {
	shown := showKnob(l.kind, l.value)
	switch l.way {
	case wayAtLeast:
		if l.kind == kindDuration {
			return shown + " or longer"
		}
		return shown + " or more"
	case wayAtMost:
		if l.kind == kindDuration {
			return shown + " or shorter"
		}
		return shown + " or less"
	case wayOrder:
		i := slices.Index(l.order, l.value)
		if i < 0 {
			return shown
		}
		var ok []string
		for j := i; j >= 0; j-- {
			if len(l.enum) == 0 || slices.Contains(l.enum, l.order[j]) {
				ok = append(ok, l.order[j])
			}
		}
		return strings.Join(ok, " or ")
	case waySubset:
		if strings.TrimSpace(l.value) == "" {
			return "no networks"
		}
		return "networks within these"
	case waySuperset:
		if strings.TrimSpace(l.value) == "" {
			return "any networks"
		}
		return "these networks and any others"
	case wayHours:
		return "hours within these"
	}
	return shown
}

// sentence begins text with a capital letter.
func sentence(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

// limited is an owner's value that gives more than the profile allows, and
// so has no effect as it is.
type limited struct {
	Name  string
	Own   string
	Limit string
	// Effective is the value in effect: the limit's, or for networks, what
	// both allow.
	Effective string
}

func (l limited) String() string {
	return fmt.Sprintf("%s = %s, limited to %s", l.Name, l.Own, l.Effective)
}

// newlyLimited are the values limited in next that were not, or not alike,
// in old. old may be nil.
func newlyLimited(old, next *assignment) []limited {
	var out []limited
	for _, l := range next.Limited {
		if old == nil || !slices.Contains(old.Limited, l) {
			out = append(out, l)
		}
	}
	return out
}

// badNet is the first item of a list that is not a network, or "".
func badNet(v string) string {
	for _, item := range splitNets(v) {
		if _, err := release.ParseNets(item); err != nil {
			return item
		}
	}
	return ""
}

// addsConditions reports whether value is $(name) && (conditions): the
// value before it, with more conditions. It is read as a new and as an old
// ClassAd.
func addsConditions(name, value string) bool {
	self := regexp.MustCompile(`(?i)\$\(` + regexp.QuoteMeta(name) + `\)`)
	value = strings.TrimSpace(value)
	if loc := self.FindStringIndex(value); loc == nil || loc[0] != 0 {
		return false
	}
	const prior = "FleetValueBeforeThisOne"
	expanded := self.ReplaceAllLiteralString(value, prior)
	for _, parse := range []func(string) (ast.Expr, error){parser.ParseExpr, parser.ParseExprOld} {
		expr, err := parse(expanded)
		and, ok := expr.(*ast.BinaryOp)
		if err != nil || !ok || and.Op != "&&" {
			return false
		}
		left, ok := and.Left.(*ast.AttributeReference)
		if !ok || !strings.EqualFold(left.Name, prior) || left.Scope != ast.NoScope {
			return false
		}
		if _, ok := and.Right.(*ast.ParenExpr); !ok {
			return false
		}
	}
	return true
}

// parseNetList reads a list of networks, and gives each as written too.
func parseNetList(v string) ([]netip.Prefix, []string, bool) {
	items := splitNets(v)
	nets, err := release.ParseNets(strings.Join(items, ","))
	return nets, items, err == nil && len(nets) == len(items)
}

func splitNets(v string) []string {
	var items []string
	for item := range strings.SplitSeq(v, ",") {
		if t := strings.TrimSpace(item); t != "" {
			items = append(items, t)
		}
	}
	return items
}

// joinNets writes networks as a list, without those that another covers.
func joinNets(nets []netip.Prefix) string {
	var out []string
	for i, n := range nets {
		inside := slices.ContainsFunc(nets, func(m netip.Prefix) bool {
			return m.Bits() < n.Bits() && m.Contains(n.Addr())
		}) || slices.Index(nets, n) < i
		if !inside {
			out = append(out, n.String())
		}
	}
	return strings.Join(out, ",")
}

// covered reports whether every address of n is in one of nets, which may
// take several to cover it.
func covered(n netip.Prefix, nets []netip.Prefix) bool {
	overlaps := false
	for _, m := range nets {
		if m.Bits() <= n.Bits() && m.Contains(n.Addr()) {
			return true
		}
		overlaps = overlaps || m.Overlaps(n)
	}
	if !overlaps || n.Bits() >= n.Addr().BitLen() {
		return false
	}
	low := netip.PrefixFrom(n.Addr(), n.Bits()+1)
	b := n.Addr().AsSlice()
	b[n.Bits()/8] |= 0x80 >> (n.Bits() % 8)
	upper, _ := netip.AddrFromSlice(b)
	return covered(low, nets) && covered(netip.PrefixFrom(upper, n.Bits()+1), nets)
}

// showKnob is a value as the machine page shows it.
func showKnob(kind, v string) string {
	n, err := strconv.ParseInt(v, 10, 64)
	switch {
	case kind == kindDuration && err == nil:
		return showDuration(n)
	case kind == kindMegabytes && err == nil:
		switch {
		case n != 0 && n%(1024*1024) == 0:
			return strconv.FormatInt(n/(1024*1024), 10) + " TB"
		case n != 0 && n%1024 == 0:
			return strconv.FormatInt(n/1024, 10) + " GB"
		}
		return v + " MB"
	case kind == kindNetworks:
		if items := splitNets(v); len(items) > 0 {
			return strings.Join(items, ", ")
		}
		return "none"
	case kind == kindHours && strings.TrimSpace(v) == "":
		return "every hour"
	case v == "":
		return "(empty)"
	}
	return v
}

// showDuration writes seconds as the machine page does: 90 is 1m30s.
func showDuration(s int64) string {
	if s == 0 {
		return "0s"
	}
	sign := ""
	if s < 0 {
		sign, s = "-", -s
	}
	var b strings.Builder
	b.WriteString(sign)
	for _, u := range []struct {
		n    int64
		unit string
	}{{3600, "h"}, {60, "m"}, {1, "s"}} {
		if q := s / u.n; q > 0 {
			fmt.Fprintf(&b, "%d%s", q, u.unit)
			s -= q * u.n
		}
	}
	return b.String()
}

// logLimited notes values of a host's owner that a change of its profile, or
// of the commit in force, limited.
func (s *Server) logLimited(h *store.Host, profile, commit string, values []limited) {
	for _, l := range values {
		s.log.Info("an owner's value gives more than the profile allows; the more conservative value is in effect", "commit", commit,
			"host", h.ID, "label", h.Label, "profile", profile, "variable", l.Name, "own", l.Own, "limit", l.Limit, "in_effect", l.Effective)
	}
}
