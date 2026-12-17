package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"authelia.com/provider/oauth2"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/approvals"
)

var stan = Actor{Principal: "stan", Name: "Stan"}

// ask makes a client's request to be authorized, as the device endpoint does.
func (x *timed) ask(id string, m api.Machine) (*Host, string) {
	x.t.Helper()
	sig := "sig-" + strconv.FormatInt(x.at.UnixNano(), 10) + "-" + id[:6]
	h, err := x.Ask(x.t.Context(), id, m, Source{Address: "192.0.2.7", Networks: []string{"192.0.2.0/24"}},
		EnrollLimits{MaxPerSource: 50, MaxTotal: 50}, func(ctx context.Context) (string, error) {
			c, err := x.OAuth().GetClient(ctx, id)
			if err != nil {
				return "", err
			}
			r := oauth2.NewDeviceAuthorizeRequest()
			r.ID, r.Client, r.Session = sig, c, &oauth2.DefaultSession{}
			r.UserCodeSignature = "user " + sig
			r.Session.SetExpiresAt(oauth2.DeviceCode, x.at.Add(10*time.Minute))
			return sig, x.OAuth().CreateDeviceCodeSession(ctx, sig, r)
		})
	noErr(x.t, err)
	return h, sig
}

func (x *timed) status(sig string) oauth2.DeviceAuthorizeStatus {
	x.t.Helper()
	d, err := x.OAuth().GetDeviceCodeSession(x.t.Context(), sig, nil)
	noErr(x.t, err)
	return d.GetStatus()
}

func (x *timed) list(keys ...approvals.Key) *approvals.List {
	return &approvals.List{Group: "Lab 120", Source: "Jamf inventory", Profile: "lab", Expires: x.at.Add(7 * 24 * time.Hour), Keys: keys}
}

func key(thumbprint, serial, hostname string) approvals.Key {
	return approvals.Key{ApprovedKey: api.ApprovedKey{Thumbprint: thumbprint, Serial: serial, Hostname: hostname}}
}

// audited returns the entries of an event, newest first.
func (x *timed) audited(e Event) []AuditEntry {
	x.t.Helper()
	log, err := x.AuditLog(x.t.Context(), AuditFilter{Events: []string{e.Name}, Limit: 100})
	noErr(x.t, err)
	return log
}

func kinds(w []approvals.Warning) string {
	var out []string
	for _, w := range w {
		out = append(out, w.Kind)
	}
	return strings.Join(out, " ")
}

func fields(t *testing.T, e AuditEntry) map[string]any {
	t.Helper()
	f := map[string]any{}
	noErr(t, json.Unmarshal(e.Fields, &f))
	return f
}

// A machine on a list joins when it asks, once, and the list keeps which
// machine used its entry.
func TestListAdmitsOnce(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	id := client(t, x.Store)
	listID, res, err := x.ApproveList(ctx, stan, x.list(key(id, "C02X1", "lab-1.example.edu")), "", nil)
	noErr(t, err)
	if listID == "" || res.Counts[approvals.Expected] != 1 {
		t.Fatalf("%q %+v", listID, res.Counts)
	}
	if created := x.audited(ApprovalCreated); len(created) != 1 || created[0].Actor.Principal != "stan" || fields(t, created[0])["List"] != listID {
		t.Errorf("%+v", created)
	}

	x.at = x.at.Add(time.Hour)
	first := x.at
	h, sig := x.ask(id, api.Machine{Hostname: "LAB-1.example.edu", Serial: "C02X1"})
	if h == nil || h.State != StateActive || h.Owner != "stan" || h.Profile != "lab" || h.Label != "LAB-1.example.edu" {
		t.Fatalf("%+v", h)
	}
	if got := x.status(sig); got != oauth2.DeviceAuthorizeStatusApproved {
		t.Errorf("the request is %v", got)
	}
	used := x.audited(MachineAuthorized)
	if len(used) != 1 || used[0].Actor.Principal != "stan" || used[0].HostID != h.ID {
		t.Fatalf("%+v", used)
	}
	if f := fields(t, used[0]); f["Basis"] != BasisList || f["List"] != listID {
		t.Errorf("%v", f)
	}

	l, err := x.ApprovalList(ctx, listID)
	noErr(t, err)
	if l.Used != 1 || l.Unused != 0 || len(l.Keys) != 1 || l.Keys[0].HostID != h.ID || !l.Keys[0].UsedAt.Equal(first) {
		t.Errorf("%+v", l)
	}
	if c := l.Keys[0].Contact; c == nil || !c.First.Equal(first) {
		t.Errorf("%+v", c)
	}

	usedUp(x, id, h.ID, first)
}

