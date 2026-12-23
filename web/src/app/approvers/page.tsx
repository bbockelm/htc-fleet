'use client';

import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { DataTable } from '@/components/DataTable';
import { FindPerson } from '@/components/FindPerson';
import { PersonName } from '@/components/Person';
import { Card, ErrorText, Loaded, Page } from '@/components/ui';
import { api, type Appointable, type Appointment, type AppointmentChange, type Appointments, type FoundPerson } from '@/lib/api';
import { dateTime } from '@/lib/format';
import { useChange, useSession } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';

// Row is one appointment, with what it is for.
interface Row {
  key: string;
  appointment: Appointment;
  scope_kind: 'team' | 'institution';
  scope_id: string;
  scope: string; // the title of the team or institution
  institution: string; // the institution it is in, if any
  may: boolean; // whether this person may change it
}

const roleName = (r: Row) => (r.appointment.role === 'admin' ? 'Admin' : 'Approver');
const whoText = (a: Appointment) => (a.kind === 'group' ? `Group ${a.value}` : a.person?.name || a.value);
const status = (r: Row) => (r.appointment.live ? 'Current' : 'Ended');

function rowsOf(all: Appointments): Row[] {
  const out: Row[] = [];
  const add = (list: Appointment[], scope_kind: Row['scope_kind'], scope_id: string, scope: string, institution: string, may: boolean) => {
    for (const a of list) {
      out.push({ key: `${a.role}/${scope_kind}/${scope_id}/${a.kind}/${a.value || a.ref}`, appointment: a, scope_kind, scope_id, scope, institution, may });
    }
  };
  for (const i of all.institutions) {
    add(i.admins, 'institution', i.id, i.title, i.title, i.may_admins);
    add(i.approvers, 'institution', i.id, i.title, i.title, i.may_appoint);
    for (const t of i.teams) add(t.approvers, 'team', t.id, t.title, i.title, t.may_appoint);
  }
  for (const t of all.teams) add(t.approvers, 'team', t.id, t.title, '', t.may_appoint);
  return out;
}

const change = (r: Row, ends?: string): AppointmentChange => ({
  role: r.appointment.role,
  scope_kind: r.scope_kind,
  scope_id: r.scope_id,
  kind: r.appointment.kind,
  value: r.appointment.value,
  ref: r.appointment.ref,
  ends,
});

const columns: Column<Row>[] = [
  {
    key: 'who',
    head: 'Who',
    sort: (r) => whoText(r.appointment),
    cell: (r) => (r.appointment.kind === 'group' ? <span className="break-all">Group {r.appointment.value}</span> : <PersonName person={r.appointment.person} fallback={r.appointment.value} />),
  },
  { key: 'role', head: 'Role', sort: roleName, cell: roleName },
  {
    key: 'scope',
    head: 'For',
    sort: (r) => `${r.institution}\n${r.scope}`,
    cell: (r) => (
      <>
        <span className="wrap-anywhere">{r.scope}</span>
        <span className="block text-sm text-muted">{r.scope_kind === 'team' ? (r.institution ? `Team in ${r.institution}` : 'Team') : 'Institution'}</span>
      </>
    ),
  },
  { key: 'ends', head: 'Ends', kind: 'time', sort: (r) => r.appointment.ends, cell: (r) => (r.appointment.ends ? dateTime(r.appointment.ends) : 'no end') },
  { key: 'status', head: 'Status', sort: status, cell: status },
  { key: 'by', head: 'Appointed by', sort: (r) => r.appointment.by ?? '', cell: (r) => r.appointment.by ?? '' },
  { key: 'change', head: 'Change', cell: (r) => (r.may ? <Change row={r} /> : null) },
];

const filters: Filter<Row>[] = [
  { key: 'role', head: 'Role', values: roleName },
  { key: 'institution', head: 'Institution', values: (r) => r.institution || 'none' },
  { key: 'status', head: 'Status', values: status, options: ['Current', 'Ended'] },
];

