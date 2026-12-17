package server

import (
	"errors"
	"net/http"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/approvals"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// Lists of machines whose keys staff know from elsewhere, such as a device
// management service, let those machines join without a person beside each.

// maxListBody is the largest request with a list in it.
const maxListBody = approvals.MaxBytes + maxWebBody

// webListIn is a list as a page sends it: the text of the file, and what
// staff say about it.
type webListIn struct {
	Group   string    `json:"group"`
	Source  string    `json:"source"`
	Profile string    `json:"profile"`
	Expires time.Time `json:"expires"`
	CSV     string    `json:"csv"`
	Token   string    `json:"token,omitempty"` // of the check that a person saw
	// Accept are keys that the check has looked at, which the person chose
	// to approve one by one.
	Accept []string `json:"accept,omitempty"`
}

// webContact is what the service knows of a key from its requests.
type webContact struct {
	Machine   api.Machine `json:"machine"`
	FirstSeen time.Time   `json:"first_seen"`
	FirstFrom string      `json:"first_from"`
	LastSeen  time.Time   `json:"last_seen"`
	LastFrom  string      `json:"last_from"`
	Requests  int         `json:"requests"`
	Open      bool        `json:"open"`       // it waits for an answer now
	RefusedAt *time.Time  `json:"refused_at"` // when a person last turned it down
}

func contactOf(c *approvals.Contact) *webContact {
	if c == nil {
		return nil
	}
	return &webContact{c.Machine, c.First, c.FirstFrom, c.Last, c.LastFrom, c.Requests, c.Open, timeOrNil(c.Refused)}
}

type webListRow struct {
	api.ApprovedKey
	Outcome  approvals.Outcome   `json:"outcome"`
	Warnings []approvals.Warning `json:"warnings"`
	Contact  *webContact         `json:"contact"`
	Member   string              `json:"machine_id,omitempty"`
}

type webListCheck struct {
	Group   string                    `json:"group"`
	Source  string                    `json:"source"`
	Profile string                    `json:"profile"`
	Expires time.Time                 `json:"expires"`
	Rows    []webListRow              `json:"rows"`
	Counts  map[approvals.Outcome]int `json:"counts"`
	Others  int                       `json:"others"` // waiting machines that are not on it
	Unused  []string                  `json:"unused_columns"`
	Token   string                    `json:"token"`
}

func checkOut(res *approvals.Result, unused []string) webListCheck {
	l := res.List
	out := webListCheck{Group: l.Group, Source: l.Source, Profile: l.Profile, Expires: l.Expires, Rows: []webListRow{},
		Counts: res.Counts, Others: res.Others, Unused: unused, Token: res.Token}
	if out.Unused == nil {
		out.Unused = []string{}
	}
	for _, r := range res.Rows {
		row := webListRow{ApprovedKey: r.ApprovedKey, Outcome: r.Outcome, Warnings: r.Warnings, Contact: contactOf(r.Contact)}
		if r.Member != nil {
			row.Member = r.Member.ID
		}
		out.Rows = append(out.Rows, row)
	}
	return out
}

// readList reads a list that a page sent, or answers.
func (s *Server) readList(w http.ResponseWriter, r *http.Request) (*webListIn, *approvals.List, []string) {
	var in webListIn
	if !webReadLimit(w, r, &in, maxListBody) {
		return nil, nil, nil
	}
	keys, unused, err := approvals.Parse([]byte(in.CSV))
	if err != nil {
		webError(w, http.StatusUnprocessableEntity, "bad_list", err.Error()+".")
		return nil, nil, nil
	}
	l := &approvals.List{Group: cleanText(in.Group, approvals.MaxText), Source: cleanText(in.Source, approvals.MaxText),
		Profile: in.Profile, Expires: in.Expires, Keys: keys}
	if snap := s.snapshot(); snap == nil || snap.Profiles[l.Profile] == nil {
		webError(w, http.StatusUnprocessableEntity, "no_profile", "There is no such profile.")
		return nil, nil, nil
	}
	if err := l.Validate(time.Now()); err != nil {
		webError(w, http.StatusUnprocessableEntity, "bad_list", "The list cannot be used: "+err.Error()+".")
		return nil, nil, nil
	}
	return &in, l, unused
}

// webCheckList says what approving a list would do, and changes nothing.
func (s *Server) webCheckList(w http.ResponseWriter, r *http.Request, _ *request) {
	_, l, unused := s.readList(w, r)
	if l == nil {
		return
	}
	res, err := s.store.CheckList(r.Context(), l)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, checkOut(res, unused))
}

// webApproveList approves a list, if it still means what the person saw.
func (s *Server) webApproveList(w http.ResponseWriter, r *http.Request, q *request) {
	in, l, unused := s.readList(w, r)
	if l == nil {
		return
	}
	if in.Token == "" {
		webError(w, http.StatusBadRequest, "bad_request", "Check the list before approving it.")
		return
	}
	id, res, err := s.store.ApproveList(r.Context(), q.actor(), l, in.Token, in.Accept)
	if _, ok := errors.AsType[store.NotLookError](err); ok {
		webError(w, http.StatusUnprocessableEntity, "not_look", "Only machines that need a look can be approved one by one.")
		return
	}
	if changed, ok := errors.AsType[store.ChangedError](err); ok {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "changed",
			"message": "Machines changed while you looked. Look at the list again before you approve it.", "check": checkOut(changed.Now, unused)})
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if id == "" {
		webError(w, http.StatusUnprocessableEntity, "nothing", "Nothing on the list can be approved.")
		return
	}
	n := res.Approves() + len(in.Accept)
	s.log.Info("a list of machines was approved", "list", id, "by", q.session.Principal, "machines", n)
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "approved": n})
}

