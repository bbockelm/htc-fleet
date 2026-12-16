package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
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
	listID, res, err := x.ApproveList(ctx, stan, x.list(key(id, "C02X1", "lab-1.example.edu")), "")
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
	later, res, err := x.ApproveList(ctx, stan, x.list(key(id, "", "")), "")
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
	listID, _, err := x.ApproveList(ctx, stan, x.list(key(bySerial, "C02X1", ""), key(byName, "", "lab-2.example.edu")), "")
	noErr(t, err)
	for id, m := range map[string]api.Machine{
		bySerial: {Hostname: "lab-1", Serial: "c02x1"},
		byName:   {Hostname: "lab-2", Serial: "C02X2"},
	} {
		h, sig := x.ask(id, m)
		if h != nil || x.status(sig) != oauth2.DeviceAuthorizeStatusNew {
			t.Errorf("%s: %+v", m.Hostname, h)
		}
		k, err := x.Known(ctx)
		noErr(t, err)
		if w := k.Warnings(id); len(w) != 1 || w[0].Kind != approvals.WarnList {
			t.Errorf("%s: %+v", m.Hostname, w)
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
	if _, _, err := x.ApproveList(ctx, stan, l, "another token"); !errors.As(err, new(ChangedError)) {
		t.Errorf("%v", err)
	}
	listID, _, err := x.ApproveList(ctx, stan, l, res.Token)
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
	expiring, _, err := x.ApproveList(ctx, stan, l, "")
	noErr(t, err)
	gone, _, err := x.ApproveList(ctx, stan, x.list(key(withdrawn, "", "")), "")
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