// usedUp checks that the entry of a key is used up: asking again makes no
// second host, and a later list of the same key approves nothing.
func usedUp(x *timed, id, host string, first time.Time) {
	t, ctx := x.t, x.t.Context()
	t.Helper()
	x.at = x.at.Add(time.Minute)
	if again, _ := x.ask(id, api.Machine{Hostname: "lab-1.example.edu", Serial: "C02X1"}); again == nil || again.ID != host {
		t.Errorf("%+v", again)
	}
	if n := len(x.audited(MachineAuthorized)); n != 1 {
		t.Errorf("%d authorizations", n)
	}
	later, res, err := x.ApproveList(ctx, stan, x.list(key(id, "", "")), "", nil)
	if err != nil || later != "" || res.Rows[0].Outcome != approvals.InFleet {
		t.Errorf("%q %+v %v", later, res.Rows, err)
	}
	if c, err := x.ContactOf(ctx, id); err != nil || !c.First.Equal(first) || c.Requests != 2 {
		t.Errorf("%+v %v", c, err)
	}
}

// A machine that says another serial number or host name than its list waits
// for a person.
func TestListMismatchWaits(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	bySerial, byName := client(t, x.Store), client(t, x.Store)
	keys := map[string]approvals.Key{bySerial: key(bySerial, "C02X1", ""), byName: key(byName, "", "lab-2.example.edu")}
	listID, _, err := x.ApproveList(ctx, stan, x.list(keys[bySerial], keys[byName]), "", nil)
	noErr(t, err)
	for id, m := range map[string]api.Machine{
		bySerial: {Hostname: "lab-1", Serial: "c02x1"},
		byName:   {Hostname: "lab-2", Serial: "C02X2"},
	} {
		h, sig := x.ask(id, m)
		if h != nil || x.status(sig) != oauth2.DeviceAuthorizeStatusNew {
			t.Errorf("%s: %+v", m.Hostname, h)
		}
		// Another list of it says why.
		res, err := x.CheckList(ctx, x.list(keys[id]))
		noErr(t, err)
		if r := res.Rows[0]; r.Outcome != approvals.Look || kinds(r.Warnings) != approvals.WarnOnList+" "+approvals.WarnList {
			t.Errorf("%s: %s %+v", m.Hostname, r.Outcome, r.Warnings)
		}
	}
	l, err := x.ApprovalList(ctx, listID)
	noErr(t, err)
	if l.Unused != 2 || l.Used != 0 {
		t.Errorf("%+v", l)
	}
}

// A machine that asked before its list was approved joins at once.
func TestListAdmitsWaiting(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	id := client(t, x.Store)
	_, sig := x.ask(id, api.Machine{Hostname: "lab-3", Serial: "C02X3"})
	l := x.list(key(id, "C02X3", "LAB-3"))
	res, err := x.CheckList(ctx, l)
	noErr(t, err)
	if res.Rows[0].Outcome != approvals.Ready {
		t.Fatalf("%+v", res.Rows[0])
	}
	if _, _, err := x.ApproveList(ctx, stan, l, "another token", nil); !errors.As(err, new(ChangedError)) {
		t.Errorf("%v", err)
	}
	listID, _, err := x.ApproveList(ctx, stan, l, res.Token, nil)
	noErr(t, err)
	if x.status(sig) != oauth2.DeviceAuthorizeStatusApproved {
		t.Error("the request was not approved")
	}
	h, err := x.HostByThumbprint(ctx, id)
	noErr(t, err)
	if got, err := x.ApprovalList(ctx, listID); err != nil || got.Keys[0].HostID != h.ID {
		t.Errorf("%+v %v", got, err)
	}
}

