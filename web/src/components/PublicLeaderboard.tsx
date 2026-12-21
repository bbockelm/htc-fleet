'use client';

import { useQuery } from '@tanstack/react-query';
import { hours } from '@/lib/activity';
import { api, type BoardBy, type BoardPeriod, type BoardUnit, type PublicContributor, type PublicGroup, type PublicTotals } from '@/lib/api';
import { number } from '@/lib/format';
import type { Column } from '@/lib/table';
import { useView } from '@/lib/useView';
import { HowTo, Segmented, Tile, Tiles } from './charts';
import { DataTable } from './DataTable';
import { BoardHours, bys, figures, machineFilter, periods, Pick, pick, rank, type Unit, units } from './Leaderboard';
import { Loaded, Page } from './ui';

const how =
  'the rank follows “Rank by” and “Period”; sorting by another column changes the order, not the rank. GPU-hours: hours a job had a GPU. CPU core-hours: processor cores in use by jobs, times hours. Only time spent running jobs counts toward the rank.';

// PublicLeaderboard is the leaderboard for anybody, without signing in. People
// appear by the name they chose to show there, or as “A contributor”.
export function PublicLeaderboard() {
  const view = useView();
  const unit = pick(units, view.get('unit'));
  const period = pick(periods, view.get('period'));
  const by = pick(bys, view.get('by'));
  const switchTo = (u: Unit) => view.set({ unit: u === 'people' ? '' : u, sort: '', q: '', institution: '', machines: '' });
  const choices = (
    <>
      <Pick id="board-period" label="Period" value={period} options={periods} onChange={(v) => view.set({ period: v === '7d' ? '' : v })} />
      <Pick id="board-by" label="Rank by" value={by} options={bys} onChange={(v) => view.set({ by: v === 'gpu' ? '' : v })} />
    </>
  );
  return (
    <Page title="Leaderboard" actions={<Segmented label="Show" value={unit} options={units} onChange={switchTo} />}>
      <p className="text-sm text-muted">Computers lent to research computing, ranked by the computing they gave to research.</p>
      <BoardHours by={by} anybody />
      {unit === 'people' ? <People period={period} by={by} choices={choices} /> : <Groups unit={unit} period={period} by={by} choices={choices} />}
    </Page>
  );
}

function Totals({ totals: t, period }: { totals: PublicTotals; period: BoardPeriod }) {
  const when = period === '7d' ? 'in the last 7 days' : 'all time';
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

function People({ period, by, choices }: { period: BoardPeriod; by: BoardBy; choices: React.ReactNode }) {
  const view = useView();
  const board = useQuery({ queryKey: ['public-board', 'people', period, by], queryFn: () => api.publicPeople(period, by), refetchInterval: 60_000 });
  return (
    <Loaded query={board}>
      {(b) => (
        <>
          <Totals totals={b.totals} period={period} />
          <DataTable
            label="Leaderboard"
            noun="board"
            small={0}
            wide
            rows={b.entries}
            rowKey={(e) => String(b.entries.indexOf(e))}
            view={view}
            extra={choices}
            columns={[
              rank<PublicContributor>(),
              {
                key: 'name',
                head: 'Contributor',
                sort: (e) => e.name ?? '~',
                cell: (e) => (e.name ? <span className="wrap-anywhere">{e.name}</span> : <span className="text-muted">A contributor</span>),
              },
              ...figures<PublicContributor>(),
            ]}
            filters={[machineFilter<PublicContributor>()]}
            words={(e) => [e.name ?? 'A contributor']}
            placeholder="Name"
            sort="rank"
            empty="Nobody’s machines have run jobs in this period yet."
          />
          <HowTo>
            {how} Offered: hours the machines were ready for jobs, with or without one running; it is shown, not ranked. People appear as “A contributor” unless
            they chose to show their name here.
          </HowTo>
        </>
      )}
    </Loaded>
  );
}

function Groups({ unit, period, by, choices }: { unit: BoardUnit; period: BoardPeriod; by: BoardBy; choices: React.ReactNode }) {
  const view = useView();
  const board = useQuery({ queryKey: ['public-board', unit, period, by], queryFn: () => api.publicGroups(unit, period, by), refetchInterval: 60_000 });
  const teams = unit === 'teams';
  const title: Column<PublicGroup> = {
    key: 'title',
    head: teams ? 'Team' : 'Institution',
    sort: (e) => e.title,
    cell: (e) => <span className="font-semibold wrap-anywhere">{e.title}</span>,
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
        ...figures<PublicGroup>(),
      ]
    : [rank(), title, { key: 'teams', head: 'Teams', kind: 'number', figures: true, down: true, sort: (e) => e.teams ?? 0, cell: (e) => e.teams ?? 0 }, ...figures<PublicGroup>()];
  return (
    <Loaded query={board}>
      {(b) => (
        <>
          <Totals totals={b.totals} period={period} />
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
            filters={teams ? [{ key: 'institution', head: 'Institution', values: (e) => e.institution ?? 'None' }, machineFilter<PublicGroup>()] : []}
            words={(e) => [e.title, e.institution ?? '']}
            placeholder={teams ? 'Team or institution' : 'Institution'}
            sort="rank"
            empty={teams ? 'There are no teams yet.' : 'There are no institutions yet.'}
          />
          <HowTo>
            {how} Each machine counts toward one team, chosen by its owner, and a team toward one institution. Hours stay with the team a machine counted toward at
            the time.
          </HowTo>
        </>
      )}
    </Loaded>
  );
}
