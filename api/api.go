// Package api is the HTTPS interface between a host and the fleet service.
//
// A host's only lasting credential is an ML-DSA-87 key that it makes itself and
// never sends. It enrolls the public half once, either interactively or
// because an administrator registered it beforehand, and from then on trades a
// short-lived signed assertion for a short-lived access token. There is no
// refresh token.
//
// Interactive enrollment, in the shape of OAuth's device flow (RFC 8628):
//
//	POST EnrollPath  EnrollRequest, with an assertion -> EnrollResponse
//	  The host shows VerificationURIComplete. A person signs in there, compares
//	  the code and the machine's details, and authorizes the host.
//	POST TokenPath  grant_type=GrantDevice, device_code, plus the assertion
//	  -> TokenResponse, whose HostID the host keeps; or ErrorResponse with
//	  "authorization_pending", "slow_down", "access_denied" or "expired_token".
//
// With a key registered beforehand, or after enrolling (RFC 7523):
//
//	POST TokenPath  grant_type=GrantClientCredentials, plus the assertion
//	  -> TokenResponse, or ErrorResponse with "invalid_client".
//
// The assertion is a JWT in client_assertion, with client_assertion_type set
// to AssertionType. Its alg is AssertionAlg, made by the host's key; iss and sub are
// KeyThumbprint of that key, aud is the full URL of TokenPath, exp is at most
// five minutes away, and jti is never reused. The one in an EnrollRequest is the
// same but for its aud, the full URL of EnrollPath. So only the holder of a key
// can enroll it, and an enrollment can only be completed by the machine that
// began it.
//
// TokenPath takes application/x-www-form-urlencoded. Everything else is JSON,
// with "Authorization: Bearer". Errors are ErrorResponse with a 4xx status.
//
//	GET  DesiredPath?generation=G&wait=SECONDS -> Desired
//	  Answers at once if the generation is not G. Otherwise waits up to
//	  MaxWaitSeconds for a change, then answers 304.
//	POST StatusPath  Status -> 204
//	POST PoolTokenPath -> PoolToken, or 404 if the service issues none
//	POST AuditPath  AuditBatch -> Ack
//	POST LogPath  LogBatch -> Ack
//
// A host keeps its audit trail and its logs itself and pushes them, because
// nobody may be able to connect to it. Both are sent until acknowledged, so the
// service may see a batch twice. When the answer is 429 or 503 the host waits as
// long as Retry-After says. Neither may delay anything else a host does.
//
// A host that gets "host_revoked" from any of these stops its components. A
// host that cannot reach the service at all carries on with what it has, up to
// the release's offline limit.
package api

import (
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"time"

	"github.com/bbockelm/htc-zygote/release"
)

// Paths, relative to the service's base URL.
const (
	EnrollPath    = "/api/v1/enroll"
	TokenPath     = "/api/v1/token" //nolint:gosec // a path, not a credential
	DesiredPath   = "/api/v1/host/desired"
	StatusPath    = "/api/v1/host/status"
	PoolTokenPath = "/api/v1/host/pool-token" //nolint:gosec // a path, not a credential
	AuditPath     = "/api/v1/host/audit"
	LogPath       = "/api/v1/host/logs"

	// DownloadPath is followed by a build's name: "htc-zygote-linux-arm64".
	DownloadPath = "/download/"
)

// Values for TokenPath.
const (
	GrantDevice            = "urn:ietf:params:oauth:grant-type:device_code"
	GrantClientCredentials = "client_credentials"
	AssertionType          = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
)

// Error codes beyond those of OAuth.
const (
	ErrHostRevoked = "host_revoked"
)

// MaxWaitSeconds is the longest a DesiredPath request may wait.
const MaxWaitSeconds = 60

// AssertionAlg is the only "alg" an assertion may have. The signature has an
// empty context.
const AssertionAlg = "ML-DSA-87"