// An expired or withdrawn list lets nobody in.
func TestListEnds(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	late, withdrawn := client(t, x.Store), client(t, x.Store)
	l := x.list(key(late, "", ""))
	l.Expires = x.at.Add(time.Hour)
	expiring, _, err := x.ApproveList(ctx, stan, l, "", nil)
	noErr(t, err)
	gone, _, err := x.ApproveList(ctx, stan, x.list(key(withdrawn, "", "")), "", nil)
	noErr(t, err)
	n, err := x.WithdrawList(ctx, Actor{Principal: "sue", Name: "Sue"}, gone)
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if _, err := x.WithdrawList(ctx, stan, gone); !errors.Is(err, ErrState) {
		t.Errorf("withdrawn twice: %v", err)
	}
	w := x.audited(ApprovalWithdrawn)
	if len(w) != 1 || w[0].Actor.Principal != "sue" || fields(t, w[0])["List"] != gone {
		t.Errorf("%+v", w)
	}

	x.at = x.at.Add(2 * time.Hour)
	for _, id := range []string{late, withdrawn} {
		if h, sig := x.ask(id, api.Machine{Hostname: "x"}); h != nil || x.status(sig) != oauth2.DeviceAuthorizeStatusNew {
			t.Errorf("%+v", h)
		}
	}
	lists, err := x.ApprovalLists(ctx)
	noErr(t, err)
	counts := map[string][4]int{}
	for _, l := range lists {
		counts[l.ID] = [4]int{l.Used, l.Unused, l.Expired, l.Withdrawn}
	}
	if counts[expiring] != [4]int{0, 0, 1, 0} || counts[gone] != [4]int{0, 0, 0, 1} {
		t.Errorf("%v", counts)
	}

	// Long after, they go, and so does what is known of keys nobody let in.
	x.at = x.at.Add(keepContacts + 8*24*time.Hour)
	noErr(t, x.Prune(ctx, Lifetimes{Approval: time.Hour, Session: time.Hour, SessionIdle: time.Hour, RoutineAudit: 1000 * time.Hour}))
	if lists, err := x.ApprovalLists(ctx); err != nil || len(lists) != 0 {
		t.Errorf("%d %v", len(lists), err)
	}
	if _, err := x.ContactOf(ctx, late); !errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
}

// When too many keys are known, the one forgotten is neither waiting for an
// answer nor turned down.
func TestMakeRoom(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	x.maxContacts = 2
	refused, idle, open, last := client(t, x.Store), client(t, x.Store), client(t, x.Store), client(t, x.Store)
	x.ask(refused, api.Machine{Hostname: "refused"})
	x.at = x.at.Add(20 * time.Minute) // its request expired
	noErr(t, x.RefuseEnrollment(ctx, stan, &Enrollment{ClientID: refused}))
	x.ask(idle, api.Machine{Hostname: "idle"})
	x.at = x.at.Add(20 * time.Minute)
	x.ask(open, api.Machine{Hostname: "open"})
	known := func(want map[string]bool) {
		t.Helper()
		for id, kept := range want {
			if _, err := x.ContactOf(ctx, id); (err == nil) != kept {
				t.Errorf("%s: %v, want kept %v", id[:6], err, kept)
			}
		}
	}
	known(map[string]bool{refused: true, idle: false, open: true})
	x.ask(last, api.Machine{Hostname: "last"})
	known(map[string]bool{refused: true, open: true, last: true})

	// Pruning keeps what is known of a key that was turned down.
	x.at = x.at.Add(keepContacts + 48*time.Hour)
	noErr(t, x.Prune(ctx, Lifetimes{Approval: time.Hour, Session: time.Hour, SessionIdle: time.Hour, RoutineAudit: 1000 * time.Hour}))
	known(map[string]bool{refused: true, open: false, last: false})
}