type webList struct {
	ID        string    `json:"id"`
	Group     string    `json:"group"`
	Source    string    `json:"source"`
	Profile   string    `json:"profile"`
	By        string    `json:"by"`
	Principal string    `json:"principal"`
	ByWho     webPerson `json:"by_person"`
	CreatedAt time.Time `json:"created_at"`
	Expires   time.Time `json:"expires"`
	Used      int       `json:"used"`
	Unused    int       `json:"unused"`
	Expired   int       `json:"expired"`
	Withdrawn int       `json:"withdrawn"`
}

func listOut(l *store.ApprovalList, who people, q *request) webList {
	return webList{l.ID, l.Group, l.Source, l.Profile, display(l.By.Name, l.By.Principal), l.By.Principal, who.show(q, l.By.Principal, l.By.Name),
		l.CreatedAt, l.ExpiresAt, l.Used, l.Unused, l.Expired, l.Withdrawn}
}

func (s *Server) webLists(w http.ResponseWriter, r *http.Request, q *request) {
	lists, err := s.store.ApprovalLists(r.Context())
	var who people
	if err == nil {
		principals := []string{}
		for _, l := range lists {
			principals = append(principals, l.By.Principal)
		}
		who, err = s.people(r.Context(), principals...)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	out := []webList{}
	for _, l := range lists {
		out = append(out, listOut(l, who, q))
	}
	writeJSON(w, http.StatusOK, map[string]any{"lists": out})
}

// webListKey is an entry of a list, and what became of it.
type webListKey struct {
	api.ApprovedKey
	// State is "used", "waiting", "refused", "expired", "withdrawn" or
	// "moved".
	State        string      `json:"state"`
	MovedTo      string      `json:"moved_to,omitempty"` // the list that took it
	UsedAt       *time.Time  `json:"used_at"`
	MachineID    string      `json:"machine_id,omitempty"`
	MachineLabel string      `json:"machine_label,omitempty"`
	WithdrawnAt  *time.Time  `json:"withdrawn_at"`
	Contact      *webContact `json:"contact"`
	// Disagrees says where the machine with the key is not what the list
	// has, so that it waits for a person.
	Disagrees []string `json:"disagrees"`
}

func (s *Server) webListDetail(w http.ResponseWriter, r *http.Request, q *request) {
	l, err := s.store.ApprovalList(r.Context(), r.PathValue("list"))
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "There is no such list.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	var ids []string
	for _, k := range l.Keys {
		if k.HostID != "" {
			ids = append(ids, k.HostID)
		}
	}
	labels, err := s.store.Labels(r.Context(), ids)
	var who people
	if err == nil {
		who, err = s.people(r.Context(), l.By.Principal)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	expired := !l.ExpiresAt.After(time.Now())
	keys := []webListKey{}
	for _, k := range l.Keys {
		out := webListKey{ApprovedKey: k.ApprovedKey, State: "waiting", UsedAt: timeOrNil(k.UsedAt), MachineID: k.HostID,
			MachineLabel: labels[k.HostID], WithdrawnAt: timeOrNil(k.WithdrawnAt), MovedTo: k.MovedTo, Contact: contactOf(k.Contact), Disagrees: []string{}}
		switch {
		case !k.UsedAt.IsZero():
			out.State = "used"
		case k.MovedTo != "":
			out.State = "moved"
		case !k.WithdrawnAt.IsZero():
			out.State = "withdrawn"
		case expired:
			out.State = "expired"
		case k.Refused:
			out.State = "refused"
		}
		if k.Contact != nil && out.State != "used" {
			out.Disagrees = append(out.Disagrees, approvals.Disagreements(&k.Key, k.Contact.Machine)...)
		}
		keys = append(keys, out)
	}
	writeJSON(w, http.StatusOK, map[string]any{"list": listOut(l, who, q), "keys": keys})
}

func (s *Server) webWithdrawList(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct{}
	if !webRead(w, r, &in) {
		return
	}
	n, err := s.store.WithdrawList(r.Context(), q.actor(), r.PathValue("list"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		webError(w, http.StatusNotFound, "not_found", "There is no such list.")
		return
	case errors.Is(err, store.ErrState):
		webError(w, http.StatusConflict, "changed", "Every machine on the list has joined, or the list has ended. Reload the page.")
		return
	case err != nil:
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"withdrawn": n})
}

// webWithdrawKey takes one machine off a list.
func (s *Server) webWithdrawKey(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Thumbprint string `json:"thumbprint"`
	}
	if !webRead(w, r, &in) {
		return
	}
	if in.Thumbprint == "" {
		webError(w, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	err := s.store.WithdrawKey(r.Context(), q.actor(), r.PathValue("list"), in.Thumbprint)
	switch {
	case errors.Is(err, store.ErrNotFound):
		webError(w, http.StatusNotFound, "not_found", "There is no such list.")
		return
	case errors.Is(err, store.ErrState):
		webError(w, http.StatusConflict, "changed", "The machine has joined or is no longer on the list. Reload the page.")
		return
	case err != nil:
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}
