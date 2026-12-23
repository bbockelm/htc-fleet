// Package fleetclient reads htc-fleetd as a person, from the command line. It
// gets an access token with the device authorization grant (RFC 8628), which
// the person approves in a browser where they are signed in, and keeps it in
// a file that only they may read.
package fleetclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/api"
)

// Error is an answer that is not a success.
type Error struct {
	Status int
	api.ErrorResponse
}

func (e *Error) Error() string {
	if e.Description != "" {
		return e.Description
	}
	if e.ErrorResponse.Error != "" {
		return e.ErrorResponse.Error
	}
	return fmt.Sprintf("the service answered %d", e.Status)
}

// Errors of LogIn and of reading.
var (
	ErrDenied    = errors.New("the request was refused in the browser")
	ErrExpired   = errors.New("nobody approved the request in time")
	ErrLoggedOut = errors.New("the login has expired or no longer works; log in again")
)

// Login is an access token for a service.
type Login struct {
	Service     string    `json:"service"`
	AccessToken string    `json:"access_token"`
	Expires     time.Time `json:"expires"`
}

// Live reports whether the token has not expired.
func (l *Login) Live(now time.Time) bool { return now.Before(l.Expires) }

// Prompt is what the person must do in the browser.
type Prompt struct {
	URL     string // with the code in it
	Page    string // without
	Code    string
	Expires time.Time
}

// Device logs in with the device grant.
type Device struct {
	HTTP *http.Client
	// Wait waits between polls; nil for time.After.
	Wait func(ctx context.Context, d time.Duration) error
}

// Service checks a service's base URL and returns it in the form that the
// service calls itself.
func Service(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%q is not the address of a service, such as https://fleet.example.org", raw)
	}
	if u.Scheme == "http" && !loopback(u.Hostname()) {
		return "", fmt.Errorf("%q is not https; a token is sent only over https, or to this machine", raw)
	}
	return u.String(), nil
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

type metadata struct {
	Issuer string `json:"issuer"`
	Device string `json:"device_authorization_endpoint"`
	Token  string `json:"token_endpoint"`
}

type deviceResponse struct {
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	URI        string `json:"verification_uri"`
	URIFull    string `json:"verification_uri_complete"`
	ExpiresIn  int    `json:"expires_in"`
	Interval   int    `json:"interval"`
}

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
}

// LogIn asks the service for a token, shows the person where to approve it,
// and waits for the answer.
func (d *Device) LogIn(ctx context.Context, service string, show func(Prompt)) (*Login, error) {
	service, err := Service(service)
	if err != nil {
		return nil, err
	}
	var m metadata
	if err := d.do(ctx, http.MethodGet, service+api.MetadataPath, nil, &m); err != nil {
		return nil, fmt.Errorf("reading the service's metadata: %w", err)
	}
	if m.Issuer != service {
		return nil, fmt.Errorf("the service calls itself %q, not %q; use that address", m.Issuer, service)
	}
	for _, e := range []string{m.Device, m.Token} {
		if !strings.HasPrefix(e, service+"/") {
			return nil, fmt.Errorf("the service's endpoint %q is not on the service", e)
		}
	}
	var dr deviceResponse
	if err := d.do(ctx, http.MethodPost, m.Device, url.Values{"client_id": {api.PersonClientID}, "scope": {api.ScopePerson}}, &dr); err != nil {
		return nil, err
	}
	start := time.Now()
	expires := start.Add(time.Duration(dr.ExpiresIn) * time.Second)
	show(Prompt{URL: dr.URIFull, Page: dr.URI, Code: dr.UserCode, Expires: expires})
	interval := max(time.Duration(dr.Interval)*time.Second, time.Second)
	form := url.Values{"grant_type": {api.GrantDevice}, "device_code": {dr.DeviceCode}, "client_id": {api.PersonClientID}}
	for {
		if err := d.wait(ctx, interval); err != nil {
			return nil, err
		}
		var tr tokenResponse
		asked := time.Now()
		err := d.do(ctx, http.MethodPost, m.Token, form, &tr)
		e, isAnswer := errors.AsType[*Error](err)
		switch {
		case err == nil:
			if !strings.EqualFold(tr.TokenType, "Bearer") || tr.AccessToken == "" {
				return nil, errors.New("the service sent no bearer token")
			}
			return &Login{Service: service, AccessToken: tr.AccessToken, Expires: asked.Add(time.Duration(tr.ExpiresIn) * time.Second)}, nil
		case !isAnswer:
			return nil, err
		case e.ErrorResponse.Error == "authorization_pending":
		case e.ErrorResponse.Error == "slow_down":
			interval += 5 * time.Second
		case e.ErrorResponse.Error == "access_denied":
			return nil, ErrDenied
		case e.ErrorResponse.Error == "expired_token":
			return nil, ErrExpired
		default:
			return nil, err
		}
	}
}

