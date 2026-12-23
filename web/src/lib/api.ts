// The service's API for these pages: internal/fleetd/server/web.go, machine.go
// and updates.go.

export interface Session {
  signed_in: boolean;
  name?: string;
  principal?: string;
  staff: boolean;
  may_enroll: boolean;
  csrf?: string;
  provider: string;
  version: string;
  // service is the address that machines connect to, and release_keys the
  // keys that it trusts to sign releases.
  service?: string;
  release_keys?: string[];
  install?: string;
  arches?: string[];
  packages?: ZygotePackage[];
  // repository has, by format, the address of the file that adds this
  // service's repository to a machine, when it holds the packages.
  repository?: Partial<Record<'deb' | 'rpm', string>>;
  // mac is the package for Macs. Only staff are told of one that is not
  // signed.
  mac?: MacPackage;
  // windows is the installation of Windows PCs. Only staff are told of one
  // that is not signed.
  windows?: WindowsPackage;
  // awaiting counts the machines that wait for this person's approval.
  awaiting?: number;
  // approves says that the person approves machines for a team or
  // institution; admin that they are an admin of an institution.
  approves?: boolean;
  admin?: boolean;
  // public_board says that the public leaderboard is on.
  public_board?: boolean;
  // apps says that people may connect apps that read as them.
  apps?: boolean;
}

// MacPackage is htc-zygote, htc-mac and HTCondor in one package for Macs.
export interface MacPackage {
  name: string;
  version: string;
  sha256: string;
  url: string;
  signed: boolean;
}

// WindowsPackage is htc-fleet for Windows: the MSI, which the command
// install installs, and the setup program around it, if the service has one.
export interface WindowsPackage extends MacPackage {
  install: string;
  setup?: WindowsSetup;
}

// WindowsSetup is the setup program for Windows PCs, signed when the MSI is.
export interface WindowsSetup {
  name: string;
  sha256: string;
  url: string;
}

// ZygotePackage is htc-zygote as a package that machines may install.
export interface ZygotePackage {
  name: string;
  format: 'deb' | 'rpm';
  arch: string; // amd64 or arm64
  version: string;
  sha256: string;
  url: string;
}

// Person is somebody who signed in. Only the principal identifies them: the
// name, the address and the eduPersonPrincipalName are labels, which repeat or
// pass to somebody else. Others than staff see only the names of others.
export interface Person {
  principal?: string;
  name?: string;
  email?: string;
  eppn?: string;
}

// Me is who the service takes the person to be, and why.
export interface Me {
  principal: string;
  name: string;
  email?: string;
  eppn?: string;
  provider: string;
  issuer: string;
  identity_claim: string;
  groups_claim: string;
  staff: boolean;
  may_enroll: boolean;
  // Only staff are told these.
  staff_groups?: string[];
  enroll_groups?: string[];
  matched_staff: string[];
  matched_enroll: string[];
  // staff's leave to add machines without approval, if that is why they may
  grant?: { by: Person; created_at: string; expires_at: string | null };
  // What the identity provider sent at sign-in, unless the session is older
  // than the service's record of it.
  recorded: boolean;
  groups: { name: string; staff: boolean; enroll: boolean; altered?: boolean }[];
  claims: string[]; // of the userinfo response
  // Whether the ID token was absent, refused or read; empty if not recorded.
  id_token: 'absent' | 'refused' | 'read' | '';
  id_token_claims: string[];
  // Where the groups came from; empty if neither had the groups claim.
  groups_from: 'userinfo' | 'id_token' | '';
  signed_in_at: string;
  idle_ends_at: string;
  ends_at: string;
  version: string;
}

// Grant lets one person add machines without approval. It is keyed by the
// principal, and never makes anybody staff.
export interface Grant {
  person: Person;
  by: Person;
  created_at: string;
  expires_at: string | null;
  live: boolean;
}

export interface FoundPerson extends Person {
  principal: string;
  last_at: string;
}

export interface State {
  key: string;
  tone: 'good' | 'busy' | 'idle' | 'bad';
  text: string;
}

export interface Agent {
  version: string;
  current: boolean | null;
  // offered is the version that the service has, if the machine runs another.
  offered?: string;
  // package-on is a machine that installs newer packages itself, as chosen
  // here, and package-local one whose own settings have it do so.
  updates: 'on' | 'package' | 'package-on' | 'package-local' | 'off' | '';
  text: string;
  error?: string;
  // last is the last update that the machine installed itself.
  last?: { version: string; time: string };
  // package says that the machine installs packages itself where it is let:
  // a Mac, or a Linux machine whose htc-zygote is a package.
  package?: boolean;
}

export interface MachineSummary {
  id: string;
  label: string;
  owner: string;
  owner_person: Person;
  state: State;
  hostname: string;
  product: string;
  arch: string;
  profile: string;
  release: string;
  running: string;
  paused: boolean;
  agent: Agent;
  seen_at: string | null;
  created_at: string;
}

