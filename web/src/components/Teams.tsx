'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { api, type Team } from '@/lib/api';
import { useChange, useSession } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';
import { DataTable } from './DataTable';
import { Badge, ErrorText } from './ui';

export const role = (t: Team) => (t.lead ? 'Lead' : t.member ? 'Member' : t.asked ? 'Asked to join' : '');

export function TeamLink({ team }: { team: { id: string; title: string } }) {
  return (
    <Link href={`/teams/${team.id}`} prefetch={false} className="link font-semibold wrap-anywhere">
      {team.title}
    </Link>
  );
}

// TeamName links to a team that the viewer may open: a visible one, or one
// they are in or asked to join, or any for staff.
function TeamName({ team: t }: { team: Team }) {
  const staff = useSession().data?.staff ?? false;
  if (t.visible || t.member || t.asked || staff) return <TeamLink team={t} />;
  return <span className="font-semibold wrap-anywhere">{t.title}</span>;
}

const columns: Column<Team>[] = [
  {
    key: 'title',
    head: 'Team',
    sort: (t) => t.title,
    cell: (t) => (
      <>
        <TeamName team={t} />
        {!t.visible && (
          <span className="ml-2">
            <Badge tone="idle">Not yet visible</Badge>
          </span>
        )}
      </>
    ),
  },
  {
    key: 'institution',
    head: 'Institution',
    sort: (t) => t.institution?.title,
    cell: (t) =>
      t.institution ? (
        <Link href={`/institutions/${t.institution.id}`} prefetch={false} className="link wrap-anywhere">
          {t.institution.title}
        </Link>
      ) : (
        <span className="text-muted">none</span>
      ),
  },
  { key: 'machines', head: 'Machines', kind: 'number', down: true, sort: (t) => t.machines, cell: (t) => t.machines },
  { key: 'you', head: 'You', sort: (t) => role(t), cell: (t) => (t.member || t.asked ? role(t) : <AskButton team={t} />) },
];

const filters: Filter<Team>[] = [
  { key: 'you', head: 'You', values: (t) => role(t) || 'Not in it' },
  { key: 'institution', head: 'Institution', values: (t) => t.institution?.title ?? 'None' },
  { key: 'visible', head: 'Visible', values: (t) => (t.visible ? 'Visible' : 'Not yet visible') },
];

// TeamTable lists teams, sorted and filtered. With you, it says what the
// viewer is in each, with a way to ask to join.
export function TeamTable({ teams, label, prefix, you = true }: { teams: Team[]; label: string; prefix: string; you?: boolean }) {
  const view = useView(prefix);
  return (
    <DataTable
      label={label}
      noun={prefix}
      rows={teams}
      rowKey={(t) => t.id}
      view={view}
      columns={you ? columns : columns.filter((c) => c.key !== 'you')}
      filters={you ? filters : filters.filter((f) => f.key !== 'you')}
      words={(t) => [t.title, t.institution?.title ?? '']}
      placeholder="Team or institution"
      sort="title"
    />
  );
}

function AskButton({ team: t }: { team: Team }) {
  const ask = useChange(() => api.askTeam(t.id, ''));
  return (
    <>
      <button type="button" className="btn" disabled={ask.isPending} onClick={() => ask.mutate(undefined)}>
        Ask to join <span className="sr-only">{t.title}</span>
      </button>
      <ErrorText error={ask.error} />
    </>
  );
}

// CreateTeam makes a team, which nobody else sees until staff make it visible.
// Staff may make it visible at once and put it into an institution too.
export function CreateTeam({ onCreated }: { onCreated: (t: Team) => void }) {
  const staff = useSession().data?.staff ?? false;
  const [title, setTitle] = useState('');
  const [inst, setInst] = useState('');
  const [visible, setVisible] = useState(true);
  const create = useChange(() => api.createTeam(title, staff ? { institution: inst, visible } : undefined), onCreated);
  return (
    <form
      className="space-y-3"
      onSubmit={(e) => {
        e.preventDefault();
        create.mutate(undefined);
      }}
    >
      <p className="text-sm">{staff ? 'You become its lead.' : 'You become its lead. Nobody else sees it until staff make it visible.'}</p>
      <div className="max-w-96">
        <label htmlFor="team-title" className="mb-1 block text-sm font-medium">
          Name
        </label>
        <input id="team-title" className="field" maxLength={80} value={title} onChange={(e) => setTitle(e.target.value)} />
      </div>
      {staff && (
        <label className="flex items-start gap-3 text-sm">
          <input type="checkbox" className="mt-1" checked={visible} onChange={(e) => setVisible(e.target.checked)} />
          <span>Visible: anyone signed in can see this team and ask to join, and it is ranked.</span>
        </label>
      )}
      {staff && <InstitutionChoice id="team-new-inst" label="Institution (optional)" value={inst} onChange={setInst} none="None" />}
      <button type="submit" className="btn btn-primary" disabled={!title.trim() || create.isPending}>
        Create
      </button>
      <ErrorText error={create.error} />
    </form>
  );
}

// InstitutionChoice picks an institution, leaving out except.
export function InstitutionChoice({
  id,
  label,
  value,
  onChange,
  none,
  except,
}: {
  id: string;
  label: string;
  value: string;
  onChange: (id: string) => void;
  none: string;
  except?: string;
}) {
  const list = useQuery({ queryKey: ['institutions'], queryFn: api.institutions });
  const all = (list.data ?? []).filter((i) => i.id !== except);
  return (
    <div className="max-w-96">
      <label htmlFor={id} className="mb-1 block text-sm font-medium">
        {label}
      </label>
      <select id={id} className="field" value={value} disabled={!list.data} onChange={(e) => onChange(e.target.value)}>
        <option value="">{none}</option>
        {all.map((i) => (
          <option key={i.id} value={i.id}>
            {i.title}
          </option>
        ))}
      </select>
      <ErrorText error={list.error} />
    </div>
  );
}