func (d *Device) wait(ctx context.Context, interval time.Duration) error {
	if d.Wait != nil {
		return d.Wait(ctx, interval)
	}
	t := time.NewTimer(interval)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Device) do(ctx context.Context, method, u string, form url.Values, out any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return send(d.HTTP, req, out)
}

// send sends a request and reads a JSON answer, or returns *Error. It follows
// a redirect only to the same scheme, host and port: a request may carry a
// token, which goes nowhere else.
func send(c *http.Client, req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	if c == nil {
		c = http.DefaultClient
	}
	same := *c
	same.CheckRedirect = sameOrigin
	resp, err := same.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		// What is left is read, so that the connection is used again.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode >= 300 {
		e := &Error{Status: resp.StatusCode}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e.ErrorResponse)
		return e
	}
	if w, ok := out.(io.Writer); ok {
		_, err := io.Copy(w, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ErrRedirect is returned for a redirect to another scheme, host or port.
var ErrRedirect = errors.New("the service redirected to another address")

func sameOrigin(req *http.Request, via []*http.Request) error {
	first := via[0].URL
	switch {
	case len(via) >= 10:
		return errors.New("the service redirected 10 times")
	case req.URL.Scheme != first.Scheme || !strings.EqualFold(req.URL.Host, first.Host):
		return fmt.Errorf("%w: %s", ErrRedirect, req.URL.Redacted())
	}
	return nil
}

// Reader reads machines with a login.
type Reader struct {
	HTTP  *http.Client
	Login *Login
}

func (c *Reader) get(ctx context.Context, path string, query url.Values, out any) error {
	u := c.Login.Service + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Login.AccessToken)
	err = send(c.HTTP, req, out)
	if e, ok := errors.AsType[*Error](err); ok && e.Status == http.StatusUnauthorized {
		return ErrLoggedOut
	}
	return err
}

// Machines lists the machines that the person may see: their own, or all for
// staff unless mine.
func (c *Reader) Machines(ctx context.Context, mine bool) ([]api.MachineSummary, error) {
	q := url.Values{}
	if mine {
		q.Set("mine", "1")
	}
	var out api.MachineList
	return out.Machines, c.get(ctx, api.MachinesPath, q, &out)
}

// Machine reads one machine.
func (c *Reader) Machine(ctx context.Context, id string) (*api.MachineDetail, error) {
	var out api.MachineDetail
	if err := c.get(ctx, api.MachinesPath+"/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Find finds a machine by its id, or by its name or hostname if only one has
// it.
func (c *Reader) Find(ctx context.Context, name string) (*api.MachineDetail, error) {
	all, err := c.Machines(ctx, false)
	if err != nil {
		return nil, err
	}
	var found []api.MachineSummary
	for _, m := range all {
		if m.ID == name {
			return c.Machine(ctx, m.ID)
		}
		if strings.EqualFold(m.Label, name) || strings.EqualFold(m.Hostname, name) {
			found = append(found, m)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("you may see no machine called %q", name)
	case 1:
		return c.Machine(ctx, found[0].ID)
	}
	ids := make([]string, len(found))
	for i, m := range found {
		ids[i] = m.ID
	}
	return nil, fmt.Errorf("%d machines are called %q; give one of their ids: %s", len(found), name, strings.Join(ids, ", "))
}

// LogQuery chooses lines of a log.
type LogQuery struct {
	Source string
	Tail   int       // the last lines; 0 for the service's page size
	Since  time.Time // zero for no limit
}

func (q LogQuery) values() url.Values {
	v := url.Values{"source": {q.Source}}
	if q.Tail > 0 {
		v.Set("tail", strconv.Itoa(q.Tail))
	}
	if !q.Since.IsZero() {
		v.Set("since", q.Since.UTC().Format(time.RFC3339))
	}
	return v
}

// Logs reads the last lines of a machine's log.
func (c *Reader) Logs(ctx context.Context, id string, q LogQuery) (*api.LogPage, error) {
	var out api.LogPage
	if err := c.get(ctx, api.MachinesPath+"/"+url.PathEscape(id)+"/logs", q.values(), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Download writes all lines of a log as text, from q.Since.
func (c *Reader) Download(ctx context.Context, id string, q LogQuery, w io.Writer) error {
	return c.get(ctx, api.MachinesPath+"/"+url.PathEscape(id)+"/logs/download", q.values(), w)
}