export interface MachineFacts {
  hostname: string;
  product?: string;
  arch: string;
  // platform is GOOS/GOARCH, such as darwin/arm64; empty from an older
  // machine, which runs Linux.
  platform?: string;
  os: string;
  cpus: number;
  memory_mb: number;
  gpu?: string;
  zygote_version: string;
  // host is "wsl" for a Windows PC, whose os is the system inside WSL.
  host?: string;
  windows_build?: string;
}

export interface Setting {
  name: string;
  type?: string;
  description?: string;
  enum?: string[];
  min?: number;
  max?: number;
  pattern?: string;
  // kind says what the value means beyond its type: a duration in seconds,
  // a size in MB, a list of networks, a central manager, a broker, or the
  // hours of the week when the machine is lent.
  kind?: 'duration' | 'megabytes' | 'networks' | 'pool' | 'broker' | 'hours';
  inherited: string | null;
  from: 'profile' | 'release' | '';
  own: string | null;
  set_by?: string;
  set_by_person?: Person;
  set_at?: string | null;
  editable: boolean;
  // removable says that the machine's own value may be removed, as an owner
  // may always remove a value they set.
  removable?: boolean;
  owner_may_set: boolean;
  problem?: string;
  unused?: string;
  // limit is the value that an owner's may give the fleet no more than.
  limit?: SettingLimit;
  // effective is the value in effect when the machine's own gives more than
  // limit allows.
  effective?: string;
}

// SettingLimit is what the profile allows an owner to choose: a value that
// gives the same as its own, or less.
export interface SettingLimit {
  // way is how values compare: at_least, as a higher value gives less;
  // at_most; subset, as fewer networks give less; superset; order; adds,
  // as $(NAME) && (conditions); hours, as fewer hours give less; or exact,
  // the limit's value only.
  way: 'at_least' | 'at_most' | 'subset' | 'superset' | 'order' | 'adds' | 'hours' | 'exact';
  value: string;
  // order, for way order, are the values from the one that gives least.
  order?: string[];
  // binds says that the limit holds for what this person chooses.
  binds: boolean;
}

// TestResult is what a test of a setting's value found, from the service.
export interface TestResult {
  ok: boolean;
  text: string;
  steps: { ok: boolean; text: string }[];
}

// ComponentStatus is how a component runs on the machine: a container, with
// its image, or a process, with its program.
export interface ComponentStatus {
  name: string;
  image?: string;
  program?: string;
  state: string;
  since: string;
  error?: string;
}

export interface RenderedComponent {
  name: string;
  image: string;
  program?: string;
  command: string[] | null;
  network: string;
  env: Record<string, string> | null;
  mounts: string[];
  powers: string[];
  files: { path: string; text: string }[];
  token_file?: string;
}

// Isolation is a release's isolated networks: each zone's containers reach
// neither the machine nor its local networks, except what it lists.
export interface Isolation {
  zones: { name: string; network: string; bridge: string; reaches: string[] }[];
  blocks: string[];
}

export interface AuditEntry {
  id: string;
  source: 'service' | 'machine';
  at: string;
  who: string;
  principal?: string;
  who_person?: Person;
  address?: string;
  event: string;
  action?: string;
  outcome?: string;
  host?: string;
  label?: string;
  target?: string;
  detail?: string;
  fields?: Record<string, unknown>;
  // Of a machine's record:
  stream?: string;
  seq?: number;
  claimed?: string;
  received?: string;
  problem?: string;
  record?: string;
}

export interface AuditPage {
  entries: AuditEntry[];
  total: number;
  all: number;
  most: number;
  page: number;
  size: number;
  events: { name: string; text?: string }[];
  machine_events: string[];
  behind?: number;
  problem?: string;
}

export interface LogLine {
  time: string;
  text: string;
  missing?: number;
  restarted?: boolean;
}

export interface LogPage {
  lines: LogLine[];
  older?: string;
  newer?: string;
  more?: boolean;
  removed?: boolean;
}

