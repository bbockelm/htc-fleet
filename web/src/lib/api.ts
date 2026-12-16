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
  install?: string;
  arches?: string[];
  awaiting?: number;
}

export interface State {
  key: string;
  tone: 'good' | 'busy' | 'idle' | 'bad';
  text: string;
}

export interface Agent {
  version: string;
  current: boolean | null;
  updates: 'on' | 'package' | 'off' | '';
  text: string;
  error?: string;
}

export interface MachineSummary {
  id: string;
  label: string;
  owner: string;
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
  os: string;
  cpus: number;
  memory_mb: number;
  gpu?: string;
  zygote_version: string;
}

export interface Setting {
  name: string;
  type?: string;
  description?: string;
  enum?: string[];
  min?: number;
  max?: number;
  pattern?: string;
  inherited: string | null;
  from: 'profile' | 'release' | '';
  own: string | null;
  set_by?: string;
  set_at?: string | null;
  editable: boolean;
  owner_may_set: boolean;
  problem?: string;
  unused?: string;
}

export interface RenderedComponent {
  name: string;
  image: string;
  command: string[] | null;
  network: string;
  env: Record<string, string> | null;
  mounts: string[];
  powers: string[];
  files: { path: string; text: string }[];
  token_file?: string;
}

export interface AuditEntry {
  id: number;
  at: string;
  who: string;
  principal?: string;
  action: string;
  host?: string;
  detail?: string;
}

export interface Machine extends MachineSummary {
  principal: string;
  key: string;
  fingerprint: string;
  source_ip: string;
  suspended: boolean;
  revoked_at: string | null;
  machine: MachineFacts;
  components: { name: string; image: string; state: string; since: string; error?: string }[];
  reported_at: string | null;
  clock_off: number;
  profile_description: string;
  settings: Setting[];
  rendered: RenderedComponent[];
  pool_tokens: { id: string; subject: string; issued_at: string; expires: string }[];
  audit: AuditEntry[];
  events: { at: string; text: string }[];
  profiles?: string[];
  staff: boolean;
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
}

export interface Approval {
  id: string;
  label: string;
  owner: string;
  principal: string;
  machine: MachineFacts;
  source_ip: string;
  created_at: string;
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
}

export interface Profile {
  name: string;
  description: string;
  release: string;
  values: Record<string, string> | null;
  owner_may_set: string[] | null;
  machines: number;
  default: boolean;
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
}

export interface BranchPreview {
  commit: string;
  refused_reason?: string;
  changed?: Impact[];
  held?: Impact[];
  releases?: Release[];
  profiles?: Profile[];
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

async function call<T>(method: 'GET' | 'POST', path: string, body?: unknown): Promise<T> {
  let resp: Response;
  try {
    resp = await fetch('/web/v1' + path, {
      method,
      headers: method === 'POST' ? { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf } : {},
      body: method === 'POST' ? JSON.stringify(body ?? {}) : undefined,
    });
  } catch {
    throw new Error('The service cannot be reached. Check the connection and try again.');
  }
  const answer = await resp.json().catch(() => null);
  if (!resp.ok) {
    throw new ApiError(resp.status, answer?.error ?? '', answer?.message ?? 'Something went wrong. Try again later.', answer?.problems ?? []);
  }
  return answer as T;
}

const id = encodeURIComponent;

export const api = {
  async session(): Promise<Session> {
    const s = await call<Session>('GET', '/session');
    csrf = s.csrf ?? '';
    return s;
  },
  logout: () => call('POST', '/logout'),
  myMachines: () => call<{ machines: MachineSummary[] }>('GET', '/machines').then((r) => r.machines),
  fleet: () => call<{ machines: MachineSummary[] }>('GET', '/fleet').then((r) => r.machines),
  machine: (m: string) => call<Machine>('GET', `/machines/${id(m)}`),
  setLabel: (m: string, label: string) => call('POST', `/machines/${id(m)}/label`, { label }),
  setValues: (m: string, changes: Record<string, string | null>) => call('POST', `/machines/${id(m)}/values`, { changes }),
  revoke: (m: string) => call('POST', `/machines/${id(m)}/revoke`),
  suspend: (m: string, suspended: boolean) => call('POST', `/machines/${id(m)}/suspended`, { suspended }),
  previewProfile: (m: string, profile: string) => call<ProfileChange>('GET', `/machines/${id(m)}/profile?profile=${id(profile)}`),
  setProfile: (m: string, profile: string, remove: string[]) => call('POST', `/machines/${id(m)}/profile`, { profile, remove }),
  enrollment: (code: string) => call<Enrollment>('GET', `/enrollments/${id(code)}`),
  decideEnrollment: (code: string, accept: boolean, label: string) =>
    call<{ state: string; machine_id?: string }>('POST', `/enrollments/${id(code)}`, { accept, label }),
  approvals: () => call<{ machines: Approval[] }>('GET', '/approvals').then((r) => r.machines),
  decideApproval: (m: string, approve: boolean) => call('POST', `/approvals/${id(m)}`, { approve }),
  checkKey: (public_key: string) => call<{ fingerprint: string }>('POST', '/keys/check', { public_key }),
  registerKey: (public_key: string, label: string, profile: string) =>
    call<{ machine_id: string }>('POST', '/keys', { public_key, label, profile }),
  configuration: () => call<Configuration>('GET', '/configuration'),
  checkNow: () => call('POST', '/configuration/check'),
  previewBranch: (branch: string) => call<BranchPreview>('POST', '/configuration/preview', { branch }),
  updates: () => call<Updates>('GET', '/updates'),
  resumeUpdate: (digest: string) => call('POST', '/updates/resume', { digest }),
  audit: (before: number) => call<{ entries: AuditEntry[]; more: boolean }>('GET', `/audit?before=${before}`),
};
