package api

import "time"

// People read the fleet with access tokens, too: a person may see with one
// what they may see in the web interface, and change nothing.
//
//   - A command-line tool is the public client PersonClientID, with
//     token_endpoint_auth_method "none". It asks
//     device_authorization_endpoint (RFC 8628) with that client_id and scope
//     ScopePerson, and shows verification_uri_complete. The person opens it in
//     a browser where they are signed in, and approves. The tool polls
//     token_endpoint with GrantDevice.
//   - The access token has scope ScopePerson and lasts PersonTokenLife at
//     most. It stops working sooner if the browser session that approved it
//     ends. There is no refresh token: the tool asks again.
//   - A host's token is not good for MachinesPath, nor a person's for the host
//     API.
//
// The rest is JSON but for the download, with the access token in
// "Authorization: Bearer". Errors are ErrorResponse; 401 with "invalid_token"
// means that the tool must ask for a new token.
//
//	GET MachinesPath[?mine=1] -> MachineList
//	  The person's own machines, and every machine for staff; with mine=1
//	  only their own.
//	GET MachinesPath/{id} -> MachineDetail
//	GET MachinesPath/{id}/logs?source=S[&tail=N][&since=T][&before=P|&after=P] -> LogPage
//	  The last N lines (LogPageSize without tail, at most MaxLogTail), or
//	  those after or before a position that a page gave. T is RFC 3339.
//	GET MachinesPath/{id}/logs/download?source=S[&since=T] -> text/plain
//	  All lines.
const (
	ScopePerson    = "person"
	PersonClientID = "htc-fleet-cli"

	MachinesPath = "/api/v1/machines"

	PersonTokenLife = time.Hour
	LogPageSize     = 500
	MaxLogTail      = 5000
)

// MachineState is a machine's condition, in a word and a sentence.
type MachineState struct {
	Key  string `json:"key"`  // such as "running", "offline" or "refused"
	Tone string `json:"tone"` // "good", "busy", "idle" or "bad"
	Text string `json:"text"`
}

// MachineSummary is a machine in a list.
type MachineSummary struct {
	ID    string       `json:"id"`
	Label string       `json:"label"`
	Owner string       `json:"owner"` // a name
	State MachineState `json:"state"`
	// From what the machine says of itself.
	Hostname string `json:"hostname"`
	Product  string `json:"product,omitempty"`
	Arch     string `json:"arch,omitempty"`
	Profile  string `json:"profile"`
	Release  string `json:"release,omitempty"` // what it should run
	Running  string `json:"running,omitempty"` // what it says it runs
	Paused   bool   `json:"paused,omitempty"`
	// SeenAt is nil if it never connected.
	SeenAt    *time.Time `json:"seen_at"`
	CreatedAt time.Time  `json:"created_at"`
}

// MachineList is the machines that a person may see.
type MachineList struct {
	Machines []MachineSummary `json:"machines"`
}

// MachineDetail is one machine, with what it reported last.
type MachineDetail struct {
	MachineSummary
	OwnerPrincipal string     `json:"owner_principal"`
	Key            string     `json:"key"` // KeyThumbprint
	Suspended      bool       `json:"suspended,omitempty"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	Machine        Machine    `json:"machine"`
	// ReportedAt is nil until the machine has reported.
	ReportedAt    *time.Time        `json:"reported_at"`
	Components    []ComponentStatus `json:"components"`
	DockerProblem string            `json:"docker_problem,omitempty"`
	SendProblem   string            `json:"send_problem,omitempty"`
	// IsolationProblem: the isolation of the release's networks is not in place.
	IsolationProblem string `json:"isolation_problem,omitempty"`
	// InstallProblem: htc-zygote is not installed as this version needs.
	InstallProblem string `json:"install_problem,omitempty"`
	// ClockOff is how many seconds the machine's clock is off, if far.
	ClockOff int `json:"clock_off,omitempty"`
	// SendsLogs is nil until the machine has reported.
	SendsLogs *bool          `json:"sends_logs"`
	Logs      []LogSource    `json:"logs"`
	Events    []MachineEvent `json:"events"` // newest first
	// Held is the release that the machine's allow settings keep from it,
	// and why.
	Held string `json:"held,omitempty"`
	// Settings say where each of the machine's settings comes from; nil if
	// the machine did not say.
	Settings []SettingOrigin `json:"settings,omitempty"`
	// AllowLacks says what the machine's own allow policy lacks of the
	// built-in one.
	AllowLacks string `json:"allow_lacks,omitempty"`
}

// SettingOrigin is where one of a machine's settings comes from.
type SettingOrigin struct {
	Name string `json:"name"`
	From string `json:"from"` // such as "from /etc/htc-zygote/settings" or "built-in default"
}

// MachineEvent is a change that the service noticed.
type MachineEvent struct {
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// LogSource is a log that the machine sends: "agent" or a component's.
type LogSource struct {
	Name  string     `json:"name"`
	Bytes int64      `json:"bytes"`
	Last  *time.Time `json:"last"` // when its last line came
}

// LogPage is lines of one log, oldest first.
type LogPage struct {
	Lines []LogEntry `json:"lines"`
	// Older and Newer are positions for before and after.
	Older string `json:"older,omitempty"`
	Newer string `json:"newer,omitempty"`
	// More says that there are more lines after Newer already.
	More bool `json:"more,omitempty"`
}

// LogEntry is a line, or a note that lines are missing.
type LogEntry struct {
	Time time.Time `json:"time"`
	Text string    `json:"text"`
	// Missing is how many lines are missing here, and Restarted says that
	// the machine lost count. Neither is a line.
	Missing   int64 `json:"missing,omitempty"`
	Restarted bool  `json:"restarted,omitempty"`
}