export interface Machine extends MachineSummary {
  principal: string;
  key: string;
  fingerprint: string;
  source_ip: string;
  suspended: boolean;
  revoked_at: string | null;
  machine: MachineFacts;
  components: ComponentStatus[];
  reported_at: string | null;
  clock_off: number;
  profile_description: string;
  settings: Setting[];
  rendered: RenderedComponent[];
  isolation: Isolation | null;
  pool_tokens: { id: string; subject: string; issued_at: string; expires: string }[];
  events: { at: string; text: string }[];
  // distress are the last reports that Windows sent when the machine itself
  // did not run.
  distress: { at: string; made_at: string; problem: string; log: string[] }[];
  sends_logs: boolean | null;
  logs: { name: string; bytes: number; last: string | null }[];
  trail_at: string | null;
  docker_problem: string;
  send_problem: string;
  isolation_problem: string;
  install_problem: string;
  host_settings: HostSettings | null;
  held?: string;
  profiles?: string[];
  staff: boolean;
  // auto_update is set for a machine that can install new versions itself:
  // whether it does, as chosen here, and whether its own settings forbid that
  // or turn it on.
  auto_update?: { on: boolean; blocked: boolean; local: boolean };
  // may_update_now says that the person may have the update offered to the
  // machine now, out of its turn.
  may_update_now: boolean;
  // asked is the team or institution asked to approve a machine that waits;
  // null for staff.
  asked: Sponsor | null;
  // sponsors vouched for the machine, or hold it now.
  sponsors: Sponsor[];
  // sponsor_options are what its owner may ask while it waits.
  sponsor_options: SponsorOption[];
}

/** What a machine said about its own settings. */
export interface HostSettings {
  origins: { name: string; from: string }[];
  allow: Record<string, unknown> | null;
  allow_lacks?: string;
  allow_left_out?: boolean;
}

export interface Enrollment {
  code: string;
  machine: MachineFacts;
  source_ip: string;
  same_ip: boolean;
  created_at: string;
  expires_at: string;
  state: 'open' | 'expired' | 'refused' | 'awaiting' | 'joined' | 'revoked';
  machine_id?: string;
  // sponsors are the teams and institutions the person may ask to approve
  // the machine.
  sponsors: SponsorOption[];
}

// Sponsor is a team or institution that vouches for a machine.
export interface Sponsor {
  kind: 'team' | 'institution';
  id: string;
  title: string;
}

export interface SponsorOption extends Sponsor {
  // institution is the institution of a team, if it is in one.
  institution?: { id: string; title: string };
  // approves says that the person approves for it, so the machine joins at
  // once.
  approves: boolean;
}

// Sponsored is an approved machine that a team or institution vouched for.
export interface Sponsored {
  id: string;
  label: string;
  owner: string;
  sponsors: Sponsor[];
  team: { id: string; title: string } | null;
}

// Appointment is an admin of an institution, or an approver of a team or
// institution.
export interface Appointment {
  role: 'admin' | 'approver';
  kind: 'person' | 'group';
  // value is the group, or for staff the person's principal; others get ref.
  value: string;
  ref?: string;
  person?: Person;
  by?: string;
  ends: string | null;
  live: boolean;
}

export interface AppointmentTeam {
  id: string;
  title: string;
  visible: boolean;
  approvers: Appointment[];
  may_appoint: boolean;
}

export interface AppointmentInstitution {
  id: string;
  title: string;
  admins: Appointment[];
  approvers: Appointment[];
  teams: AppointmentTeam[];
  may_admins: boolean;
  may_appoint: boolean;
}

export interface Appointments {
  institutions: AppointmentInstitution[];
  teams: AppointmentTeam[];
  latest_end: string;
}

export interface AppointmentChange {
  role: 'admin' | 'approver';
  scope_kind: 'team' | 'institution';
  scope_id: string;
  kind: 'person' | 'group';
  value: string;
  ref?: string;
  ends?: string;
}

// Appointable is a person whom an institution's admin may appoint.
export interface Appointable {
  name: string;
  ref: string;
}

// ToolLogin is a command-line tool's request to read machines as the person.
export interface ToolLogin {
  code: string;
  source_ip: string;
  same_ip: boolean;
  created_at: string;
  expires_at: string;
  state: 'open' | 'expired' | 'approved' | 'refused';
  staff: boolean; // it would see every machine
}

// AppLogin is an app's request, such as Claude's, to read machines as the
// person.
export interface AppLogin {
  name: string;
  client_id: string;
  client_host: string;
  redirect_host: string;
  source_ip: string;
  created_at: string;
  expires_at: string;
  staff: boolean; // it would see every machine
  // Its access would end this long after its last use, or after it is
  // allowed, in seconds.
  idle_seconds: number;
  lifetime_seconds: number;
}

// ConnectedApp is an app that a person allowed to read machines as them.
export interface ConnectedApp {
  id: string;
  app: string;
  client_id: string;
  client_host: string;
  person: Person;
  approved_at: string;
  used_at: string;
  ends_at: string; // unless it is used again sooner
  staff: boolean; // it sees every machine
}

export interface Approval {
  id: string;
  label: string;
  owner: string;
  principal: string;
  owner_person: Person;
  machine: MachineFacts;
  source_ip: string;
  created_at: string;
  thumbprint: string;
  first_seen: string | null;
  asked_at: string;
  sponsor: Sponsor | null;
}

