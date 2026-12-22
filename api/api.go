// Package api is the HTTPS interface between a host and the fleet service.
//
// The service is an OAuth 2.0 authorization server, and each host is a client
// of it. A host's only lasting credential is an ML-DSA-87 key that it makes
// itself and never sends. There are no client secrets and no refresh tokens.
//
//   - Metadata is at MetadataPath (RFC 8414). A host takes the endpoints from
//     there and refuses metadata whose issuer is not the service's base URL.
//   - A host registers at registration_endpoint (RFC 7591) with its public key
//     in jwks, token_endpoint_auth_method "private_key_jwt", and the grants
//     GrantDevice and GrantClientCredentials. Its client_id is KeyThumbprint of
//     the key, so registering again changes nothing, and a host whose key an
//     administrator registered beforehand knows its client_id. Registering
//     proves nothing and gives no access.
//   - At every endpoint a host authenticates with private_key_jwt (RFC 7523 and
//     OpenID Connect Core, section 9): alg is AssertionAlg, kid, iss and sub are
//     the client_id, aud is the issuer, exp is at most five minutes away, and
//     each request has a jti of its own.
//   - To be authorized, a host asks device_authorization_endpoint (RFC 8628)
//     with scope ScopeHost, and MachineParam with its Machine as JSON. It shows
//     verification_uri_complete. A person signs in there, compares the code and
//     the machine's details, and authorizes the host, which polls
//     token_endpoint with GrantDevice.
//   - If an administrator approved the key beforehand (see ApprovedKeys), the
//     service authorizes the host in answer to device_authorization_endpoint,
//     and its first poll succeeds. The host does the same in both cases.
//   - From then on, or at once if an administrator registered the key, it gets
//     access tokens with GrantClientCredentials and scope ScopeHost. Every token
//     response has the extra members host_id and host_state.
//   - A person who may not add machines by themselves still completes the device
//     grant, but the host is HostAwaiting until staff approve it. Such a host
//     may use StatePath and nothing else; the rest answer ErrHostAwaiting.
//
// The rest is JSON, with the access token in "Authorization: Bearer" (RFC 6750).
// Errors are ErrorResponse with a 4xx status.
//
//	GET  StatePath?state=S&wait=SECONDS -> HostState
//	  Answers at once if the state is not S. Otherwise waits up to
//	  MaxWaitSeconds for a change, then answers 304.
//	GET  DesiredPath?generation=G&wait=SECONDS -> Desired
//	  Answers at once if the generation is not G. Otherwise waits up to
//	  MaxWaitSeconds for a change, then answers 304.
//	POST StatusPath  Status -> 204
//	POST PoolTokenPath -> PoolToken, or 404 if the service issues none
//	POST AuditPath  AuditBatch -> Ack
//	POST LogPath  LogBatch -> Ack
//	POST ActivityPath  ActivityBatch -> Ack
//
// A host keeps its audit trail, its logs and its activity itself and pushes
// them, because nobody may be able to connect to it. They are sent until
// acknowledged, so the service may see a batch twice. When the answer is 429 or 503 the host waits as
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

	"github.com/bbockelm/htc-fleet/policy"
	"github.com/bbockelm/htc-fleet/release"
)

// Paths, relative to the service's base URL.
const (
	MetadataPath  = "/.well-known/oauth-authorization-server"
	StatePath     = "/api/v1/host/state"
	DesiredPath   = "/api/v1/host/desired"
	StatusPath    = "/api/v1/host/status"
	PoolTokenPath = "/api/v1/host/pool-token" //nolint:gosec // a path, not a credential
	AuditPath     = "/api/v1/host/audit"
	LogPath       = "/api/v1/host/logs"
	ActivityPath  = "/api/v1/host/activity"

	// DistressPath takes the reports of package distress, from the Windows
	// side of a host in WSL whose own side cannot report: POST -> 204. The
	// signature is all the authentication there is.
	DistressPath = "/api/v1/distress"

	// DownloadPath is followed by a build's name: "htc-zygote-linux-arm64".
	DownloadPath = "/download/"
	// PackagesPath is followed by the file name of a package.
	PackagesPath = DownloadPath + "packages/"
)

// Values for the OAuth endpoints.
const (
	GrantDevice            = "urn:ietf:params:oauth:grant-type:device_code"
	GrantClientCredentials = "client_credentials"
	// GrantAuthorizationCode and GrantRefreshToken are for apps that read
	// as a person over MCP.
	GrantAuthorizationCode = "authorization_code"
	GrantRefreshToken      = "refresh_token"
	AssertionType          = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"

	// ScopeHost is the scope of everything below /api/v1/host.
	ScopeHost = "host"

	// MachineParam is the extra parameter of a device authorization request.
	MachineParam = "machine"
)

