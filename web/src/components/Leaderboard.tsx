'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { api, type Board, type BoardBy, type BoardEntry, type BoardPeriod, type BoardUnit } from '@/lib/api';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';
import { DataTable } from './DataTable';
import { Loaded } from './ui';

const units: [BoardUnit, string][] = [
  ['teams', 'Teams'],
  ['institutions', 'Institutions'],
];
const periods: [BoardPeriod, string][] = [
  ['7d', 'Last 7 days'],
  ['all', 'All time'],
];
const bys: [BoardBy, string][] = [
  ['gpu', 'GPU hours'],
  ['cpu', 'Core hours'],
];

const pick = <T extends string>(list: [T, string][], v: string): T => list.find(([k]) => k === v)?.[0] ?? list[0][0];
const hours = (h: number | null) => (h === null ? '' : h.toLocaleString(undefined, { maximumFractionDigits: 1 }));

function columns(board: Board): Column<BoardEntry>[] {
  const teams = board.unit === 'teams';
  const ready = board.totals === 'ready';
  const list: (Column<BoardEntry> | false)[] = [
    ready && { key: 'rank', head: 'Rank', kind: 'number', sort: (e) => e.rank, cell: (e) => e.rank ?? '' },
    {
      key: 'title',
      head: teams ? 'Team' : 'Institution',
      sort: (e) => e.title,
      cell: (e) => (
        <Link href={`/${teams ? 'teams' : 'institutions'}/${e.id}`} prefetch={false} className="link font-semibold wrap-anywhere">
          {e.title}
        </Link>
      ),
    },
    teams && {
      key: 'institution',
      head: 'Institution',
      sort: (e) => e.institution?.title,
      cell: (e) =>
        e.institution ? (
          <Link href={`/institutions/${e.institution.id}`} prefetch={false} className="link wrap-anywhere">
            {e.institution.title}
          </Link>
        ) : (
          <span className="text-muted">none</span>
        ),
    },
    !teams && { key: 'teams', head: 'Teams', kind: 'number', down: true, sort: (e) => e.teams ?? 0, cell: (e) => e.teams ?? 0 },
    { key: 'machines', head: 'Machines', kind: 'number', down: true, sort: (e) => e.machines, cell: (e) => e.machines },
    ready && { key: 'gpu', head: 'GPU hours', kind: 'number', down: true, sort: (e) => e.gpu_hours, cell: (e) => hours(e.gpu_hours) },
    ready && { key: 'cpu', head: 'Core hours', kind: 'number', down: true, sort: (e) => e.core_hours, cell: (e) => hours(e.core_hours) },
    ready && { key: 'hours', head: 'Hours working', kind: 'number', down: true, sort: (e) => e.hours, cell: (e) => hours(e.hours) },
  ];
  return list.filter((c): c is Column<BoardEntry> => c !== false);
}

const filters: Filter<BoardEntry>[] = [{ key: 'institution', head: 'Institution', values: (e) => e.institution?.title ?? 'None' }];

// Leaderboard ranks visible teams, or institutions, by what their machines
// did. A machine counts toward one team at a time, and a team toward one
// institution.
export function Leaderboard() {
  const view = useView();
  const unit = pick(units, view.get('unit'));
  const period = pick(periods, view.get('period'));
  const by = pick(bys, view.get('by'));
  const board = useQuery({ queryKey: ['board', unit, period, by], queryFn: () => api.board(unit, period, by), refetchInterval: 60_000 });
  // Another unit has other columns and filters.
  const switchTo = (u: BoardUnit) => view.set({ unit: u === 'teams' ? '' : u, sort: '', q: '', institution: '' });
  return (
    <div className="space-y-4">
      <div role="group" aria-label="Show" className="flex flex-wrap gap-2">
        {units.map(([u, label]) => (
          <button key={u} type="button" aria-pressed={unit === u} className={unit === u ? 'btn btn-primary' : 'btn'} onClick={() => switchTo(u)}>
            {label}
          </button>
        ))}
      </div>
      <Loaded query={board}>
        {(b) => (
          <>
            {b.totals === 'ready' ? (
              <div className="flex flex-wrap gap-3">
                <Select id="board-period" label="Period" value={period} options={periods} onChange={(v) => view.set({ period: v === '7d' ? '' : v })} />
                <Select id="board-by" label="Rank by" value={by} options={bys} onChange={(v) => view.set({ by: v === 'gpu' ? '' : v })} />
              </div>
            ) : (
              <p className="text-sm">Hours are not counted yet. Until they are, {b.unit} are listed by name.</p>
            )}
            {b.entries.length === 0 ? (
              <p className="text-sm">{b.unit === 'teams' ? 'No team is visible yet.' : 'There are no institutions yet.'}</p>
            ) : (
              <DataTable
                label={b.unit === 'teams' ? 'Teams' : 'Institutions'}
                noun="board"
                rows={b.entries}
                rowKey={(e) => e.id}
                view={view}
                columns={columns(b)}
                filters={b.unit === 'teams' ? filters : []}
                words={(e) => [e.title, e.institution?.title ?? '']}
                placeholder={b.unit === 'teams' ? 'Team or institution' : 'Institution'}
                sort={b.totals === 'ready' ? 'rank' : 'title'}
              />
            )}
            <p className="text-sm text-muted">
              Each machine counts toward one team, chosen by its owner, and a team toward one institution. Hours stay with the team a machine counted toward at
              the time.
              {b.totals === 'ready' && ' The rank follows the period and what it ranks by; sorting by another column changes the order, not the rank.'}
            </p>
          </>
        )}
      </Loaded>
    </div>
  );
}

function Select<T extends string>({ id, label, value, options, onChange }: { id: string; label: string; value: T; options: [T, string][]; onChange: (v: T) => void }) {
  return (
    <div>
      <label htmlFor={id} className="mb-1 block text-sm font-medium">
        {label}
      </label>
      <select id={id} className="field" value={value} onChange={(e) => onChange(e.target.value as T)}>
        {options.map(([v, l]) => (
          <option key={v} value={v}>
            {l}
          </option>
        ))}
      </select>
    </div>
  );
}