export default function Approvers() {
  const all = useQuery({ queryKey: ['appointments'], queryFn: api.appointments });
  const view = useView();
  return (
    <Page title="Approvers">
      <p>
        Approvers approve the machines of people who ask their team or institution, and may unenroll them. Staff appoint the admins of an institution;
        an institution&apos;s admins appoint approvers for it and for its teams. Every appointment ends.
      </p>
      <Loaded query={all}>
        {(a) => {
          const rows = rowsOf(a);
          return (
            <>
              {rows.length > 0 ? (
                <DataTable
                  label="Appointments"
                  noun="appointments"
                  rows={rows}
                  rowKey={(r) => r.key}
                  view={view}
                  columns={columns}
                  filters={filters}
                  words={(r) => [whoText(r.appointment), r.appointment.value, r.scope, r.institution, r.appointment.by]}
                  placeholder="Name, group, team or institution"
                  sort="scope"
                />
              ) : (
                <Card>Nobody is appointed yet.</Card>
              )}
              <Card title="Appoint">
                <Appoint all={a} />
              </Card>
            </>
          );
        }}
      </Loaded>
    </Page>
  );
}

// endOfDay is the end of a date that a date field gives, but no later than
// latest.
function endOfDay(date: string, latest: string): string | undefined {
  if (!date) return undefined;
  const at = new Date(`${date}T23:59:59`);
  return at.getTime() >= new Date(latest).getTime() ? undefined : at.toISOString();
}

const dateOnly = (at: string) => {
  const d = new Date(at);
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
};

function Appoint({ all }: { all: Appointments }) {
  const scopes: { key: string; label: string; kind: 'team' | 'institution'; id: string; admins: boolean }[] = [];
  for (const i of all.institutions) {
    if (i.may_appoint) scopes.push({ key: `institution/${i.id}`, label: i.title, kind: 'institution', id: i.id, admins: i.may_admins });
    for (const t of i.teams) if (t.may_appoint) scopes.push({ key: `team/${t.id}`, label: `${t.title} (team in ${i.title})`, kind: 'team', id: t.id, admins: false });
  }
  for (const t of all.teams) if (t.may_appoint) scopes.push({ key: `team/${t.id}`, label: `${t.title} (team)`, kind: 'team', id: t.id, admins: false });
  const [scopeKey, setScopeKey] = useState(scopes[0]?.key ?? '');
  const [role, setRole] = useState<'approver' | 'admin'>('approver');
  const [kind, setKind] = useState<'person' | 'group'>('person');
  const staff = !!useSession().data?.staff;
  const [person, setPerson] = useState<FoundPerson | null>(null);
  const [member, setMember] = useState<Appointable | null>(null);
  const [group, setGroup] = useState('');
  const [date, setDate] = useState(dateOnly(all.latest_end));
  const scope = scopes.find((s) => s.key === scopeKey);
  const value = kind === 'person' ? (staff ? (person?.principal ?? '') : '') : group.trim();
  const ref = kind === 'person' && !staff ? (member?.ref ?? '') : undefined;
  const appoint = useChange(
    () =>
      api.appoint({
        role: scope?.admins ? role : 'approver',
        scope_kind: scope!.kind,
        scope_id: scope!.id,
        kind,
        value,
        ref,
        ends: endOfDay(date, all.latest_end),
      }),
    () => {
      setPerson(null);
      setMember(null);
      setGroup('');
    },
  );
  if (scopes.length === 0) return <p className="text-sm text-muted">There is no team or institution that you can appoint for.</p>;
  return (
    <form
      className="space-y-4"
      onSubmit={(e) => {
        e.preventDefault();
        appoint.mutate(undefined);
      }}
    >
      <div>
        <label htmlFor="appoint-scope" className="mb-1 block font-medium text-strong">
          For
        </label>
        <select id="appoint-scope" className="field max-w-md" value={scopeKey} onChange={(e) => setScopeKey(e.target.value)}>
          {scopes.map((s) => (
            <option key={s.key} value={s.key}>
              {s.label}
            </option>
          ))}
        </select>
      </div>
      {scope?.admins && (
        <fieldset className="flex flex-wrap gap-4">
          <legend className="mb-1 font-medium text-strong">Role</legend>
          <label className="flex items-center gap-2">
            <input type="radio" name="appoint-role" checked={role === 'approver'} onChange={() => setRole('approver')} /> Approver
          </label>
          <label className="flex items-center gap-2">
            <input type="radio" name="appoint-role" checked={role === 'admin'} onChange={() => setRole('admin')} /> Admin of the institution
          </label>
        </fieldset>
      )}
      <fieldset className="flex flex-wrap gap-4">
        <legend className="mb-1 font-medium text-strong">Who</legend>
        <label className="flex items-center gap-2">
          <input type="radio" name="appoint-kind" checked={kind === 'person'} onChange={() => setKind('person')} /> A person
        </label>
        <label className="flex items-center gap-2">
          <input type="radio" name="appoint-kind" checked={kind === 'group'} onChange={() => setKind('group')} /> A group
        </label>
      </fieldset>
      {kind === 'person' && staff && <FindPerson id="appoint" picked={person} onPick={setPerson} />}
      {kind === 'person' && !staff && scope && <FindMember key={scope.key} scope={scope} picked={member} onPick={setMember} />}
      {kind === 'group' && (
        <div>
          <label htmlFor="appoint-group" className="mb-1 block text-sm font-medium">
            Group, as the identity provider names it
          </label>
          <input id="appoint-group" className="field max-w-md" maxLength={200} spellCheck={false} value={group} onChange={(e) => setGroup(e.target.value)} />
        </div>
      )}
      <div>
        <label htmlFor="appoint-ends" className="mb-1 block font-medium text-strong">
          Ends
        </label>
        <input
          id="appoint-ends"
          type="date"
          className="field max-w-48"
          required
          min={dateOnly(new Date().toISOString())}
          max={dateOnly(all.latest_end)}
          value={date}
          onChange={(e) => setDate(e.target.value)}
        />
        <p className="mt-1 text-sm text-muted">At the latest {dateTime(all.latest_end)}.</p>
      </div>
      <ErrorText error={appoint.error} />
      <button type="submit" className="btn btn-primary" disabled={appoint.isPending || !(value || ref) || !scope}>
        Appoint
      </button>
    </form>
  );
}

