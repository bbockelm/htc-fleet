package store

import (
	"context"
	"crypto/mldsa"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"authelia.com/provider/oauth2"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// client registers a new key and returns the client's id.
func client(t *testing.T, s *Store) string {
	t.Helper()
	key, err := release.GenerateKey()
	noErr(t, err)
	id := api.KeyThumbprint(key.PublicKey())
	testKeys.Store(id, key.PublicKey())
	registerAgain(t, s, id)
	return id
}

// testKeys are the public keys that client made, by thumbprint.
var testKeys sync.Map

// registerAgain registers a key that client made, as its host does when the
// service has forgotten it.
func registerAgain(t *testing.T, s *Store, id string) {
	t.Helper()
	pub, ok := testKeys.Load(id)
	if !ok {
		t.Fatalf("no key %s", id)
	}
	_, err := s.RegisterClient(t.Context(), pub.(*mldsa.PublicKey), Source{Address: "192.0.2.1", Networks: []string{"192.0.2.1"}},
		EnrollLimits{MaxPerSource: 5, MaxTotal: 5})
	noErr(t, err)
}

// deviceCode stores a request of a client under a signature.
func deviceCode(t *testing.T, s *Store, id, signature string) oauth2.DeviceAuthorizeRequester {
	t.Helper()
	c, err := s.OAuth().GetClient(t.Context(), id)
	noErr(t, err)
	r := oauth2.NewDeviceAuthorizeRequest()
	r.ID, r.Client, r.Session = signature, c, &oauth2.DefaultSession{}
	r.UserCodeSignature = "user " + signature
	r.Session.SetExpiresAt(oauth2.DeviceCode, time.Now().Add(time.Hour))
	noErr(t, s.OAuth().CreateDeviceCodeSession(t.Context(), signature, r))
	return r
}

// once runs fn many times at once, and requires that one succeeds and the
// others fail with want.
func once(t *testing.T, want error, fn func(i int) error) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make([]error, 20)
	for i := range errs {
		wg.Go(func() { errs[i] = fn(i) })
	}
	wg.Wait()
	n := 0
	for _, err := range errs {
		if err == nil {
			n++
		} else if !errors.Is(err, want) {
			t.Errorf("%v", err)
		}
	}
	if n != 1 {
		t.Errorf("%d succeeded", n)
	}
}

func TestDeviceCodeStates(t *testing.T) {
	s := open(t)
	o, ctx := s.OAuth(), t.Context()
	r := deviceCode(t, s, client(t, s), "a")
	once(t, oauth2.ErrUserCodeClaimed, func(i int) error { return o.ClaimDeviceCodeSession(ctx, "a", strconv.Itoa(i)) })
	once(t, oauth2.ErrDeviceAuthorizeDecided, func(i int) error {
		d := oauth2.NewDeviceAuthorizeRequest()
		d.Client, d.Session = r.GetClient(), r.GetSession()
		d.SetStatus([]oauth2.DeviceAuthorizeStatus{oauth2.DeviceAuthorizeStatusApproved, oauth2.DeviceAuthorizeStatusDenied}[i%2])
		return o.DecideDeviceCodeSession(ctx, "a", d)
	})
	if err := o.ClaimDeviceCodeSession(ctx, "a", "late"); !errors.Is(err, oauth2.ErrDeviceAuthorizeDecided) {
		t.Errorf("a claim after the answer: %v", err)
	}
	once(t, oauth2.ErrInvalidatedDeviceCode, func(int) error { return o.InvalidateDeviceCodeSession(ctx, "a") })
	if d, err := o.GetDeviceCodeSession(ctx, "a", nil); !errors.Is(err, oauth2.ErrInvalidatedDeviceCode) || d == nil {
		t.Errorf("%v %v", d, err)
	}
	for _, err := range []error{o.ClaimDeviceCodeSession(ctx, "x", "p"), o.DecideDeviceCodeSession(ctx, "x", r), o.InvalidateDeviceCodeSession(ctx, "x")} {
		if !errors.Is(err, oauth2.ErrNotFound) {
			t.Errorf("an unknown code: %v", err)
		}
	}
	// A poll changes nothing but the times of polls.
	b := deviceCode(t, s, r.GetClient().GetID(), "b")
	b.SetStatus(oauth2.DeviceAuthorizeStatusApproved)
	b.SetLastChecked(time.Now())
	noErr(t, o.UpdateDeviceCodeSessionPolling(ctx, "b", b))
	if d, err := o.GetDeviceCodeSession(ctx, "b", nil); err != nil || d.GetStatus() != oauth2.DeviceAuthorizeStatusNew || d.GetLastChecked().IsZero() {
		t.Errorf("%+v %v", d, err)
	}
}

