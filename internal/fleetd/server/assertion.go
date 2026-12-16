package server

import (
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/bbockelm/htc-zygote/api"
)

// Limits on an assertion.
const (
	maxAssertionLife = 5 * time.Minute
	clockSkew        = 30 * time.Second
	maxJTI           = 200
)

// assertion is a decoded private_key_jwt. Nothing in it may be trusted before
// verify succeeds.
type assertion struct {
	signed    string
	signature []byte
	alg       string

	Issuer    string          `json:"iss"`
	Subject   string          `json:"sub"`
	Audience  json.RawMessage `json:"aud"`
	Expires   float64         `json:"exp"`
	NotBefore float64         `json:"nbf"`
	ID        string          `json:"jti"`
}

var errAssertion = errors.New("the assertion is not a JWT")

func parseAssertion(raw string) (*assertion, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errAssertion
	}
	var dec [3][]byte
	for i, p := range parts {
		b, err := base64.RawURLEncoding.Strict().DecodeString(p)
		if err != nil {
			return nil, errAssertion
		}
		dec[i] = b
	}
	var header struct {
		Alg  string          `json:"alg"`
		Typ  string          `json:"typ"`
		Crit json.RawMessage `json:"crit"`
	}
	if json.Unmarshal(dec[0], &header) != nil || header.Crit != nil || (header.Typ != "" && !strings.EqualFold(header.Typ, "JWT")) {
		return nil, errAssertion
	}
	a := &assertion{signed: parts[0] + "." + parts[1], signature: dec[2], alg: header.Alg}
	if json.Unmarshal(dec[1], a) != nil {
		return nil, errAssertion
	}
	return a, nil
}

// verify checks an assertion made for audience with the key whose raw public
// half is given. The caller must
// still refuse an ID that it has seen before expiry.
func (a *assertion) verify(raw []byte, audience string, now time.Time) error {
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA87(), raw)
	if err != nil {
		return err
	}
	thumb := api.KeyThumbprint(pub)
	switch {
	case a.alg != api.AssertionAlg:
		return errors.New("the assertion's alg must be " + api.AssertionAlg)
	case mldsa.Verify(pub, []byte(a.signed), a.signature, nil) != nil:
		return errors.New("the assertion's signature is wrong")
	case a.Issuer != thumb || a.Subject != thumb:
		return errors.New("iss and sub must be the key's thumbprint")
	case !a.isFor(audience):
		return errors.New("aud must be " + audience)
	case a.ID == "" || len(a.ID) > maxJTI:
		return errors.New("the assertion needs a jti of at most 200 bytes")
	}
	t := float64(now.UnixMilli()) / 1000
	skew := clockSkew.Seconds()
	switch {
	case a.Expires <= t-skew:
		return errors.New("the assertion has expired; check the machine's clock")
	case a.Expires > t+maxAssertionLife.Seconds()+skew:
		return errors.New("exp must be at most five minutes away; check the machine's clock")
	case a.NotBefore > t+skew:
		return errors.New("the assertion is not valid yet; check the machine's clock")
	}
	return nil
}

// isFor accepts aud as a string, or as a list of that string alone.
func (a *assertion) isFor(audience string) bool {
	var one string
	if json.Unmarshal(a.Audience, &one) == nil {
		return one == audience
	}
	var list []string
	return json.Unmarshal(a.Audience, &list) == nil && len(list) == 1 && list[0] == audience
}

// useUntil is when the assertion's ID may be forgotten.
func (a *assertion) useUntil() time.Time {
	return time.Unix(int64(a.Expires)+1, 0).Add(clockSkew)
}