// Error codes beyond those of OAuth. The token endpoint and everything below
// /api/v1/host may answer with them.
const (
	ErrHostRevoked = "host_revoked"
	// ErrHostAwaiting is the answer to a host that staff have yet to
	// approve, from everything but StatePath. Its token is good.
	ErrHostAwaiting = "host_awaiting_approval"
)

// States of a host, as StatePath and the token endpoint give them.
const (
	HostActive   = "active"
	HostAwaiting = "awaiting" // its owner accepted it, and staff have yet to approve it
	// The last two come only from StatePath, and are final: the service has
	// forgotten the host and its key.
	HostRefused = "refused" // staff turned it down
	HostLapsed  = "lapsed"  // staff did not approve it in time
)

// HostState is where a host stands with the service.
type HostState struct {
	State  string `json:"state"`
	HostID string `json:"host_id"`
	// Owner is the name of the person who accepted the host, while it is
	// HostAwaiting.
	Owner string `json:"owner,omitempty"`
	// ApprovalExpiresIn is how many seconds staff have left to approve a host
	// that is HostAwaiting.
	ApprovalExpiresIn int64 `json:"approval_expires_in,omitempty"`
}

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

// Machine is a host's description of itself. The service shows it to people as
// that. Platform and Host choose what the host is offered, and Serial can keep a host
// out but never let one in; nothing else depends on it.
type Machine struct {
	Hostname string `json:"hostname"`
	Product  string `json:"product,omitempty"` // such as "NVIDIA DGX Spark"
	Serial   string `json:"serial,omitempty"`  // the maker's serial number; sent by Macs
	Platform string `json:"platform"`          // GOOS/GOARCH; empty from an older host, which runs Linux
	Arch     string `json:"arch"`              // as Go spells it
	OS       string `json:"os"`                // PRETTY_NAME from os-release
	CPUs     int    `json:"cpus"`
	MemoryMB int    `json:"memory_mb"`
	GPU      string `json:"gpu,omitempty"`
	GPUs     int    `json:"gpus,omitempty"` // how many; an older host sends none
	Zygote   string `json:"zygote_version"`

	// Host is release.HostWSL in the distribution that htc-wsl has on a
	// Windows PC, whose maker, serial number and name the machine then reports
	// as its own, and empty elsewhere.
	Host         string `json:"host,omitempty"`
	WindowsBuild string `json:"windows_build,omitempty"` // such as "26100.2033"
	// ReportingKey signs what the Windows side sends to DistressPath, as
	// release.FormatPublicKey writes it.
	ReportingKey string `json:"reporting_key,omitempty"`
}

// TokenResponse is a short-lived access token.
type TokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"` // "Bearer"
	ExpiresIn   int    `json:"expires_in"`
	HostID      string `json:"host_id"`
	HostState   string `json:"host_state,omitempty"` // HostActive or HostAwaiting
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
	// ProfileValues and MachineValues are Values by where they come from:
	// the profile, and the host's own, which win. They are sent with a release
	// of release.FormatConf only, which writes them in layers.
	ProfileValues map[string]string `json:"profile_values,omitempty"`
	MachineValues map[string]string `json:"machine_values,omitempty"`
	// Suspended asks the host to drain and stop without forgetting anything.
	Suspended bool `json:"suspended,omitempty"`
	// Update is a signed release.Update. A host that a package manager looks
	// after, or whose owner turned updates off, ignores it.
	Update *release.Envelope `json:"update,omitempty"`
	// AutoUpdate says that the host's owner lets a Mac, or a Linux machine
	// whose htc-zygote is a package, install the package of an update itself. Packages, the signed release.PackageList of Update,
	// goes with it.
	AutoUpdate bool              `json:"auto_update,omitempty"`
	Packages   *release.Envelope `json:"packages,omitempty"`
	// Endorsements are signed release.Endorsement documents: keys that may
	// sign releases besides the host's own release keys. A host takes those
	// that one of its own release keys signed, keeps them, and never lets
	// them sign an update. A host from before them ignores them.
	Endorsements []*release.Envelope `json:"endorsements,omitempty"`
}