// An approval counts only while there is a host, also one that waits for
// staff: that one gets its tokens, and the API holds it back.
func TestApprovalNeedsHost(t *testing.T) {
	s := open(t)
	o, ctx := s.OAuth(), t.Context()
	id := client(t, s)
	r := deviceCode(t, s, id, "a")
	ApproveRequest(r, time.Time{})
	noErr(t, o.DecideDeviceCodeSession(ctx, "a", r))
	status := func(want oauth2.DeviceAuthorizeStatus) {
		t.Helper()
		if d, err := o.GetDeviceCodeSession(ctx, "a", nil); err != nil || d.GetStatus() != want {
			t.Errorf("%v %v, want %v", d.GetStatus(), err, want)
		}
	}
	status(oauth2.DeviceAuthorizeStatusDenied)
	h, err := s.Claim(ctx, Actor{Principal: "p"}, &Enrollment{ClientID: id}, "l", "p", false)
	noErr(t, err)
	status(oauth2.DeviceAuthorizeStatusApproved)
	noErr(t, s.ApproveHost(ctx, Actor{Principal: "stan"}, h.ID))
	status(oauth2.DeviceAuthorizeStatusApproved)
	noErr(t, s.Revoke(ctx, Actor{Principal: "stan"}, h.ID))
	status(oauth2.DeviceAuthorizeStatusDenied)
}

func TestAssertionsAreUsedOnce(t *testing.T) {
	s := open(t)
	o, ctx := s.OAuth(), t.Context()
	exp := time.Now().Add(time.Minute)
	noErr(t, o.ClientAssertionJWTValid(ctx, "a", "1"))
	once(t, oauth2.ErrJTIKnown, func(int) error { return o.SetClientAssertionJWT(ctx, "a", "1", exp) })
	if err := o.ClientAssertionJWTValid(ctx, "a", "1"); !errors.Is(err, oauth2.ErrJTIKnown) {
		t.Errorf("%v", err)
	}
	noErr(t, o.SetClientAssertionJWT(ctx, "b", "1", exp)) // another client's
}

// A transaction within another can be undone alone, and goes with the outer
// one.
func TestNestedTransactions(t *testing.T) {
	s := open(t)
	label := func(ctx context.Context, text string) error {
		return s.Audit(ctx, Service, MachineRenamed, "", text, nil)
	}
	texts := func() (out string) {
		log, err := s.AuditLog(t.Context(), AuditFilter{Limit: 100})
		noErr(t, err)
		for _, e := range log {
			out = e.Detail + out
		}
		return out
	}
	no := errors.New("no")
	noErr(t, s.InTx(t.Context(), func(ctx context.Context) error {
		noErr(t, label(ctx, "a"))
		if err := s.InTx(ctx, func(ctx context.Context) error { return errors.Join(label(ctx, "b"), no) }); !errors.Is(err, no) {
			t.Errorf("%v", err)
		}
		if err := s.InTx(ctx, func(ctx context.Context) error { return label(ctx, "c") }); err != nil {
			t.Error(err)
		}
		return label(ctx, "d")
	}))
	if got := texts(); got != "acd" {
		t.Errorf("%q", got)
	}
	if err := s.InTx(t.Context(), func(ctx context.Context) error {
		return errors.Join(s.InTx(ctx, func(ctx context.Context) error { return label(ctx, "e") }), no)
	}); !errors.Is(err, no) {
		t.Errorf("%v", err)
	}
	if got := texts(); got != "acd" {
		t.Errorf("%q", got)
	}
}