// KeyThumbprint is the RFC 7638 thumbprint of the key's JWK, of type "AKP".
func KeyThumbprint(pub *mldsa.PublicKey) string {
	jwk := `{"alg":"` + pub.Parameters().String() + `","kty":"AKP","pub":"` + base64.RawURLEncoding.EncodeToString(pub.Bytes()) + `"}`
	sum := sha256.Sum256([]byte(jwk))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// EnrollRequest starts an interactive enrollment. It proves possession of the
// key and nothing else; the service shows Machine to the person as what the
// host says about itself.
type EnrollRequest struct {
	PublicKey []byte  `json:"public_key"` // mldsa.MLDSA87PublicKeySize bytes
	Assertion string  `json:"assertion"`  // by PublicKey, for EnrollPath
	Machine   Machine `json:"machine"`
}

// Machine is a host's description of itself.
type Machine struct {
	Hostname string `json:"hostname"`
	Product  string `json:"product,omitempty"` // such as "NVIDIA DGX Spark"
	Arch     string `json:"arch"`              // as Go spells it
	OS       string `json:"os"`                // PRETTY_NAME from os-release
	CPUs     int    `json:"cpus"`
	MemoryMB int    `json:"memory_mb"`
	GPU      string `json:"gpu,omitempty"`
	Zygote   string `json:"zygote_version"`
}

// EnrollResponse is what the host shows and polls with.
type EnrollResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// TokenResponse is a short-lived access token.
type TokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"` // "Bearer"
	ExpiresIn   int    `json:"expires_in"`
	HostID      string `json:"host_id"`
}

// ErrorResponse is the body of every 4xx answer.
type ErrorResponse struct {
	Error       string `json:"error"`
	Description string `json:"error_description,omitempty"`
}

// Desired is what the service wants a host to run.
type Desired struct {
	// Generation changes whenever anything else here does. It has no order.
	Generation string `json:"generation"`
	// Release is nil if nothing has been assigned; the host then runs nothing.
	Release *release.Envelope `json:"release,omitempty"`
	Values  map[string]string `json:"values,omitempty"`
	// Suspended asks the host to drain and stop without forgetting anything.
	Suspended bool `json:"suspended,omitempty"`
	// Update is a signed release.Update. A host that a package manager looks
	// after, or whose owner turned updates off, ignores it.
	Update *release.Envelope `json:"update,omitempty"`
}

// Status is a host's report, sent on every change and at least every five
// minutes.
type Status struct {
	Generation    string            `json:"generation"`               // last one fully applied
	ReleaseDigest string            `json:"release_digest,omitempty"` // of the release now running
	Refused       string            `json:"refused,omitempty"`        // why the desired state was not applied
	RolledBack    bool              `json:"rolled_back,omitempty"`    // running the previous release because the desired one failed
	OwnerPaused   bool              `json:"owner_paused"`
	SelfUpdate    string            `json:"self_update"`             // SelfUpdateOn, SelfUpdatePackage or SelfUpdateOff
	UpdateError   string            `json:"update_error,omitempty"`  // why the offered update is not installed
	UpdateDigest  string            `json:"update_digest,omitempty"` // of the update that UpdateError is about
	SendsLogs     bool              `json:"sends_logs"`              // false if the owner turned it off
	Components    []ComponentStatus `json:"components"`
	Machine       Machine           `json:"machine"`
	Time          time.Time         `json:"time"`
}

// Values for Status.SelfUpdate.
const (
	SelfUpdateOn      = "on"
	SelfUpdatePackage = "package" // a package manager owns the binary
	SelfUpdateOff     = "off"     // the owner turned it off
)

// ComponentStatus describes one component.
type ComponentStatus struct {
	Name  string    `json:"name"`
	Image string    `json:"image"`
	State string    `json:"state"` // "waiting", "starting", "running", "draining", "failed" or "stopped"
	Since time.Time `json:"since"`
	Error string    `json:"error,omitempty"`
}

// PoolToken is an HTCondor IDTOKEN for this host alone.
type PoolToken struct {
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
}

// MaxBatchBytes is the largest body that AuditPath and LogPath accept.
const MaxBatchBytes = 1 << 20

// AuditBatch is a run of records from a host's audit journal, which is in the
// format of github.com/htcondor/golang-htcondor/audit. The lines are the
// journal's own bytes, so that the service can check the hash chain. What they
// say is the host's word.
type AuditBatch struct {
	StreamID string   `json:"stream_id"`
	First    int64    `json:"first"` // Seq of the first line
	Lines    []string `json:"lines"` // without the newline
}

// LogBatch is a run of lines from one source: "agent" or a component's name.
// Lines are numbered from 1 within a stream, which the host names anew when it
// loses count. The lines between two batches that are missing were dropped.
type LogBatch struct {
	StreamID string    `json:"stream_id"`
	Source   string    `json:"source"`
	First    int64     `json:"first"`
	Lines    []LogLine `json:"lines"`
}

// LogLine is one line of a log.
type LogLine struct {
	Time time.Time `json:"time"`
	Text string    `json:"text"` // at most 8 KiB; a longer line is cut
}

// Ack says where to go on. A host that is asked for lines it no longer has
// sends the next that it has.
type Ack struct {
	Next int64 `json:"next"`
}