// Status is a host's report, sent on every change and at least every five
// minutes. DockerProblem, SendProblem or IsolationProblem coming or going is sent at most once
// a minute; a change of their text, and the counts of what waits to be sent,
// go with the next report.
type Status struct {
	Generation    string            `json:"generation"`               // last one fully applied
	ReleaseDigest string            `json:"release_digest,omitempty"` // of the release now running
	Refused       string            `json:"refused,omitempty"`        // why the desired state was not applied
	RolledBack    bool              `json:"rolled_back,omitempty"`    // running the previous release because the desired one failed
	OwnerPaused   bool              `json:"owner_paused"`
	SelfUpdate    string            `json:"self_update"`             // SelfUpdateOn, SelfUpdatePackage, SelfUpdatePackageOn, SelfUpdatePackageLocal or SelfUpdateOff
	UpdateError   string            `json:"update_error,omitempty"`  // why the offered update is not installed
	UpdateDigest  string            `json:"update_digest,omitempty"` // of the update that UpdateError is about
	SendsLogs     bool              `json:"sends_logs"`              // false if the owner turned it off
	Components    []ComponentStatus `json:"components"`
	Machine       Machine           `json:"machine"`
	Time          time.Time         `json:"time"`

	// Problems on the host itself. An older host sends none of them.
	DockerProblem string `json:"docker_problem,omitempty"` // why Docker cannot be used
	SendProblem   string `json:"send_problem,omitempty"`   // why the audit trail and logs do not reach the service
	// IsolationProblem is why the isolation of the release's networks is not
	// in place.
	IsolationProblem string `json:"isolation_problem,omitempty"`
	// InstallProblem is what is wrong with how htc-zygote is installed. A
	// host from before it sends it as UpdateError, while it runs the update.
	InstallProblem string `json:"install_problem,omitempty"`
	AuditWaiting   int64  `json:"audit_waiting,omitempty"` // records of the audit trail that the service lacks
	LogsWaiting    int64  `json:"logs_waiting,omitempty"`  // lines of logs that wait to be sent

	// Updated is the last package of an update that the host installed
	// itself. Others send none.
	Updated *Updated `json:"updated,omitempty"`
	// PackageUpdates says that the host installs the packages of updates
	// itself where SelfUpdate says so: a Mac, or a Linux machine whose
	// htc-zygote is a package. Earlier versions send none.
	PackageUpdates bool `json:"package_updates,omitempty"`

	// Settings are the host's own. An older host sends none.
	Settings *Settings `json:"settings,omitempty"`

	// ReleaseFormats are the release formats that the host reads. An older
	// host sends none, and reads release.Format alone.
	ReleaseFormats []int `json:"release_formats,omitempty"`
	// ReleaseFeatures are those of release.Features that the host knows. A
	// host from before them sends none. Some of those run a release with
	// report and some refuse it; the service sends one to neither.
	ReleaseFeatures []string `json:"release_features,omitempty"`
}

// Settings are where a host's settings come from, and what it allows. None of
// it is secret.
type Settings struct {
	// File is the host's settings file, if it has one.
	File string `json:"file,omitempty"`
	// Origins say where each setting in effect came from: FromFile,
	// FromInstall or FromDefault.
	Origins map[string]string `json:"origins,omitempty"`
	// Allow is the policy in effect.
	Allow *policy.Policy `json:"allow,omitempty"`
	// AllowLacks is set when Allow comes from File and lacks what the
	// built-in policy allows. It says what.
	AllowLacks string `json:"allow_lacks,omitempty"`
	// AllowLeftOut says that Allow was left out because it is too large.
	AllowLeftOut bool `json:"allow_left_out,omitempty"`
}

// MaxStatusBytes is the largest report that StatusPath takes. A host leaves
// Settings.Allow out of a report that would come near it.
const MaxStatusBytes = 256 << 10

// Where a setting came from.
const (
	FromFile    = "file"    // the settings file
	FromInstall = "state"   // what htc-zygote install kept
	FromDefault = "default" // neither has it
)

// Values for Status.SelfUpdate.
const (
	SelfUpdateOn      = "on"
	SelfUpdatePackage = "package" // a package manager owns the binary
	SelfUpdateOff     = "off"     // the owner turned it off
	// SelfUpdatePackageOn is a package that owns the binary, and that the host
	// replaces with a newer one itself, as its owner chose: a Mac, or a Linux
	// machine whose htc-zygote is a deb or an RPM.
	SelfUpdatePackageOn = "package-on"
	// SelfUpdatePackageLocal is a package that the host replaces with a newer
	// one itself because its own settings say so, whatever the service says.
	SelfUpdatePackageLocal = "package-local"
)

// InstallsPackages reports whether a host with this SelfUpdate installs the
// packages of updates itself.
func InstallsPackages(selfUpdate string) bool {
	return selfUpdate == SelfUpdatePackageOn || selfUpdate == SelfUpdatePackageLocal
}

