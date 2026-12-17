package server

import (
	"context"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// webPerson is somebody as pages show them. Only the principal identifies
// them; the name, the address and the eduPersonPrincipalName are labels, which
// repeat or pass to somebody else.
type webPerson struct {
	Principal string `json:"principal,omitempty"`
	Name      string `json:"name,omitempty"`
	Email     string `json:"email,omitempty"`
	EPPN      string `json:"eppn,omitempty"`
}

// people are those who signed in, by principal.
type people map[string]*store.Person

func (s *Server) people(ctx context.Context, principals ...string) (people, error) {
	return s.store.People(ctx, principals)
}

// show is somebody as q may see them. Only staff see what identifies others;
// anybody else sees only their name. name is the one recorded with what is
// shown, if there is one.
func (p people) show(q *request, principal, name string) webPerson {
	if principal == "" {
		return webPerson{Name: name}
	}
	out := webPerson{Principal: principal, Name: name}
	if who := p[principal]; who != nil {
		if out.Name == "" {
			out.Name = who.Name
		}
		out.Email, out.EPPN = who.Email, who.EPPN
	}
	if !q.staff && (q.session == nil || q.session.Principal != principal) {
		return webPerson{Name: display(out.Name, "somebody")}
	}
	return out
}
