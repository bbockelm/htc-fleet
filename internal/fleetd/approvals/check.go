package approvals

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/api"
)

// WaitingFor is how long after its last request a machine counts as waiting.
const WaitingFor = 24 * time.Hour

// Contact is what the service knows of a key from the requests that were
// signed with it.
type Contact struct {
	ID         string // names it in addresses, and says nothing about the key
	Thumbprint string
	Machine    api.Machine // as it last described itself
	First      time.Time
	FirstFrom  string // an address
	Last       time.Time
	LastFrom   string
	Requests   int
	Networks   int          // that requests came from
	Changed    time.Time    // when it last described itself in another way
	Before     *api.Machine // how it did until then
	Refused    time.Time    // when a person last turned it down
	Open       bool         // it has a request that nobody answered, and that has not expired
}

// Member is a machine that a person has claimed, let in or revoked.
type Member struct {
	ID         string
	Label      string
	Thumbprint string
	Hostname   string
	Serial     string
	Owner      string
	Awaiting   bool // staff have yet to approve it
	Revoked    bool
}

// Approval is a key of an earlier list that has not been used, withdrawn or
// expired.
type Approval struct {
	List    string // its id
	Group   string
	Profile string
	By      string // who approved the list
	Key     Key
}

// Known is everything that the service knows at one moment.
type Known struct {
	now        time.Time
	contacts   map[string]*Contact // by thumbprint, as the others
	members    map[string]*Member
	approvals  map[string]*Approval
	byHostname map[string][]claim // without the domain
	bySerial   map[string][]claim
}

// claim is a machine that says something of itself.
type claim struct {
	thumbprint string
	hostname   string
	other      Other
}

// Other names another machine. ID is a Member's or, if Waiting, a Contact's.
type Other struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Waiting bool   `json:"waiting"`
}

// NewKnown makes a Known for a moment.
func NewKnown(now time.Time, contacts []*Contact, members []*Member, approvals []*Approval) *Known {
	k := &Known{now: now, contacts: map[string]*Contact{}, members: map[string]*Member{}, approvals: map[string]*Approval{},
		byHostname: map[string][]claim{}, bySerial: map[string][]claim{}}
	for _, m := range members {
		k.members[m.Thumbprint] = m
		if !m.Revoked && !m.Awaiting {
			k.claims(claim{m.Thumbprint, m.Hostname, Other{ID: m.ID, Label: m.Label}}, m.Serial)
		}
	}
	for _, a := range approvals {
		k.approvals[a.Key.Thumbprint] = a
	}
	for _, c := range contacts {
		k.contacts[c.Thumbprint] = c
		if k.waits(c) {
			k.claims(claim{c.Thumbprint, c.Machine.Hostname, Other{ID: c.ID, Label: k.name(c), Waiting: true}}, c.Machine.Serial)
		}
	}
	return k
}

func (k *Known) claims(c claim, serial string) {
	if h := shortHostname(c.hostname); h != "" && h != "localhost" {
		k.byHostname[h] = append(k.byHostname[h], c)
	}
	if serial != "" {
		k.bySerial[serial] = append(k.bySerial[serial], c)
	}
}

// name is what people know a waiting machine by.
func (k *Known) name(c *Contact) string {
	if m := k.members[c.Thumbprint]; m != nil {
		return m.Label
	}
	if c.Machine.Hostname == "" {
		return unnamed
	}
	return c.Machine.Hostname
}

// waits reports whether a person can let a machine in.
func (k *Known) waits(c *Contact) bool {
	if m := k.members[c.Thumbprint]; m != nil {
		return m.Awaiting
	}
	return k.now.Sub(c.Last) < WaitingFor && c.Last.After(c.Refused)
}