// A key that a person turned down, or whose claim staff denied, is not
// admitted by a list approved before that, only by a later one on which staff
// chose it.
func TestRefusalWinsOverList(t *testing.T) {
	for name, refuse := range map[string]func(x *timed, id string){
		"refused": func(x *timed, id string) {
			noErr(x.t, x.RefuseEnrollment(x.t.Context(), Actor{Principal: "pat"}, &Enrollment{ClientID: id, Machine: api.Machine{Serial: "S2"}}))
		},
		"denied": func(x *timed, id string) {
			h, err := x.Claim(x.t.Context(), Actor{Principal: "pat"}, &Enrollment{ClientID: id, Machine: api.Machine{Serial: "S2"}}, "l", "lab", false)
			noErr(x.t, err)
			noErr(x.t, x.Deny(x.t.Context(), stan, h.ID))
			registerAgain(x.t, x.Store, id) // the denial forgot the key
		},
	} {
		t.Run(name, func(t *testing.T) {
			x := openTimed(t)
			ctx := t.Context()
			id := client(t, x.Store)
			old, _, err := x.ApproveList(ctx, stan, x.list(key(id, "S1", "")), "", nil)
			noErr(t, err)
			if h, _ := x.ask(id, api.Machine{Hostname: "x", Serial: "S2"}); h != nil {
				t.Fatal("admitted although the serial number differs")
			}
			x.at = x.at.Add(time.Minute)
			refuse(x, id)
			x.at = x.at.Add(time.Minute)
			if h, _ := x.ask(id, api.Machine{Hostname: "x", Serial: "S1"}); h != nil {
				t.Fatalf("the older list admitted it: %+v", h)
			}
			if l, err := x.ApprovalList(ctx, old); err != nil || !l.Keys[0].Refused {
				t.Errorf("%+v %v", l, err)
			}

			later := x.list(key(id, "S1", ""))
			res, err := x.CheckList(ctx, later)
			noErr(t, err)
			if r := res.Rows[0]; r.Outcome != approvals.Look || !strings.Contains(kinds(r.Warnings), approvals.WarnRefused) {
				t.Fatalf("%s %+v", r.Outcome, r.Warnings)
			}
			if got, _, err := x.ApproveList(ctx, stan, later, res.Token, nil); err != nil || got != "" {
				t.Fatalf("approved without being chosen: %q %v", got, err)
			}
			x.at = x.at.Add(time.Minute)
			if _, _, err := x.ApproveList(ctx, stan, later, "", []string{id}); err != nil {
				t.Fatal(err)
			}
			x.at = x.at.Add(time.Minute)
			if h, _ := x.ask(id, api.Machine{Hostname: "x", Serial: "S1"}); h == nil {
				t.Error("the later list did not admit it")
			}
		})
	}
}

// Staff can choose only keys that need a look.
func TestAcceptOnlyLook(t *testing.T) {
	x := openTimed(t)
	id := client(t, x.Store)
	for _, accept := range []string{id, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		if _, _, err := x.ApproveList(t.Context(), stan, x.list(key(id, "", "")), "", []string{accept}); !errors.As(err, new(NotLookError)) {
			t.Errorf("%v", err)
		}
	}
	if lists, err := x.ApprovalLists(t.Context()); err != nil || len(lists) != 0 {
		t.Errorf("%d %v", len(lists), err)
	}
}

