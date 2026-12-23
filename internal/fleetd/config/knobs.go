package config

import (
	"time"

	condorconfig "github.com/htcondor/golang-htcondor/config"
)

// The settings of htc-fleetd in HTCondor's configuration language. Each one
// is a field of Config, and condor.go reads them all. docs/fleetd.md lists
// every one, with its default; a test checks that it does.
//
// HTCondor's own knobs are used where one has the meaning. Their defaults
// here are htc-fleetd's: an HTCondor default that would point htc-fleetd at
// the pool's files, such as SPOOL's, is not used.
//
// Times of htc-fleetd's own knobs are Go durations, such as 8h or 90s. Those
// of HTCondor's knobs are seconds, as in HTCondor.

const day = 24 * time.Hour

var (
	knobURL = condorconfig.DefineString("FLEETD_URL", "", condorconfig.Startup,
		"Scheme and host that browsers and hosts use. Required.")
	knobListen = condorconfig.DefineString("FLEETD_LISTEN_ADDR", "127.0.0.1:8080", condorconfig.Startup,
		"Address to serve on.")
	knobCertFile = condorconfig.DefineString("AUTH_SSL_SERVER_CERTFILE", "", condorconfig.Startup,
		"Certificate, for serving https; the audit reader's too. One file. HTCondor's default is not used.")
	knobKeyFile = condorconfig.DefineString("AUTH_SSL_SERVER_KEYFILE", "", condorconfig.Startup,
		"Its key.")
	knobBehindTLSProxy = condorconfig.DefineBool("FLEETD_BEHIND_TLS_PROXY", false, condorconfig.Startup,
		"Allow plain http on an address other than loopback.")
	knobTrustedProxies = condorconfig.DefineList("FLEETD_TRUSTED_PROXIES", []string{"127.0.0.1", "::1"}, condorconfig.Startup,
		"Addresses or prefixes of proxies whose X-Forwarded-For is believed.")
	knobDataDir = condorconfig.DefineString("FLEETD_DATA_DIR", "", condorconfig.Startup,
		"Where the database is. Required, unless SPOOL is set.")
	knobSpool = condorconfig.DefineString("SPOOL", "", condorconfig.Startup,
		"Where the database is if FLEETD_DATA_DIR is not set. HTCondor's default is not used.")
	knobZygoteDir = condorconfig.DefineString("FLEETD_ZYGOTE_DIR", "", condorconfig.Startup,
		"Builds of htc-zygote to offer.")

	knobIssuer = condorconfig.DefineString("FLEETD_OAUTH2_ISSUER", "", condorconfig.Startup,
		"The identity provider. Required.")
	knobClientID = condorconfig.DefineString("FLEETD_OAUTH2_CLIENT_ID", "", condorconfig.Startup,
		"The client at the identity provider. Required.")
	knobClientSecretFile = condorconfig.DefineString("FLEETD_OAUTH2_CLIENT_SECRET_FILE", "", condorconfig.Startup,
		"File with the client's secret.")
	knobScopes = condorconfig.DefineList("FLEETD_OAUTH2_SCOPES", []string{"openid", "profile", "email"}, condorconfig.Startup,
		"Scopes to ask for.")
	knobIdentityClaim = condorconfig.DefineString("FLEETD_OAUTH2_IDENTITY_CLAIM", "sub", condorconfig.Startup,
		"What identifies a person. email is refused.")
	knobGroupsClaim = condorconfig.DefineString("FLEETD_OAUTH2_GROUPS_CLAIM", "groups", condorconfig.Startup,
		"Claim with the list of groups.")
	knobStaffGroups = condorconfig.DefineCommaList("FLEETD_STAFF_GROUPS", nil, condorconfig.Startup,
		"Groups that may do everything. Required. Separated by commas only.")
	knobEnrollGroups = condorconfig.DefineCommaList("FLEETD_ENROLL_GROUPS", nil, condorconfig.Startup,
		"Groups that may add machines without approval. Separated by commas only.")
	knobSessionIdle = condorconfig.DefineDuration("FLEETD_SESSION_IDLE", 2*day, condorconfig.Startup,
		"A session ends this long after its last use.")
	knobSessionLifetime = condorconfig.DefineDuration("FLEETD_SESSION_LIFETIME", 30*day, condorconfig.Startup,
		"A session ends at the latest this long after the sign-in. At most 30 days.")

	knobRepository = condorconfig.DefineString("FLEETD_REPOSITORY", "", condorconfig.Startup,
		"The repository of releases and profiles: an absolute path, or an https or ssh address. Required.")
	knobBranch = condorconfig.DefineString("FLEETD_REPOSITORY_BRANCH", "main", condorconfig.Startup,
		"Its branch.")
	knobTokenFile = condorconfig.DefineString("FLEETD_REPOSITORY_TOKEN_FILE", "", condorconfig.Startup,
		"File with a token, for a private https repository.")
	knobTokenUser = condorconfig.DefineString("FLEETD_REPOSITORY_TOKEN_USER", "x-access-token", condorconfig.Startup,
		"The user name sent with the token.")
	knobSSHKeyFile = condorconfig.DefineString("FLEETD_REPOSITORY_SSH_KEY_FILE", "", condorconfig.Startup,
		"Deploy key, for an ssh repository.")
	knobSSHKnownHostsFile = condorconfig.DefineString("FLEETD_REPOSITORY_SSH_KNOWN_HOSTS_FILE", "", condorconfig.Startup,
		"known_hosts, for an ssh repository.")
	knobWebhookSecretFile = condorconfig.DefineString("FLEETD_WEBHOOK_SECRET_FILE", "", condorconfig.Startup,
		"Accept webhooks of GitHub or GitLab at /webhook/git, with this secret.")

	knobReleaseKeys = condorconfig.DefineList("FLEET_RELEASE_KEYS", nil, condorconfig.Startup,
		"Public keys that may sign releases, updates and endorsements: file names, or the keys themselves. Required.")

	knobPoolTokens = condorconfig.DefineBool("FLEETD_POOL_TOKENS", false, condorconfig.Startup,
		"Give machines HTCondor IDTOKENs.")
	knobPasswordDirectory = condorconfig.DefineString("SEC_PASSWORD_DIRECTORY", "", condorconfig.Startup,
		"Where the signing keys are. The database's key is kept under each. HTCondor's default applies.")
	knobIssuerKey = condorconfig.DefineString("SEC_TOKEN_ISSUER_KEY", "", condorconfig.Startup,
		"The name of the key that signs pool tokens, read only as FLEETD.SEC_TOKEN_ISSUER_KEY. POOL is refused.")
	knobTrustDomain = condorconfig.DefineString("TRUST_DOMAIN", "", condorconfig.Startup,
		"The pool's TRUST_DOMAIN. HTCondor's default applies.")
	knobPoolTokenIdentity = condorconfig.DefineString("FLEETD_POOL_TOKEN_IDENTITY", "", condorconfig.Startup,
		"The identity in a token; {host} is the machine's identifier here.")
	knobPoolTokenAuthz = condorconfig.DefineList("FLEETD_POOL_TOKEN_AUTHZ", []string{"ADVERTISE_STARTD"}, condorconfig.Startup,
		"The authorization levels of a token.")
	knobTokenLifetime = condorconfig.DefineSeconds("SEC_ISSUED_TOKEN_EXPIRATION", 4*time.Hour, condorconfig.Startup,
		"How long each token is good for. In HTCondor it is the most that a daemon grants.")

	knobKEKFile = condorconfig.DefineString("FLEETD_DATABASE_KEK_FILE", "", condorconfig.Startup,
		"A key that you make, from which the database's key is derived.")

	knobApprovalLifetime = condorconfig.DefineDuration("FLEETD_APPROVAL_LIFETIME", 14*day, condorconfig.Startup,
		"How long a machine waits for approval.")
	knobMaxAppointment = condorconfig.DefineDuration("FLEETD_MAX_APPOINTMENT", 365*day, condorconfig.Startup,
		"The longest that an institution's admin, or an approver of a team or institution, is appointed for at once.")

	knobAuditKeepRoutine = condorconfig.DefineDuration("FLEETD_AUDIT_KEEP_ROUTINE", 90*day, condorconfig.Startup,
		"Sign-ins, refusals, tokens and offers.")
	knobAuditKeepPeople = condorconfig.DefineDuration("FLEETD_AUDIT_KEEP_PEOPLE", 400*day, condorconfig.Startup,
		"Names of people who have not signed in since.")
	knobAuditKeepMachines = condorconfig.DefineDuration("FLEETD_AUDIT_KEEP_MACHINES", 400*day, condorconfig.Startup,
		"Machines' audit trails.")
	knobAuditMachineMB = condorconfig.DefineInt("FLEETD_AUDIT_MACHINE_MB", 20, condorconfig.Startup,
		"Audit trail of one machine, in MB.")
	knobAuditTotalMB = condorconfig.DefineInt("FLEETD_AUDIT_TOTAL_MB", 10_000, condorconfig.Startup,
		"Audit trails of all machines, in MB.")
	knobCommandListen = condorconfig.DefineString("FLEETD_COMMAND_LISTEN_ADDR", "", condorconfig.Startup,
		"Address on which HTCondor's audit collector may read the journal. Off if empty.")

	knobAdvertise = condorconfig.DefineBool("FLEETD_ADVERTISE_HOSTS", false, condorconfig.Startup,
		"Advertise each machine to the collectors of COLLECTOR_HOST.")
	knobCollectorHost = condorconfig.DefineString("COLLECTOR_HOST", "", condorconfig.Startup,
		"The collectors to advertise to. HTCondor's default is not used.")
	knobUpdateInterval = condorconfig.DefineSeconds("UPDATE_INTERVAL", 5*time.Minute, condorconfig.Startup,
		"How often every machine is advertised.")
	knobTokenDirectory = condorconfig.DefineString("SEC_TOKEN_DIRECTORY", "", condorconfig.Startup,
		"The directory of the token for the collectors, read only as FLEETD.SEC_TOKEN_DIRECTORY.")

	knobPoolCheck = condorconfig.DefineBool("FLEETD_POOL_CHECK", true, condorconfig.Startup,
		"Ask the collector of each machine's pool for the machines' ads, and show a machine that should be there and is not.")
	knobPoolCheckInterval = condorconfig.DefineDuration("FLEETD_POOL_CHECK_INTERVAL", 5*time.Minute, condorconfig.Startup,
		"How often each collector is asked. At least a minute.")

	knobLogsKeep = condorconfig.DefineDuration("FLEETD_MACHINE_LOGS_KEEP", 14*day, condorconfig.Startup,
		"How long machines' logs are kept.")
	knobLogsMachineMB = condorconfig.DefineInt("FLEETD_MACHINE_LOGS_MACHINE_MB", 50, condorconfig.Startup,
		"Logs of one machine, in MB.")
	knobLogsTotalMB = condorconfig.DefineInt("FLEETD_MACHINE_LOGS_TOTAL_MB", 20_000, condorconfig.Startup,
		"Logs of all machines, in MB.")

	knobActivityKeep = condorconfig.DefineDuration("FLEETD_ACTIVITY_KEEP", 90*day, condorconfig.Startup,
		"How long what machines did is kept by the minute and by the hour. Totals by the day are kept for good.")
	knobActivityMachineMB = condorconfig.DefineInt("FLEETD_ACTIVITY_MACHINE_MB", 10, condorconfig.Startup,
		"What one machine did by the minute, in MB.")

	knobPublicLeaderboard = condorconfig.DefineBool("FLEETD_PUBLIC_LEADERBOARD", false, condorconfig.Startup,
		"Serve the public leaderboard, which anybody may read without signing in.")

	knobMCP = condorconfig.DefineBool("FLEETD_MCP", true, condorconfig.Startup,
		"Serve /mcp, where apps such as Claude read what a person may see, with their consent.")
	knobMCPClientDomains = condorconfig.DefineList("FLEETD_MCP_CLIENT_DOMAINS", nil, condorconfig.Startup,
		"Domains whose apps may ask, with their subdomains; .example.org for the subdomains only. Any if empty.")
	knobMCPAppIdle = condorconfig.DefineDuration("FLEETD_MCP_APP_IDLE", 14*day, condorconfig.Startup,
		"A connected app's access ends this long after its last use.")
	knobMCPAppLifetime = condorconfig.DefineDuration("FLEETD_MCP_APP_LIFETIME", 90*day, condorconfig.Startup,
		"A connected app's access ends at the latest this long after the person allowed it.")
	knobSlackWebhookFile = condorconfig.DefineString("FLEETD_SLACK_WEBHOOK_FILE", "", condorconfig.Startup,
		"File with the address of a Slack incoming webhook, to tell staff what needs them. Off if empty.")
)

