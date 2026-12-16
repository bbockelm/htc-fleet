package api

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ApprovedKeys is a group of hosts that may enroll without a person beside
// each of them, because an administrator knows their keys from elsewhere, such
// as the inventory of a device management service. Nothing in it is secret. What
// the service itself shows about waiting hosts is not such a place.
type ApprovedKeys struct {
	Group   string        `json:"group"`   // such as "Lab 120"; for people
	Source  string        `json:"source"`  // where the thumbprints were read, such as "Jamf inventory"; for people
	Profile string        `json:"profile"` // what the hosts will run
	Expires time.Time     `json:"expires"` // a key not used by then must be approved again
	Keys    []ApprovedKey `json:"keys"`
}

// ApprovedKey admits one host, once.
type ApprovedKey struct {
	Thumbprint string `json:"thumbprint"` // KeyThumbprint of the host's key
	// Serial is the Machine.Serial that belongs to the key, if it is known. A
	// host that names another one waits for a person.
	Serial string `json:"serial,omitempty"`
	// Hostname is the same for Machine.Hostname, regardless of case.
	Hostname string `json:"hostname,omitempty"`
	Label    string `json:"label,omitempty"` // the host's name; its hostname if empty
}

// Limits of ApprovedKeys.
const (
	MaxApprovedKeys     = 1000
	MaxApprovalLifetime = 90 * 24 * time.Hour
)

// Validate reports whether a is well formed and has not expired.
func (a *ApprovedKeys) Validate(now time.Time) error {
	switch {
	case a.Group == "" || a.Source == "" || a.Profile == "":
		return errors.New("group, source and profile are required")
	case !a.Expires.After(now) || a.Expires.Sub(now) > MaxApprovalLifetime:
		return fmt.Errorf("expires must be within the next %d days", MaxApprovalLifetime/(24*time.Hour))
	case len(a.Keys) == 0 || len(a.Keys) > MaxApprovedKeys:
		return fmt.Errorf("%d keys, want 1 to %d", len(a.Keys), MaxApprovedKeys)
	}
	keys, serials := map[string]bool{}, map[string]bool{}
	for _, k := range a.Keys {
		sum, err := base64.RawURLEncoding.Strict().DecodeString(k.Thumbprint)
		if err != nil || len(sum) != 32 {
			return fmt.Errorf("%q is not a key's thumbprint", k.Thumbprint)
		}
		if keys[k.Thumbprint] || k.Serial != "" && serials[k.Serial] {
			return fmt.Errorf("key %s or its serial number is repeated", k.Thumbprint)
		}
		keys[k.Thumbprint], serials[k.Serial] = true, true
	}
	return nil
}

// Admits reports whether a host with this key, describing itself as m, is let
// in by k.
func (k *ApprovedKey) Admits(thumbprint string, m Machine) bool {
	return k.Thumbprint == thumbprint && (k.Serial == "" || k.Serial == m.Serial) &&
		(k.Hostname == "" || strings.EqualFold(k.Hostname, m.Hostname))
}