// What the service knows of a key from the requests that it signed.
export interface Contact {
  machine: MachineFacts & { serial?: string };
  first_seen: string;
  first_from: string;
  last_seen: string;
  last_from: string;
  requests: number;
  open: boolean;
  refused_at: string | null;
}

export interface ListedKey {
  thumbprint: string;
  serial?: string;
  hostname?: string;
  label?: string;
}

export interface ListWarning {
  kind: string;
  text: string;
  other?: { id: string; label: string; waiting: boolean };
  at?: string;
}

export type Outcome = 'ready' | 'asked' | 'expected' | 'look' | 'member' | 'revoked';

export interface ListRow extends ListedKey {
  outcome: Outcome;
  warnings: ListWarning[];
  contact: Contact | null;
  machine_id?: string;
}

export interface ListInput {
  group: string;
  source: string;
  profile: string;
  expires: string;
  csv: string;
  token?: string;
  accept?: string[];
}

export interface ListCheck {
  group: string;
  source: string;
  profile: string;
  expires: string;
  rows: ListRow[];
  counts: Partial<Record<Outcome, number>>;
  others: number;
  unused_columns: string[];
  token: string;
}

export interface ApprovedList {
  id: string;
  group: string;
  source: string;
  profile: string;
  by: string;
  principal: string;
  by_person: Person;
  created_at: string;
  expires: string;
  used: number;
  unused: number;
  expired: number;
  withdrawn: number;
}

export interface ListEntry extends ListedKey {
  state: 'used' | 'waiting' | 'refused' | 'expired' | 'withdrawn' | 'moved';
  moved_to?: string;
  used_at: string | null;
  machine_id?: string;
  machine_label?: string;
  withdrawn_at: string | null;
  contact: Contact | null;
  disagrees: string[];
}

export interface Problem {
  variable: string;
  reason: string;
}

export interface ProfileChange {
  profile: string;
  description: string;
  from: string;
  to: string;
  values: { name: string; from: string | null; to: string | null }[];
  problems: Problem[];
  waiting: Problem[];
  unused: string[];
  held?: string;
}

export interface Impact {
  id: string;
  label: string;
  from?: string;
  to?: string;
  problem?: string;
}

export interface Release {
  name: string;
  version: string;
  epoch: number;
  digest: string;
  key_id: string;
  machines: number;
  problem?: string; // why it cannot be sent to machines
}

export interface Profile {
  name: string;
  description: string;
  release: string;
  values: Record<string, string> | null;
  owner_may_set: string[] | null;
  machines: number;
  default: boolean;
  default_wsl: boolean; // of new Windows PCs
  default_mac: boolean; // of new Macs
  host: string; // "wsl" if its release is for Windows PCs
  file: string;
}

export interface Configuration {
  repository: string;
  branch: string;
  checked_at: string | null;
  check_error: string;
  refused_commit: string;
  refused_reason: string;
  keys: string[];
  default_profile: string;
  commit?: string;
  since?: string | null;
  releases?: Release[];
  profiles?: Profile[];
  held?: Impact[];
  refusals?: Refusal[];
  notifications: Notifications;
  notes?: string[]; // what is wrong in the commit that does not refuse it
}

/** Whether staff are told in Slack when something needs them. */
export interface Notifications {
  on: boolean;
  sent_at: string | null;
  failed_at: string | null;
  problem?: string;
}

/** Whether Slack took a test message, and if not, why. */
export interface NotificationTest {
  sent: boolean;
  problem?: string;
}

/** A machine that refused its configuration, with the commit that gave it. */
export interface Refusal {
  id: string;
  label: string;
  commit: string;
  reason: string;
  rolled_back: boolean;
  reported_at: string | null;
}

export interface BranchPreview {
  commit: string;
  refused_reason?: string;
  changed?: Impact[];
  held?: Impact[];
  releases?: Release[];
  profiles?: Profile[];
  notes?: string[];
}

export interface Updates {
  version?: string;
  digest?: string;
  problem?: string;
  offer: boolean;
  only_profiles: string[];
  spread: string;
  stop_after: number;
  stopped_at: string | null;
  stopped_reason?: string;
  current: number;
  behind: number;
  offered: number;
  package: number;
  off: number;
  failing: Impact[];
}

// A team, as its viewer sees it. Others see only visible teams; a team's
// members and staff see it before. member, lead and asked are the viewer's.
export interface Ref {
  id: string;
  title: string;
}

export interface Team {
  id: string;
  title: string;
  visible: boolean;
  institution: Ref | null;
  machines: number; // that count toward it
  member: boolean;
  lead: boolean;
  asked: boolean;
}

// Only the team's members and staff see its members; others than staff see
// only their names.
export interface TeamMember {
  id: number;
  person: Person;
  lead: boolean;
  since: string;
  machines: number;
}

export interface TeamRequest {
  id: number;
  person: Person;
  note: string;
  asked_at: string;
}