// Updated is an update that a host installed.
type Updated struct {
	Version string    `json:"version"`
	Time    time.Time `json:"time"`
}

// ComponentStatus describes one component.
type ComponentStatus struct {
	Name    string    `json:"name"`
	Image   string    `json:"image,omitempty"`   // of a container
	Program string    `json:"program,omitempty"` // of a process
	State   string    `json:"state"`             // "waiting", "starting", "running", "draining", "failed" or "stopped"
	Since   time.Time `json:"since"`
	Error   string    `json:"error,omitempty"`
}

// PoolToken is an HTCondor IDTOKEN for this host alone.
type PoolToken struct {
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
}

// MaxBatchBytes is the largest body that AuditPath, LogPath and ActivityPath
// accept.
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

// The states of a machine in ActivityInterval. When more than one holds, the
// first wins.
const (
	ActivityWorking  = "working"  // jobs have processor cores or GPUs
	ActivityPaused   = "paused"   // by the owner, or suspended by staff
	ActivityProblem  = "problem"  // something keeps jobs off that needs fixing
	ActivityUpdating = "updating" // a release or htc-zygote is changing
	ActivityOwner    = "owner"    // jobs are kept off for the owner's sake
	ActivityReady    = "ready"    // jobs may start; none runs
)

// ActivityStates are the states, in the order in which they win.
var ActivityStates = []string{ActivityWorking, ActivityPaused, ActivityProblem, ActivityUpdating, ActivityOwner, ActivityReady}

// ActivityBatch is a run of records of what a machine did. Records are
// numbered from 1 within a stream, as log lines are. A batch holds at most
// MaxActivityRecords records. The service may take only the first part of a
// batch that is much work; the Ack says where to go on.
type ActivityBatch struct {
	StreamID string           `json:"stream_id"`
	First    int64            `json:"first"`
	Records  []ActivityRecord `json:"records"`
}

// MaxActivityRecords is the most records an ActivityBatch holds.
const MaxActivityRecords = 2000

// ActivityRecord holds one of Interval and Hour. Jobs go with an Hour: jobs
// that ended, at most MaxActivityJobs, which the host has not sent before. The
// service keeps each run of a job once, by release.Job.Key, and leaves out a
// job that cannot be true. A service from before Jobs ignores them.
type ActivityRecord struct {
	Interval *ActivityInterval `json:"interval,omitempty"`
	Hour     *ActivityHour     `json:"hour,omitempty"`
	Jobs     []release.Job     `json:"jobs,omitempty"`
}

// MaxActivityJobs is the most jobs that an ActivityRecord holds.
const MaxActivityJobs = 100

// ActivityInterval is a time in one state, at most MaxActivityInterval long.
// Intervals do not overlap; intervals of the same state and why that meet
// become one. Time that an interval kept before covers is not taken again,
// nor time before the host joined. A time shorter than 10 seconds that meets
// no interval of its state is left out.
type ActivityInterval struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	State string    `json:"state"`
	Why   string    `json:"why,omitempty"` // for people; it names no job and no person
}

// MaxActivityInterval is the longest an ActivityInterval may be. A host
// splits a longer time in one state.
const MaxActivityInterval = 24 * time.Hour

// ActivityHour is what jobs did in the hour that begins at Start, as one
// source counted it: its totals from the start of the hour until it sent
// the record. Source names the counter, such as one run of a sampler. A
// later record of the same source and hour holds the totals so far; the
// service keeps the largest of each count, so a record may be sent again.
// The counts of different sources add up. A host that restarts and keeps
// its totals goes on with the same source; one that lost them takes a new
// one. The service keeps at most MaxActivitySources sources for an hour and
// leaves out the records of more, and of hours before the host joined or of
// days that ended more than five days ago.
type ActivityHour struct {
	Start          time.Time `json:"start"`  // a whole hour
	Source         string    `json:"source"` // at most 64 bytes
	CPUCoreSeconds int64     `json:"cpu_core_s"`
	GPUSeconds     int64     `json:"gpu_s"`
	JobsDone       int64     `json:"jobs_done"`
	JobsCut        int64     `json:"jobs_cut"`
	BytesIn        int64     `json:"bytes_in"`
	BytesOut       int64     `json:"bytes_out"`
}

// MaxActivitySources is the most sources the service keeps for one hour of
// a host.
const MaxActivitySources = 8

// Ack says where to go on. A host that is asked for lines it no longer has
// sends the next that it has.
type Ack struct {
	Next int64 `json:"next"`
}
