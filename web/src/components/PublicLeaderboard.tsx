'use client';

import { useQuery } from '@tanstack/react-query';
import { hours } from '@/lib/activity';
import { api, type BoardBy, type BoardPeriod, type BoardUnit, type PublicBoard, type PublicGroup } from '@/lib/api';
import { number } from '@/lib/format';
import type { Column, Filter, View } from '@/lib/table';
import { useView } from '@/lib/useView';
import { HowTo, Segmented, Tile, Tiles } from './charts';
import { DataTable } from './DataTable';
import { BoardHours, bys, figures, machineFilter, periods, Pick, pick, rank } from './Leaderboard';
import { Loaded, Page } from './ui';

export const publicUnits: [BoardUnit, string][] = [
  ['teams', 'Teams'],
  ['institutions', 'Institutions'],
];

const how =
  'the rank follows “Rank by” and “Period”; sorting by another column changes the order, not the rank. GPU-hours: hours a job had a GPU. CPU core-hours: processor cores in use by jobs, times hours. Offered: hours the machines were ready for jobs, with or without one running; it is shown, not ranked. Each machine counts toward one team, chosen by its owner, and a team toward one institution. Hours stay with the team a machine counted toward at the time. “Other” adds up all else, also machines in no team; it has no rank, and comes last.';

// PublicLeaderboard is the leaderboard of teams and institutions for anybody,
// without signing in. It shows no person.
export function PublicLeaderboard() {
  const view = useView();
  return (
    <Page title="Leaderboard" actions={<UnitSwitch view={view} />}>
      <p className="text-sm text-muted">Computers lent to research computing, and the computing they gave to research, by team and by institution.</p>
      <PublicStats view={view} />
    </Page>
  );
}

// UnitSwitch chooses teams or institutions.
export function UnitSwitch({ view }: { view: View }) {
  const unit = pick(publicUnits, view.get('unit'));
  // Another unit has other columns and filters.
  const switchTo = (u: BoardUnit) => view.set({ unit: u === 'teams' ? '' : u, sort: '', q: '', institution: '', machines: '' });
  return <Segmented label="Show" value={unit} options={publicUnits} onChange={switchTo} />;
}

// PublicStats are the fleet's totals for the period, its chart, and the
// board of teams or of institutions, as the view chooses them.
export function PublicStats({ view }: { view: View }) {
  const unit = pick(publicUnits, view.get('unit'));
  const period = pick(periods, view.get('period'));
  const by = pick(bys, view.get('by'));
  const board = useQuery({ queryKey: ['public-board', unit, period, by], queryFn: () => api.publicGroups(unit, period, by), refetchInterval: 60_000 });
  const choices = (
    <>
      <Pick id="board-period" label="Period" value={period} options={periods} onChange={(v) => view.set({ period: v === '7d' ? '' : v })} />
      <Pick id="board-by" label="Rank by" value={by} options={bys} onChange={(v) => view.set({ by: v === 'gpu' ? '' : v })} />
    </>
  );
  // The totals and the chart first, then the table.
  return (
    <>
      <Loaded query={board}>{(b) => <Totals board={b} />}</Loaded>
      <BoardHours by={by} unit={unit} anybody />
      <Loaded query={board}>{(b) => <Groups board={b} view={view} choices={choices} />}</Loaded>
    </>
  );
}

function Totals({ board: b }: { board: PublicBoard<PublicGroup> }) {
  const t = b.totals;
  const when = b.period === '7d' ? 'in the last 7 days' : 'all time';
  return (
    <Tiles>
      <Tile name="Machines lending" about="now">
        {number(t.machines)}
      </Tile>
      <Tile name="GPU-hours" about={when}>
        {hours(t.gpu_hours * 3600)}
      </Tile>
      <Tile name="CPU core-hours" about={when}>
        {hours(t.core_hours * 3600)}
      </Tile>
      <Tile name="Jobs finished" about={when}>
        {number(t.jobs)}
      </Tile>
    </Tiles>
  );
}

const others: Record<BoardUnit, string> = { teams: 'Other teams', institutions: 'Other institutions' };

// Of Other, the table shows how many machines, and not what they are.
function otherToo(columns: Column<PublicGroup>[]): Column<PublicGroup>[] {
  const own: Record<string, (e: PublicGroup) => React.ReactNode> = { machines: (e) => number(e.machines), gpu: (e) => hours(e.gpu_hours * 3600) };
  return columns.map((c) => (own[c.key] ? { ...c, cell: (e) => (e.other ? own[c.key](e) : c.cell(e)) } : c));
}

function Groups({ board: b, view, choices }: { board: PublicBoard<PublicGroup>; view: View; choices: React.ReactNode }) {
  const teams = b.unit === 'teams';
  const titleOf = (e: PublicGroup) => (e.other ? others[b.unit] : e.title);
  const title: Column<PublicGroup> = {
    key: 'title',
    head: teams ? 'Team' : 'Institution',
    sort: (e) => e.title,
    cell: (e) => (e.other ? <span className="text-muted">{titleOf(e)}</span> : <span className="font-semibold wrap-anywhere">{e.title}</span>),
  };
  const columns: Column<PublicGroup>[] = teams
    ? [
        rank(),
        title,
        {
          key: 'institution',
          head: 'Institution',
          sort: (e) => e.institution,
          cell: (e) => (e.institution ? <span className="wrap-anywhere">{e.institution}</span> : <span className="text-muted">—</span>),
        },
        ...otherToo(figures<PublicGroup>()),
      ]
    : [
        rank(),
        title,
        { key: 'teams', head: 'Teams', kind: 'number', figures: true, down: true, sort: (e) => e.teams ?? 0, cell: (e) => (e.other ? '—' : (e.teams ?? 0)) },
        ...otherToo(figures<PublicGroup>()),
      ];
  const machines = machineFilter<PublicGroup>();
  const kinds: Filter<PublicGroup> = { ...machines, values: (e) => (e.other ? [] : machines.values(e)) };
  return (
    <>
      <DataTable
        label={teams ? 'Teams leaderboard' : 'Institutions leaderboard'}
        noun="board"
        small={0}
        wide
        rows={b.entries}
        rowKey={(e) => String(b.entries.indexOf(e))}
        view={view}
        extra={choices}
        columns={columns}
        filters={teams ? [{ key: 'institution', head: 'Institution', values: (e) => e.institution ?? [] }, kinds] : [kinds]}
        words={(e) => [titleOf(e), e.institution ?? '']}
        placeholder={teams ? 'Team or institution' : 'Institution'}
        sort="rank"
        last={(e) => !!e.other}
        empty={teams ? 'No team is on the leaderboard yet.' : 'No institution is on the leaderboard yet.'}
      />
      <HowTo>{how}</HowTo>
    </>
  );
}