// Waiting returns the machines that a person can let in.
func (k *Known) Waiting() []*Contact {
	var out []*Contact
	for _, c := range k.contacts {
		if k.waits(c) {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b *Contact) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// Kinds of Warning.
const (
	WarnHostname = "same_hostname"
	WarnSerial   = "same_serial"
	WarnChanged  = "changed"
	WarnNetworks = "networks"
	WarnRefused  = "refused"
	WarnRevoked  = "revoked"
	WarnList     = "list"
	WarnOnList   = "on_list"
	WarnOwner    = "owner"
)

// Warning is something about a machine that a person should know before they
// trust its key.
type Warning struct {
	Kind  string     `json:"kind"`
	Text  string     `json:"text"` // a sentence
	Other *Other     `json:"other,omitempty"`
	At    *time.Time `json:"at,omitempty"`
}

// Warnings returns what there is to know about the machine with a key.
func (k *Known) Warnings(thumbprint string) []Warning {
	c, m := k.contacts[thumbprint], k.members[thumbprint]
	out := []Warning{}
	if m != nil && m.Revoked {
		out = append(out, Warning{Kind: WarnRevoked, Text: "Its key was revoked. It cannot rejoin with this key."})
	}
	hostname, serial := "", ""
	if m != nil {
		hostname, serial = m.Hostname, m.Serial
	}
	if c != nil && (m == nil || m.Awaiting) {
		hostname, serial = c.Machine.Hostname, c.Machine.Serial
	}
	out = append(out, k.sameClaims(thumbprint, hostname, serial)...)
	if c == nil {
		return out
	}
	if !c.Refused.IsZero() && (m == nil || m.Awaiting) {
		at := c.Refused
		out = append(out, Warning{Kind: WarnRefused, Text: "It was turned down.", At: &at})
	}
	if c.Before != nil {
		at := c.Changed
		out = append(out, Warning{Kind: WarnChanged, Text: "Its reported details changed. Before, " + difference(c.Before, &c.Machine) + ".", At: &at})
	}
	if c.Networks > 1 {
		out = append(out, Warning{Kind: WarnNetworks, Text: fmt.Sprintf("Its requests came from %d networks.", c.Networks)})
	}
	return out
}

// sameClaims warns of other keys whose machines give a host name or a serial
// number.
func (k *Known) sameClaims(thumbprint, hostname, serial string) []Warning {
	var out []Warning
	for _, s := range []struct {
		kind, what string
		claims     []claim
		same       func(c claim) bool
	}{
		{WarnHostname, "host name", k.byHostname[shortHostname(hostname)], func(c claim) bool { return SameHostname(c.hostname, hostname) }},
		{WarnSerial, "serial number", k.bySerial[serial], func(claim) bool { return true }},
	} {
		others := slices.DeleteFunc(slices.Clone(s.claims), func(c claim) bool { return c.thumbprint == thumbprint || !s.same(c) })
		if len(others) == 0 {
			continue
		}
		text := "Another machine reports the same " + s.what + "."
		if len(others) > 1 {
			text = fmt.Sprintf("%d other machines report the same %s.", len(others), s.what)
		}
		out = append(out, Warning{Kind: s.kind, Text: text, Other: &others[0].other})
	}
	return out
}

// identity is what should stay the same about a machine, unlike its system's
// version.
func identity(m *api.Machine) [][2]string {
	return [][2]string{{"host name", m.Hostname}, {"serial number", m.Serial}, {"model", m.Product}, {"platform", m.Platform}, {"processor", m.Arch}}
}

// SameMachine reports whether two descriptions can be of one machine.
func SameMachine(a, b *api.Machine) bool { return slices.Equal(identity(a), identity(b)) }

func difference(before, now *api.Machine) string {
	var out []string
	after := identity(now)
	for i, f := range identity(before) {
		if f[1] != after[i][1] {
			value := f[1]
			if value == "" {
				value = "missing"
			}
			out = append(out, "the "+f[0]+" was "+value)
		}
	}
	if len(out) == 0 {
		return "its details were different for a while"
	}
	return strings.Join(out, ", and ")
}

// Disagreements says where a machine is not what a list has, as
// api.ApprovedKey.Admits compares them.
func Disagreements(k *Key, m api.Machine) []string {
	var out []string
	add := func(what, listed, said string) {
		if said == "" {
			said = "none"
		}
		out = append(out, fmt.Sprintf("The list has the %s %s; the machine reports %s.", what, listed, said))
	}
	if k.Serial != "" && k.Serial != m.Serial {
		add("serial number", k.Serial, m.Serial)
	}
	if k.Hostname != "" && !strings.EqualFold(k.Hostname, m.Hostname) {
		add("host name", k.Hostname, m.Hostname)
	}
	return out
}

// Outcome is what approving a list means for one of its keys.
type Outcome string

// The outcomes.
const (
	Ready    Outcome = "ready"    // it waits for an answer, and agrees with the list
	Asked    Outcome = "asked"    // it asked before and agrees, and will be let in at its next request
	Expected Outcome = "expected" // it has not asked, and will be let in when it does
	Look     Outcome = "look"     // a person has to look at it
	InFleet  Outcome = "member"
	Revoked  Outcome = "revoked"
)

// Outcomes are all of them, in the order in which people see them.
var Outcomes = []Outcome{Ready, Asked, Expected, Look, InFleet, Revoked}

// Row is a key of a list, and what the service knows about it.
type Row struct {
	Key
	Outcome  Outcome
	Warnings []Warning
	Contact  *Contact // nil if it never asked
	Member   *Member  // nil if it is not in the fleet, and nobody claimed it
}

// Result is what a list means at one moment.
type Result struct {
	List   *List
	Rows   []Row
	Counts map[Outcome]int
	// Others is how many machines wait that the list does not have.
	Others int
	// Token changes with everything in the list and in the outcome of its
	// rows.
	Token string
}

// Approves is how many machines the list lets in, now or later.
func (r *Result) Approves() int { return r.Counts[Ready] + r.Counts[Asked] + r.Counts[Expected] }

// Approvable reports whether approving a list approves a row by itself.
func (o Outcome) Approvable() bool { return o == Ready || o == Asked || o == Expected }

// Check compares a list with what is known.
func Check(l *List, known *Known) *Result {
	r := &Result{List: l, Counts: map[Outcome]int{}}
	listed := map[string]bool{}
	for _, k := range l.Keys {
		row := known.row(k)
		listed[k.Thumbprint] = true
		r.Counts[row.Outcome]++
		r.Rows = append(r.Rows, row)
	}
	for _, c := range known.Waiting() {
		if !listed[c.Thumbprint] {
			r.Others++
		}
	}
	r.Token = r.token()
	return r
}

func (k *Known) row(key Key) Row {
	c, m := k.contacts[key.Thumbprint], k.members[key.Thumbprint]
	row := Row{Key: key, Contact: c, Member: m, Warnings: []Warning{}}
	switch {
	case m != nil && m.Revoked:
		row.Outcome = Revoked
		return row
	case m != nil && !m.Awaiting:
		row.Outcome = InFleet
		return row
	}
	if m != nil {
		row.Warnings = append(row.Warnings, Warning{Kind: WarnOwner, Text: m.Owner + " confirmed its code and would own it, but cannot add machines without approval."})
	}
	if a := k.approvals[key.Thumbprint]; a != nil {
		row.Warnings = append(row.Warnings, Warning{Kind: WarnOnList,
			Text: "Already on the list “" + a.Group + "” (profile " + a.Profile + ", approved by " + a.By + "). Approving it here removes it from that list."})
	}
	if c == nil && m == nil {
		row.Warnings = append(row.Warnings, k.sameClaims(key.Thumbprint, key.Hostname, key.Serial)...)
	}
	if c != nil {
		for _, text := range Disagreements(&key, c.Machine) {
			row.Warnings = append(row.Warnings, Warning{Kind: WarnList, Text: text})
		}
	}
	row.Warnings = append(row.Warnings, k.Warnings(key.Thumbprint)...)
	switch {
	case len(row.Warnings) > 0:
		row.Outcome = Look
	case c == nil:
		row.Outcome = Expected
	case c.Open:
		row.Outcome = Ready
	default:
		row.Outcome = Asked
	}
	return row
}

// token is a digest of what a person sees before they approve the list. The
// times and numbers of requests are not in it, because they change while the
// person reads.
func (r *Result) token() string {
	type shown struct {
		Key      Key
		Outcome  Outcome
		Warnings []Warning
		Says     [][2]string
		Member   string
	}
	rows := make([]shown, len(r.Rows))
	for i, row := range r.Rows {
		rows[i] = shown{Key: row.Key, Outcome: row.Outcome, Warnings: row.Warnings}
		if row.Contact != nil {
			rows[i].Says = identity(&row.Contact.Machine)
		}
		if row.Member != nil {
			rows[i].Member = row.Member.ID
		}
	}
	return digest([]any{r.List.Group, r.List.Source, r.List.Profile, r.List.Expires.UnixMilli(), rows})
}

// Label is what people call a machine at first: what they chose, or else its
// host name.
func Label(chosen string, m *api.Machine) string {
	for _, s := range []string{chosen, m.Hostname} {
		if len(s) > MaxLabel {
			s = strings.ToValidUTF8(s[:MaxLabel], "")
		}
		if s != "" {
			return s
		}
	}
	return unnamed
}

const unnamed = "unnamed machine"