// A later list does not take a key from an open one unless staff choose it;
// then the key moves, and both lists stay.
func TestLaterList(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	id := client(t, x.Store)
	first, _, err := x.ApproveList(ctx, stan, x.list(key(id, "", "")), "", nil)
	noErr(t, err)
	second := x.list(key(id, "", ""))
	second.Group, second.Profile = "Lab 121", "other"
	res, err := x.CheckList(ctx, second)
	noErr(t, err)
	r := res.Rows[0]
	if r.Outcome != approvals.Look || len(r.Warnings) != 1 || r.Warnings[0].Kind != approvals.WarnOnList ||
		!strings.Contains(r.Warnings[0].Text, "“Lab 120” for the profile lab, approved by Stan") {
		t.Fatalf("%s %+v", r.Outcome, r.Warnings)
	}
	sue := Actor{Principal: "sue", Name: "Sue"}
	if got, _, err := x.ApproveList(ctx, sue, second, res.Token, nil); err != nil || got != "" {
		t.Fatalf("%q %v", got, err)
	}
	if l, err := x.ApprovalList(ctx, first); err != nil || l.Unused != 1 {
		t.Fatalf("%+v %v", l, err)
	}
	x.at = x.at.Add(time.Minute)
	moved, _, err := x.ApproveList(ctx, sue, second, res.Token, []string{id})
	noErr(t, err)
	if l, err := x.ApprovalList(ctx, first); err != nil || l.Unused != 0 || l.Withdrawn != 1 || l.Keys[0].MovedTo != moved {
		t.Errorf("%+v %v", l, err)
	}
	w := x.audited(ApprovalKeyWithdrawn)
	if len(w) != 1 || w[0].Actor.Principal != "sue" || fields(t, w[0])["MovedTo"] != moved || fields(t, w[0])["List"] != first {
		t.Errorf("%+v", w)
	}
	created := fields(t, x.audited(ApprovalCreated)[0])
	if keys, _ := created["Keys"].([]any); len(keys) != 1 || keys[0].(map[string]any)["accepted"] != true {
		t.Errorf("%v", created)
	}
	if h, _ := x.ask(id, api.Machine{Hostname: "x"}); h == nil || h.Profile != "other" || h.Owner != "sue" {
		t.Errorf("%+v", h)
	}

	// The entry of an expired list stays, and does not hold the key.
	other := client(t, x.Store)
	l := x.list(key(other, "", ""))
	l.Expires = x.at.Add(time.Hour)
	expired, _, err := x.ApproveList(ctx, stan, l, "", nil)
	noErr(t, err)
	x.at = x.at.Add(2 * time.Hour)
	l.Expires = x.at.Add(time.Hour)
	if res, err := x.CheckList(ctx, l); err != nil || res.Rows[0].Outcome != approvals.Expected {
		t.Fatalf("%+v %v", res, err)
	}
	if _, _, err := x.ApproveList(ctx, stan, l, "", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := x.ApprovalList(ctx, expired); err != nil || got.Expired != 1 {
		t.Errorf("%+v %v", got, err)
	}
}

// The audit log says which keys a list approved, and which were withdrawn.
func TestListAuditKeys(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	a, b := client(t, x.Store), client(t, x.Store)
	id, _, err := x.ApproveList(ctx, stan, x.list(key(a, "S1", "lab-1"), key(b, "", "")), "", nil)
	noErr(t, err)
	keys := func(e AuditEntry) string {
		var out []string
		for _, k := range fields(t, e)["Keys"].([]any) {
			k := k.(map[string]any)
			out = append(out, fmt.Sprintf("%v%v%v", k["key"], k["serial"], k["hostname"]))
		}
		return strings.Join(out, " ")
	}
	if got := keys(x.audited(ApprovalCreated)[0]); got != a+"S1lab-1 "+b+"<nil><nil>" {
		t.Errorf("%s", got)
	}
	noErr(t, x.WithdrawKey(ctx, stan, id, a))
	if err := x.WithdrawKey(ctx, stan, id, a); !errors.Is(err, ErrState) {
		t.Errorf("%v", err)
	}
	if got := keys(x.audited(ApprovalKeyWithdrawn)[0]); got != a+"S1lab-1" {
		t.Errorf("%s", got)
	}
	if h, _ := x.ask(a, api.Machine{Hostname: "lab-1", Serial: "S1"}); h != nil {
		t.Error("a withdrawn key was admitted")
	}
	n, err := x.WithdrawList(ctx, stan, id)
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if got := keys(x.audited(ApprovalWithdrawn)[0]); got != b+"<nil><nil>" {
		t.Errorf("%s", got)
	}
}

// A key whose serial number or host name a machine in the fleet has is looked
// at, also if it has not asked.
func TestListSameAsMember(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	first, second := client(t, x.Store), client(t, x.Store)
	_, _, err := x.ApproveList(ctx, stan, x.list(key(first, "S1", "lab-1")), "", nil)
	noErr(t, err)
	if h, _ := x.ask(first, api.Machine{Hostname: "lab-1", Serial: "S1"}); h == nil {
		t.Fatal("not admitted")
	}
	res, err := x.CheckList(ctx, x.list(key(second, "S1", "lab-1.example.org")))
	noErr(t, err)
	if r := res.Rows[0]; r.Outcome != approvals.Look || kinds(r.Warnings) != approvals.WarnHostname+" "+approvals.WarnSerial {
		t.Errorf("%s %+v", r.Outcome, r.Warnings)
	}
}

// A machine that asked joins now only if its request is open; otherwise at
// its next one.
func TestListOpenRequest(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	open, lapsed := client(t, x.Store), client(t, x.Store)
	x.ask(lapsed, api.Machine{Hostname: "lapsed"})
	x.at = x.at.Add(20 * time.Minute)
	_, sig := x.ask(open, api.Machine{Hostname: "open"})
	l := x.list(key(open, "", ""), key(lapsed, "", ""))
	res, err := x.CheckList(ctx, l)
	noErr(t, err)
	if res.Rows[0].Outcome != approvals.Ready || res.Rows[1].Outcome != approvals.Asked || res.Approves() != 2 {
		t.Fatalf("%+v", res.Counts)
	}
	_, _, err = x.ApproveList(ctx, stan, l, res.Token, nil)
	noErr(t, err)
	if x.status(sig) != oauth2.DeviceAuthorizeStatusApproved {
		t.Error("the open request was not approved")
	}
	if _, err := x.HostByThumbprint(ctx, lapsed); !errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
	if h, _ := x.ask(lapsed, api.Machine{Hostname: "lapsed"}); h == nil {
		t.Error("not admitted at its next request")
	}
}