export interface InstitutionAsk {
  team: Ref;
  team_visible: boolean;
  institution: Ref;
  // Only staff and the team's members are told who asked.
  asked_by?: Person;
  note: string;
  asked_at: string;
}

export interface TeamDetail {
  team: Team;
  members?: TeamMember[];
  // for its leads and staff
  requests?: TeamRequest[];
  institution_request?: InstitutionAsk;
  // for staff, of a team that is not visible: the visible teams whose names
  // look the same, which keep it from being made visible
  lookalikes?: Ref[];
}

// MachineTeam is what a machine counts toward, and what its owner may choose.
export interface MachineTeam {
  team: Ref | null;
  since: string | null;
  next_change: string | null; // null if it may change now
  choices: Team[];
}

export interface Institution {
  id: string;
  title: string;
  teams: number; // visible ones
  admin: boolean; // whether the viewer is one of its admins
}

export interface InstitutionDetail {
  institution: Institution;
  teams: Team[];
  // for its admins and staff
  requests?: InstitutionAsk[];
  admins?: { people: Person[]; groups: string[] };
}

export type BoardUnit = 'teams' | 'institutions';
export type BoardPeriod = '7d' | 'all';
export type BoardBy = 'gpu' | 'cpu';

// Lent is which machines somebody has in the fleet now, with what kinds they
// are, the most common first.
interface Lent {
  machines: number;
  products: string[];
  gpus: boolean;
}

// Contribution is what machines gave, in hours, and the jobs that finished on
// them. Offered hours are those in which they were ready for jobs, with or
// without one running.
interface Contribution {
  gpu_hours: number;
  core_hours: number;
  hours: number;
  offered_hours: number;
  jobs: number;
}

// BoardEntry is a team or an institution on the leaderboard.
export interface BoardEntry extends Lent, Contribution {
  id: string;
  title: string;
  institution?: Ref;
  teams?: number;
  mine: boolean;
  // A team that only staff see has no rank.
  visible: boolean;
  rank: number | null;
}

export interface Board {
  unit: BoardUnit;
  period: BoardPeriod;
  by: BoardBy;
  entries: BoardEntry[];
}

// Contributor is a person on the leaderboard. name is the one they chose to
// show. Only staff are told who it is.
export interface Contributor extends Lent, Contribution {
  rank: number | null;
  you: boolean;
  name?: string;
  person?: Person;
}

// BoardSelf is how the person who reads the leaderboard appears on it.
export interface BoardSelf {
  shown: boolean;
  name: string;
  // public is not used: the public leaderboard shows no person.
  public: boolean;
  machines: number;
}

export interface PeopleBoard {
  period: BoardPeriod;
  by: BoardBy;
  entries: Contributor[];
  you: BoardSelf;
}

// PublicGroup is a team, with the title of its institution, or an
// institution, with the number of its teams. other is all else, summed: its
// products are empty and gpus false, as they are not told.
export interface PublicGroup extends Lent, Contribution {
  rank: number | null;
  title: string;
  other?: boolean;
  institution?: string;
  teams?: number;
}

// PublicTotals add up the entries, other too: what the fleet's machines gave
// in the period, and those lent now.
export interface PublicTotals extends Contribution {
  machines: number;
}

export interface PublicBoard<E> {
  unit: BoardUnit;
  period: BoardPeriod;
  by: BoardBy;
  totals: PublicTotals;
  entries: E[];
}

// BoardSeries is a part of the leaderboard's chart: a visible team or an
// institution, or all else. values are hours, one for each of the chart's
// hours, and total adds them up.
export interface BoardSeries {
  kind: 'team' | 'institution' | 'other';
  title?: string;
  total: number;
  values: number[];
}

// BoardChart is what machines gave in each hour of the last 7 days, by team
// or by institution.
export interface BoardChart {
  from: string;
  to: string;
  by: BoardBy;
  unit: BoardUnit;
  hours: string[];
  series: BoardSeries[];
}

export type ActivityState = 'working' | 'ready' | 'owner' | 'paused' | 'updating' | 'problem' | 'off';
export type ActivityPeriod = '24h' | '7d';

// ActivityTotals add up what machines did. states are seconds. Bytes are left
// out where the person may not read them; with bytes_to, they are those of
// the days from bytes_from to it.
export interface ActivityTotals {
  states: Partial<Record<ActivityState, number>>;
  cpu_core_s: number;
  gpu_s: number;
  jobs_done: number;
  jobs_cut: number;
  bytes_in?: number;
  bytes_out?: number;
  bytes_from?: string;
  bytes_to?: string;
}

// ActivityBucket is an hour or a day.
export interface ActivityBucket extends ActivityTotals {
  start: string;
}

export interface ActivitySpan {
  start: string;
  end: string;
  state: ActivityState;
  why?: string;
}

