'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { bytes, hours, known, moved, nowState, offered, stateNames } from '@/lib/activity';
import type { ActivityBucket, ActivityMachine, ActivityTotals, MachineSummary } from '@/lib/api';
import { fleetDays } from '@/lib/days';
import { useView } from '@/lib/useView';
import type { Column, Filter, View } from '@/lib/table';
import { MiniDays } from './charts';
import { DataTable } from './DataTable';
import { personKey, personNames, personWords } from './Person';
import { Badge, StateBadge, stateName } from './ui';

export interface Row {
  m: ActivityMachine;
  // what the service says of it, if it is still listed
  s?: MachineSummary;
}

// nowOf is what a machine does now, or else its state, as a key and a name.
function nowOf(r: Row, own: boolean): { key: string; name: string } {
  const n = r.s && nowState(r.m.now, r.s.state, own);
  if (n) return n;
  if (r.s) return { key: r.s.state.key, name: stateName(r.s.state.key) };
  return { key: 'off', name: 'Offline' };
}

function Now({ row: r, own }: { row: Row; own: boolean }) {
  const n = r.s && nowState(r.m.now, r.s.state, own);
  if (n) return <Badge tone={n.tone}>{n.name}</Badge>;
  return r.s ? <StateBadge state={r.s.state} /> : <Badge tone="bad">Offline</Badge>;
}

const h = (seconds: number | undefined) => `${hours(seconds)} h`;
const gpuCell = (r: Row) =>
  r.m.gpus ? (
    hours(r.m.totals.gpu_s)
  ) : (
    <span className="text-muted" title="This machine has no GPU">
      no GPU
    </span>
  );
const sent = (t: ActivityTotals) => known(t) > 0;

// Week is a machine's 7 days, from the list or asked for.
function Week({ row: r, own }: { row: Row; own: boolean }) {
  const asked = useQuery({ queryKey: ['days', r.m.id], queryFn: () => fleetDays(r.m.id), enabled: !r.m.days && sent(r.m.totals), staleTime: 300_000 });
  if (!sent(r.m.totals)) return <span className="text-xs text-muted">No reports yet</span>;
  return <MiniDays machine={r.m.label || r.m.id} days={r.m.days ?? (asked.data as ActivityBucket[] | undefined)} gpus={r.m.gpus} names={stateNames(own)} />;
}

function figure(key: string, head: string, value: (r: Row) => number | undefined, cell: (r: Row) => React.ReactNode): Column<Row> {
  return { key, head, kind: 'number', figures: true, down: true, sort: (r) => value(r) ?? -1, cell };
}

export function columns(owners: boolean): Column<Row>[] {
  const own = !owners;
  return [
    {
      key: 'name',
      head: 'Machine',
      sort: (r) => r.m.label,
      cell: (r) => (
        <>
          <Link href={`/machines/${r.m.id}`} prefetch={false} className="link font-semibold wrap-anywhere">
            {r.m.label || r.m.id}
          </Link>
          {owners && r.m.product && <div className="text-xs text-muted">{r.m.product}</div>}
        </>
      ),
    },
    ...(owners
      ? [{ key: 'owner', head: 'Owner', sort: (r: Row) => r.m.owner, cell: (r: Row) => <span className="wrap-anywhere">{r.m.owner_person?.name || r.m.owner}</span> }]
      : []),
    { key: 'now', head: 'Now', sort: (r) => nowOf(r, own).name, cell: (r) => <Now row={r} own={own} /> },
    { key: 'week', head: '7 day', cell: (r) => <Week row={r} own={own} /> },
    figure('work', 'Running jobs', (r) => r.m.totals.states.working ?? 0, (r) => h(r.m.totals.states.working)),
    ...(owners ? [figure('own', 'In use by owner', (r) => r.m.totals.states.owner ?? 0, (r) => h(r.m.totals.states.owner))] : []),
    figure('offered', 'Offered', (r) => offered(r.m.totals), (r) => h(offered(r.m.totals))),
    figure('gpu', 'GPU-hours', (r) => (r.m.gpus ? r.m.totals.gpu_s : undefined), gpuCell),
    figure('cpu', owners ? 'Core-hours' : 'CPU core-hours', (r) => r.m.totals.cpu_core_s, (r) => hours(r.m.totals.cpu_core_s)),
    figure('jobs', owners ? 'Jobs' : 'Jobs finished', (r) => r.m.totals.jobs_done, (r) => r.m.totals.jobs_done.toLocaleString()),
    figure('bytes', owners ? 'Data' : 'Data moved', (r) => moved(r.m.totals), (r) => {
      const n = moved(r.m.totals);
      return n === undefined ? '' : bytes(n);
    }),
  ];
}

