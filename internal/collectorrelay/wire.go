package collectorrelay

import (
	"context"
	"strings"

	"github.com/htcondor/cedar/message"
)

// rawAd is a ClassAd as it came off the wire: its "Attr = Value" expressions,
// MyType and TargetType among them, exactly as the sender wrote them. It is
// passed on as it came, private attributes included, and never parsed.
type rawAd []string

// readAd reads one ad from msg.
func readAd(ctx context.Context, msg *message.Message) (rawAd, error) {
	text, err := msg.GetClassAdRaw(ctx)
	if err != nil {
		return nil, err
	}
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return rawAd{}, nil
	}
	return strings.Split(text, "\n"), nil
}

// put writes the ad to msg. MyType and TargetType go as expressions, which a
// collector reads as it reads them from the type fields, left empty.
func (a rawAd) put(ctx context.Context, msg *message.Message) error {
	return msg.PutClassAdRaw(ctx, a, "", "")
}

// attr returns the expression of the attribute name, as it was written: a
// string's quotes and escapes included; "" if the ad has none. The last of
// several wins, as it does when HTCondor reads the ad.
func (a rawAd) attr(name string) string {
	var value string
	for _, e := range a {
		n, v, ok := strings.Cut(e, "=")
		if ok && strings.EqualFold(strings.TrimSpace(n), name) {
			value = strings.TrimSpace(v)
		}
	}
	return value
}

// private reports whether the ad has an attribute that HTCondor keeps secret,
// such as a claim id.
func (a rawAd) private() bool {
	for _, e := range a {
		if n, _, ok := strings.Cut(e, "="); ok && message.ClassAdAttributeIsPrivateAny(strings.TrimSpace(n)) {
			return true
		}
	}
	return false
}