export type MarkKind = 'update' | 'rollback' | 'agent' | 'agent_rollback' | 'drain' | 'pause' | 'resume';

export interface ActivityMark {
  at: string;
  kind: MarkKind;
  name?: string;
  reason?: string;
  // how many machines, for a mark of several
  hosts?: number;
}

// ActivityJob is a job that ran on a machine and ended: done if it finished
// on its own, cut if it had to stop early. What is not known is left out.
export interface ActivityJob {
  ap?: string;
  id: string;
  project?: string;
  start?: string;
  end: string;
  ended: 'done' | 'cut';
}

export interface ActivityNow {
  state: ActivityState;
  why?: string;
  since?: string;
}

export interface MachineActivity {
  from: string;
  to: string;
  gpus: boolean;
  now: ActivityNow;
  spans: ActivitySpan[];
  hours: ActivityBucket[];
  markers: ActivityMark[];
  // jobs ended in the period, the newest first.
  jobs?: ActivityJob[];
  totals: ActivityTotals;
  // change compares with the period before, as fractions of it.
  change?: { working?: number; gpu?: number };
}

export interface ActivityMachine {
  id: string;
  label: string;
  owner: string;
  owner_person: Person;
  product: string;
  gpus: boolean;
  now: ActivityNow;
  totals: ActivityTotals;
  days?: ActivityBucket[];
}

export interface MyActivity {
  from: string;
  to: string;
  machines: ActivityMachine[];
  // buckets sum the machines' hours.
  buckets?: ActivityBucket[];
  markers?: ActivityMark[];
}

export interface FleetActivity extends MyActivity {
  buckets: ActivityBucket[];
  markers: ActivityMark[];
}

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
    readonly problems: Problem[] = [],
  ) {
    super(message);
  }
}

// The session's token, which every change must carry.
let csrf = '';

async function call<T>(method: 'GET' | 'POST', path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  let resp: Response;
  try {
    resp = await fetch('/web/v1' + path, {
      method,
      headers: method === 'POST' ? { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf } : {},
      body: method === 'POST' ? JSON.stringify(body ?? {}) : undefined,
      signal,
    });
  } catch (err) {
    if (signal?.aborted) throw err;
    throw new Error('The service cannot be reached. Check the connection and try again.');
  }
  const answer = await resp.json().catch(() => null);
  if (!resp.ok) {
    throw new ApiError(resp.status, answer?.error ?? '', answer?.message ?? 'Something went wrong. Try again later.', answer?.problems ?? []);
  }
  return answer as T;
}

const id = encodeURIComponent;

// clockOffset is how many minutes this clock is ahead of UTC. Days begin at
// its midnight.
const clockOffset = () => -new Date().getTimezoneOffset();

// Either of a machine or, without one, of the fleet.
const auditPath = (machine: string | undefined, rest: string, query: URLSearchParams) =>
  `${machine ? `/machines/${id(machine)}` : ''}/audit${rest}?${query}`;

// Files that the browser downloads.
export const auditExport = (machine: string | undefined, query: URLSearchParams) => '/web/v1' + auditPath(machine, '/export', query);
export const logDownload = (machine: string, query: URLSearchParams) => `/web/v1/machines/${id(machine)}/logs/download?${query}`;