// knob is what every typed knob has.
type knob interface {
	Name() string
	Doc() string
}

// knobs are all the settings, in the order of docs/fleetd.md.
var knobs = []knob{
	knobURL, knobListen, knobCertFile, knobKeyFile, knobBehindTLSProxy, knobTrustedProxies, knobDataDir, knobSpool, knobZygoteDir,
	knobIssuer, knobClientID, knobClientSecretFile, knobScopes, knobIdentityClaim, knobGroupsClaim, knobStaffGroups,
	knobEnrollGroups, knobSessionIdle, knobSessionLifetime,
	knobRepository, knobBranch, knobTokenFile, knobTokenUser, knobSSHKeyFile, knobSSHKnownHostsFile, knobWebhookSecretFile,
	knobReleaseKeys,
	knobPoolTokens, knobPasswordDirectory, knobIssuerKey, knobTrustDomain, knobPoolTokenIdentity, knobPoolTokenAuthz,
	knobTokenLifetime,
	knobKEKFile,
	knobApprovalLifetime, knobMaxAppointment,
	knobAuditKeepRoutine, knobAuditKeepPeople, knobAuditKeepMachines, knobAuditMachineMB, knobAuditTotalMB, knobCommandListen,
	knobAdvertise, knobCollectorHost, knobUpdateInterval, knobTokenDirectory,
	knobPoolCheck, knobPoolCheckInterval,
	knobLogsKeep, knobLogsMachineMB, knobLogsTotalMB,
	knobActivityKeep, knobActivityMachineMB,
	knobPublicLeaderboard,
	knobMCP, knobMCPClientDomains, knobMCPAppIdle, knobMCPAppLifetime,
	knobSlackWebhookFile,
}