export function filters(rows: Row[], owners: boolean): Filter<Row>[] {
  const own = !owners;
  const names = new Map(rows.map((r) => [nowOf(r, own).key, nowOf(r, own).name]));
  const list: Filter<Row>[] = [{ key: 'now', head: 'Now', values: (r) => nowOf(r, own).key, name: (k) => names.get(k) ?? k }];
  if (owners) list.push({ key: 'owner', head: 'Owner', values: (r) => personKey(r.m.owner_person, r.m.owner), name: personNames(rows, (r) => [r.m.owner_person, r.m.owner]) });
  list.push(
    { key: 'kind', head: 'Kind', values: (r) => r.m.product || 'Unknown' },
    { key: 'gpu', head: 'GPU', values: (r) => (r.m.gpus ? 'With a GPU' : 'No GPU') },
  );
  return list;
}

// ContributionTable lists machines with what they did. pick adds a box to
// each row.
export function ContributionTable({
  rows,
  view,
  owners,
  pick,
  actions,
}: {
  rows: Row[];
  view: View;
  owners: boolean;
  pick?: { has: (id: string) => boolean; set: (id: string, on: boolean) => void };
  actions?: (matching: Row[]) => React.ReactNode;
}) {
  const base = columns(owners);
  const cols: Column<Row>[] = pick
    ? [
        {
          key: 'pick',
          head: 'In chart',
          cell: (r) => (
            <input type="checkbox" className="size-4.5" aria-label={`Show ${r.m.label || r.m.id} in the chart`} checked={pick.has(r.m.id)} onChange={(e) => pick.set(r.m.id, e.target.checked)} />
          ),
        },
        ...base,
      ]
    : base;
  return (
    <DataTable
      label={owners ? 'Machines in the fleet' : 'Machines'}
      noun="machines"
      wide
      rows={rows}
      rowKey={(r) => r.m.id}
      view={view}
      columns={cols}
      filters={filters(rows, owners)}
      words={(r) => [r.m.id, r.m.label, r.m.product, ...(owners ? [r.m.owner, ...personWords(r.m.owner_person)] : [])]}
      placeholder={owners ? 'Machine or owner' : 'Machine'}
      sort={owners ? '-work' : 'name'}
      actions={actions}
    />
  );
}

// joined puts what machines did with what the service says of them.
export function joined(machines: ActivityMachine[], summaries: MachineSummary[] | undefined): Row[] {
  const by = new Map((summaries ?? []).map((s) => [s.id, s]));
  return machines.map((m) => ({ m, s: by.get(m.id) }));
}

// anySent says whether any machine sent what it did.
export const anySent = (rows: Row[]) => rows.some((r) => sent(r.m.totals));


// software are the filters of the list of the machines' software.
export const software = ['state', 'profile', 'release', 'zygote', 'updates'];

// useShow is which list a page shows: what the machines did, or their
// software. A filter of the software list in the address shows that one.
export function useShow() {
  const view = useView();
  const show: 'did' | 'software' = view.get('view') === 'software' || software.some((k) => view.get(k)) ? 'software' : 'did';
  const set = (v: 'did' | 'software') => view.set({ view: v === 'did' ? '' : v, sort: '', ...Object.fromEntries([...software, 'now', 'kind', 'gpu'].map((k) => [k, ''])) });
  return [view, show, set] as const;
}

export const shows: ['did' | 'software', string][] = [
  ['did', 'What they did'],
  ['software', 'Software'],
];