export const api = {
  async session(): Promise<Session> {
    const s = await call<Session>('GET', '/session');
    csrf = s.csrf ?? '';
    return s;
  },
  logout: () => call('POST', '/logout'),
  me: () => call<Me>('GET', '/me'),
  myMachines: () => call<{ machines: MachineSummary[] }>('GET', '/machines').then((r) => r.machines),
  fleet: () => call<{ machines: MachineSummary[] }>('GET', '/fleet').then((r) => r.machines),
  machine: (m: string) => call<Machine>('GET', `/machines/${id(m)}`),
  setLabel: (m: string, label: string) => call('POST', `/machines/${id(m)}/label`, { label }),
  setValues: (m: string, changes: Record<string, string | null>) => call('POST', `/machines/${id(m)}/values`, { changes }),
  testSetting: (m: string, name: string, value: string) => call<TestResult>('POST', `/machines/${id(m)}/test`, { name, value }),
  revoke: (m: string) => call('POST', `/machines/${id(m)}/revoke`),
  suspend: (m: string, suspended: boolean) => call('POST', `/machines/${id(m)}/suspended`, { suspended }),
  setAutoUpdate: (m: string, on: boolean) => call('POST', `/machines/${id(m)}/auto-update`, { on }),
  updateNow: (m: string) => call('POST', `/machines/${id(m)}/update-now`),
  previewProfile: (m: string, profile: string) => call<ProfileChange>('GET', `/machines/${id(m)}/profile?profile=${id(profile)}`),
  setProfile: (m: string, profile: string, remove: string[]) => call('POST', `/machines/${id(m)}/profile`, { profile, remove }),
  enrollment: (code: string) => call<Enrollment>('GET', `/enrollments/${id(code)}`),
  decideEnrollment: (code: string, accept: boolean, label: string, sponsor: { kind: string; id: string } | null = null) =>
    call<{ state: string; machine_id?: string }>('POST', `/enrollments/${id(code)}`, { accept, label, sponsor }),
  toolLogin: (code: string) => call<ToolLogin>('GET', `/tool-logins/${id(code)}`),
  decideToolLogin: (code: string, accept: boolean) => call<{ state: ToolLogin['state'] }>('POST', `/tool-logins/${id(code)}`, { accept }),
  appLogin: (request: string) => call<AppLogin>('GET', `/app-logins/${id(request)}`),
  decideAppLogin: (request: string, accept: boolean) =>
    call<{ state: 'approved' | 'refused'; redirect: string }>('POST', `/app-logins/${id(request)}`, { accept }),
  connectedApps: (everyone: boolean) => call<{ apps: ConnectedApp[] }>('GET', everyone ? '/apps?everyone=true' : '/apps').then((r) => r.apps),
  revokeApp: (app: string) => call('POST', `/apps/${id(app)}/revoke`),
  approvals: () => call<{ machines: Approval[]; sponsored: Sponsored[] | null }>('GET', '/approvals'),
  decideApproval: (m: string, approve: boolean) => call('POST', `/approvals/${id(m)}`, { approve }),
  unenroll: (m: string) => call('POST', `/machines/${id(m)}/unenroll`, {}),
  askSponsor: (m: string, sponsor: { kind: string; id: string } | null) => call<{ state: string }>('POST', `/machines/${id(m)}/sponsor`, { sponsor }),
  appointments: () => call<Appointments>('GET', '/appointments'),
  appoint: (a: AppointmentChange) => call('POST', '/appointments', a),
  endAppointment: (a: AppointmentChange) => call('POST', '/appointments/end', a),
  appointable: (kind: string, scope: string, q: string, signal?: AbortSignal) =>
    call<{ people: Appointable[]; more: boolean }>('GET', `/appointments/people?scope_kind=${id(kind)}&scope_id=${id(scope)}&q=${id(q)}`, undefined, signal),
  grants: () => call<{ grants: Grant[] }>('GET', '/grants').then((r) => r.grants),
  grant: (principal: string, expires: string | null) => call('POST', '/grants', { principal, expires }),
  withdrawGrant: (principal: string) => call('POST', '/grants/withdraw', { principal }),
  people: (q: string, signal?: AbortSignal) => call<{ people: FoundPerson[]; more: boolean }>('GET', `/people?q=${id(q)}`, undefined, signal),
  lists: () => call<{ lists: ApprovedList[] }>('GET', '/lists').then((r) => r.lists),
  list: (l: string) => call<{ list: ApprovedList; keys: ListEntry[] }>('GET', `/lists/${id(l)}`),
  checkList: (l: ListInput) => call<ListCheck>('POST', '/lists/check', l),
  approveList: (l: ListInput) => call<{ id: string; approved: number }>('POST', '/lists', l),
  withdrawList: (l: string) => call<{ withdrawn: number }>('POST', `/lists/${id(l)}/withdraw`),
  withdrawKey: (l: string, thumbprint: string) => call('POST', `/lists/${id(l)}/withdraw-key`, { thumbprint }),
  checkKey: (public_key: string) => call<{ fingerprint: string }>('POST', '/keys/check', { public_key }),
  registerKey: (public_key: string, label: string, profile: string) =>
    call<{ machine_id: string }>('POST', '/keys', { public_key, label, profile }),
  configuration: () => call<Configuration>('GET', '/configuration'),
  checkNow: () => call('POST', '/configuration/check'),
  testNotification: () => call<NotificationTest>('POST', '/notifications/test'),
  previewBranch: (branch: string) => call<BranchPreview>('POST', '/configuration/preview', { branch }),
  updates: () => call<Updates>('GET', '/updates'),
  resumeUpdate: (digest: string) => call('POST', '/updates/resume', { digest }),
  audit: (machine: string | undefined, query: URLSearchParams) => call<AuditPage>('GET', auditPath(machine, '', query)),
  logs: (machine: string, query: URLSearchParams, signal?: AbortSignal) => call<LogPage>('GET', `/machines/${id(machine)}/logs?${query}`, undefined, signal),
  teams: () => call<{ teams: Team[] }>('GET', '/teams').then((r) => r.teams),
  // Only staff give an institution, which the team is put into at once.
  // Only staff may give an institution or visible.
  createTeam: (title: string, staff?: { institution?: string; visible?: boolean }) =>
    call<{ team: Team }>('POST', '/teams', {
      title,
      ...(staff?.institution ? { institution: staff.institution } : {}),
      ...(staff?.visible ? { visible: true } : {}),
    }).then((r) => r.team),
  team: (t: string) => call<TeamDetail>('GET', `/teams/${id(t)}`),
  askTeam: (t: string, note: string) => call('POST', `/teams/${id(t)}/ask`, { note }),
  withdrawAsk: (t: string) => call('POST', `/teams/${id(t)}/ask`, { withdraw: true }),
  decideTeam: (t: string, request: number, accept: boolean) => call('POST', `/teams/${id(t)}/decide`, { request, accept }),
  leaveTeam: (t: string) => call('POST', `/teams/${id(t)}/leave`),
  removeMember: (t: string, member: number) => call('POST', `/teams/${id(t)}/remove`, { member }),
  setLead: (t: string, member: number, lead: boolean) => call('POST', `/teams/${id(t)}/lead`, { member, lead }),
  setTeamVisible: (t: string, visible: boolean) => call('POST', `/teams/${id(t)}/visible`, { visible }),
  renameTeam: (t: string, title: string) => call('POST', `/teams/${id(t)}/rename`, { title }),
  deleteTeam: (t: string) => call('POST', `/teams/${id(t)}/delete`),
  withdrawInstitutionAsk: (t: string) => call('POST', `/teams/${id(t)}/institution`, { withdraw: true }),
  // An empty institution leaves the team's institution.
  teamInstitution: (t: string, institution: string, note = '') => call('POST', `/teams/${id(t)}/institution`, { institution, note }),
  // For staff: puts the team into the institution at once, out of any other.
  placeTeam: (t: string, institution: string) => call('POST', `/teams/${id(t)}/place`, { institution }),
  machineTeam: (m: string) => call<MachineTeam>('GET', `/machines/${id(m)}/team`),
  setMachineTeam: (m: string, team: string) => call('POST', `/machines/${id(m)}/team`, { team }),
  institutions: () => call<{ institutions: Institution[] }>('GET', '/institutions').then((r) => r.institutions),
  createInstitution: (title: string, people: string[], groups: string[]) => call('POST', '/institutions', { title, people, groups }),
  institution: (i: string) => call<InstitutionDetail>('GET', `/institutions/${id(i)}`),
  decideInstitution: (i: string, team: string, accept: boolean) => call('POST', `/institutions/${id(i)}/decide`, { team, accept }),
  removeInstitutionTeam: (i: string, team: string) => call('POST', `/institutions/${id(i)}/remove`, { team }),
  setInstitutionAdmins: (i: string, people: string[], groups: string[]) => call('POST', `/institutions/${id(i)}/admins`, { people, groups }),
  renameInstitution: (i: string, title: string) => call('POST', `/institutions/${id(i)}/rename`, { title }),
  deleteInstitution: (i: string) => call('POST', `/institutions/${id(i)}/delete`),
  machineActivity: (m: string, period: ActivityPeriod) => call<MachineActivity>('GET', `/machines/${id(m)}/activity?period=${period}`),
  myActivity: () => call<MyActivity>('GET', `/machines/activity?period=7d&offset=${clockOffset()}`),
  // fleetActivity is that of all machines, with each one's totals.
  fleetActivity: () => call<FleetActivity>('GET', '/fleet/activity?period=7d'),
  // selectedActivity is that of some, only summed.
  selectedActivity: (hosts: string[], signal?: AbortSignal) => call<FleetActivity>('POST', '/fleet/activity', { period: '7d', hosts, summed: true }, signal),
  fleetDays: (hosts: string[]) =>
    call<{ days: Record<string, ActivityBucket[]> }>('POST', '/fleet/activity/days', { hosts, offset: clockOffset() }).then((r) => r.days),
  peopleBoard: (period: BoardPeriod, by: BoardBy) => call<PeopleBoard>('GET', `/leaderboard?period=${period}&by=${by}`),
  setBoardName: (shown: boolean, name: string, publicToo: boolean) => call('POST', '/me/leaderboard', { shown, name, public: publicToo }),
  board: (unit: BoardUnit, period: BoardPeriod, by: BoardBy) => call<Board>('GET', `/leaderboard/teams?unit=${unit}&period=${period}&by=${by}`),
  boardHours: (by: BoardBy, unit: BoardUnit = 'teams') => call<BoardChart>('GET', `/leaderboard/hours?by=${by}&unit=${unit}`),
  publicBoardHours: (by: BoardBy, unit: BoardUnit = 'teams') => call<BoardChart>('GET', `/public/leaderboard/hours?by=${by}&unit=${unit}`),
  publicGroups: (unit: BoardUnit, period: BoardPeriod, by: BoardBy) =>
    call<PublicBoard<PublicGroup>>('GET', `/public/leaderboard?unit=${unit}&period=${period}&by=${by}`),
};