// FindMember finds a member of a team of the institution, by name.
function FindMember({ scope, picked, onPick }: { scope: { kind: string; id: string }; picked: Appointable | null; onPick: (p: Appointable) => void }) {
  const [text, setText] = useState('');
  const q = text.trim();
  const found = useQuery({
    queryKey: ['appointable', scope.kind, scope.id, q],
    queryFn: ({ signal }) => api.appointable(scope.kind, scope.id, q, signal),
    enabled: q.length > 0,
    staleTime: 10_000,
  });
  return (
    <>
      <div>
        <label htmlFor="appoint-member" className="mb-1 block text-sm font-medium">
          Find a member of the institution&apos;s teams
        </label>
        <input
          id="appoint-member"
          type="search"
          className="field max-w-md"
          maxLength={200}
          autoComplete="off"
          spellCheck={false}
          placeholder="Name"
          value={text}
          onChange={(e) => setText(e.target.value)}
        />
      </div>
      {q && found.data && (
        <fieldset className="space-y-2">
          <legend className="mb-1 text-sm font-medium">Choose a person</legend>
          {found.data.people.length === 0 && <p className="text-sm text-muted">Nobody in the institution&apos;s teams matches.</p>}
          {found.data.people.map((p) => (
            <label key={p.ref} className="flex items-center gap-3 rounded-sm border border-line p-2">
              <input type="radio" name="appoint-member-pick" checked={picked?.ref === p.ref} onChange={() => onPick(p)} />
              {p.name}
            </label>
          ))}
          {found.data.more && <p className="text-sm text-muted">More people match. Type more of the name.</p>}
        </fieldset>
      )}
      <ErrorText error={found.error} />
    </>
  );
}

function Change({ row: r }: { row: Row }) {
  const [ending, setEnding] = useState(false);
  const extend = useChange(() => api.appoint(change(r)));
  const end = useChange(() => api.endAppointment(change(r)), () => setEnding(false));
  const who = whoText(r.appointment);
  return (
    <>
      <div className="flex flex-wrap gap-2">
        <button type="button" className="btn" aria-label={`Extend ${who} as ${roleName(r).toLowerCase()} of ${r.scope}`} disabled={extend.isPending} onClick={() => extend.mutate(undefined)}>
          {r.appointment.live ? 'Extend' : 'Appoint again'}
        </button>
        {r.appointment.live && (
          <button type="button" className="btn" aria-label={`End ${who} as ${roleName(r).toLowerCase()} of ${r.scope}`} onClick={() => setEnding(true)}>
            End
          </button>
        )}
      </div>
      <ErrorText error={extend.error} />
      {ending && (
        <ConfirmDialog
          title={`End ${who} as ${roleName(r).toLowerCase()} of ${r.scope}?`}
          confirmLabel="End the appointment"
          pending={end.isPending}
          error={end.error}
          onConfirm={() => end.mutate(undefined)}
          onClose={() => setEnding(false)}
        >
          <p>It ends now. Machines already approved stay in.</p>
        </ConfirmDialog>
      )}
    </>
  );
}
