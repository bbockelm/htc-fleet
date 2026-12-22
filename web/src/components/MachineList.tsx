'use client';

import Link from 'next/link';
import type { MachineSummary } from '@/lib/api';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';
import { DataTable } from './DataTable';
import { PersonName, personKey, personNames, personWords } from './Person';
import { AgentVersion, Ago, StateBadge, stateName } from './ui';

const columns: Column<MachineSummary>[] = [
  {
    key: 'name',
    head: 'Machine',
    sort: (m) => m.label,
    cell: (m) => (
      <>
        <Link href={`/machines/${m.id}`} prefetch={false} className="link text-base font-semibold wrap-anywhere md:text-sm">
          {m.label}
        </Link>
        {m.hostname && m.hostname !== m.label && <div className="break-all text-muted">{m.hostname}</div>}
      </>
    ),
  },
  { key: 'state', head: 'State', sort: (m) => stateName(m.state.key), cell: (m) => <StateBadge state={m.state} /> },
  {
    key: 'owner',
    head: 'Owner',
    sort: (m) => `${m.owner}\n${m.owner_person?.principal ?? ''}`,
    cell: (m) => <PersonName person={m.owner_person} fallback={m.owner} />,
  },
  { key: 'profile', head: 'Profile', sort: (m) => m.profile, cell: (m) => m.profile || 'none' },
  {
    key: 'release',
    head: 'Release',
    kind: 'version',
    sort: (m) => m.running,
    cell: (m) => (
      <>
        {m.running || 'none'}
        {m.release && m.release !== m.running && <div className="text-muted">should run {m.release}</div>}
      </>
    ),
  },
  {
    key: 'zygote',
    head: 'htc-zygote',
    kind: 'version',
    sort: (m) => m.agent.version,
    cell: (m) => (
      <>
        <AgentVersion agent={m.agent} />
        {m.agent.updates !== 'on' && m.agent.updates !== 'package-on' && m.agent.text && <div className="text-muted">{m.agent.text}</div>}
      </>
    ),
  },
  { key: 'seen', head: 'Last contact', kind: 'time', down: true, sort: (m) => m.seen_at, cell: (m) => <Ago at={m.seen_at} /> },
];

const updates: Record<string, string> = {
  current: 'Current',
  older: 'Older version',
  failing: 'Update failing',
  on: 'Updates automatically',
  package: 'Updated by a package manager',
  'package-on': 'Updates itself from a package',
  'package-local': 'Updates itself from a package, by its own settings',
  off: 'Turned off by the owner',
};

const filters: Filter<MachineSummary>[] = [
  { key: 'state', head: 'State', values: (m) => m.state.key, name: stateName },
  // Its choices are named by the list.
  { key: 'owner', head: 'Owner', values: (m) => personKey(m.owner_person, m.owner) },
  { key: 'profile', head: 'Profile', values: (m) => m.profile || 'none' },
  { key: 'release', head: 'Release', kind: 'version', values: (m) => m.running || 'none' },
  { key: 'zygote', head: 'htc-zygote', kind: 'version', values: (m) => m.agent.version || 'unknown' },
  {
    key: 'updates',
    head: 'Updates',
    values: (m) => [m.agent.current === true ? 'current' : '', m.agent.current === false ? 'older' : '', m.agent.error ? 'failing' : '', m.agent.updates],
    name: (v) => updates[v] ?? v,
  },
];

export function MachineList({ machines, owners = false }: { machines: MachineSummary[]; owners?: boolean }) {
  const view = useView();
  const keep = (c: { key: string }) => owners || c.key !== 'owner';
  const owner = personNames(machines, (m) => [m.owner_person, m.owner]);
  const named = filters.filter(keep).map((f) => (f.key === 'owner' ? { ...f, name: owner } : f));
  return (
    <DataTable
      label="Machines"
      noun="machines"
      rows={machines}
      rowKey={(m) => m.id}
      view={view}
      columns={columns.filter(keep)}
      filters={named}
      words={(m) => [m.id, m.label, m.hostname, m.product, m.arch, ...(owners ? [m.owner, ...personWords(m.owner_person)] : []), m.profile, m.release, m.running, m.agent.version]}
      placeholder={owners ? 'Name, owner, profile or release' : 'Name, profile or release'}
      sort="name"
    />
  );
}
