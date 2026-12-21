'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { hours, nth } from '@/lib/activity';
import { api, type BoardBy, type BoardChart, type BoardEntry, type BoardPeriod, type BoardSelf, type BoardUnit, type Contributor } from '@/lib/api';
import { number, personText } from '@/lib/format';
import { useChange, useSession } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';
import { HowTo, Segmented, SeriesBars, SeriesToggles, type Series } from './charts';
import { DataTable } from './DataTable';
import { Badge, Card, ErrorText, Loaded, Page } from './ui';

export type Unit = 'people' | BoardUnit;

export const units: [Unit, string][] = [
  ['people', 'People'],
  ['teams', 'Teams'],
  ['institutions', 'Institutions'],
];
export const periods: [BoardPeriod, string][] = [
  ['7d', '7 day'],
  ['all', 'All time'],
];
export const bys: [BoardBy, string][] = [
  ['gpu', 'GPU-hours'],
  ['cpu', 'CPU core-hours'],
];

export const pick = <T extends string>(list: [T, string][], v: string): T => list.find(([k]) => k === v)?.[0] ?? list[0][0];

const intro: Record<Unit, string> = {
  people: 'Everyone who lends machines to the pool, by the computing their machines gave to research. Only time spent running jobs counts toward the rank.',
  teams: 'Teams of people who lend machines to the pool, by the computing their machines gave to research. Only time spent running jobs counts.',
  institutions: 'Institutions, by the computing that the machines of their teams gave to research. Only time spent running jobs counts.',
};

// What every entry has.
export interface Row {
  rank: number | null;
  machines: number;
  products: string[];
  gpus: boolean;
  gpu_hours: number;
  core_hours: number;
  hours: number;
  offered_hours: number;
  jobs: number;
}

const h = (n: number) => hours(n * 3600);

// GPU-hours of entries without a GPU are not a number.
function gpuCell(r: Row) {
  if (r.gpu_hours > 0 || r.gpus) return h(r.gpu_hours);
  return (
    <span className="text-muted" title="No GPU">
      no GPU
    </span>
  );
}

const kinds = (r: Row) => (r.products.length > 0 ? r.products.join(', ') : 'unknown');

export function figures<T extends Row>(): Column<T>[] {
  return [
    { key: 'machines', head: 'Machines', kind: 'number', down: true, sort: (r) => r.machines, cell: (r) => (r.machines > 0 ? `${r.machines} · ${kinds(r)}` : '0') },
    { key: 'gpu', head: 'GPU-hours', kind: 'number', figures: true, down: true, sort: (r) => r.gpu_hours, cell: gpuCell },
    { key: 'cpu', head: 'CPU core-hours', kind: 'number', figures: true, down: true, sort: (r) => r.core_hours, cell: (r) => h(r.core_hours) },
    { key: 'hours', head: 'Hours running jobs', kind: 'number', figures: true, down: true, sort: (r) => r.hours, cell: (r) => h(r.hours) },
    { key: 'jobs', head: 'Jobs finished', kind: 'number', figures: true, down: true, sort: (r) => r.jobs, cell: (r) => number(r.jobs) },
    {
      key: 'offered',
      head: 'Offered hours',
      kind: 'number',
      figures: true,
      down: true,
      sort: (r) => r.offered_hours,
      cell: (r) => <span className="text-muted">{h(r.offered_hours)}</span>,
    },
  ];
}

export const rank = <T extends Row>(): Column<T> => ({
  key: 'rank',
  head: 'Rank',
  kind: 'number',
  figures: true,
  sort: (r) => r.rank,
  cell: (r) => r.rank ?? <span className="text-muted">—</span>,
});

export const machineFilter = <T extends Row>(): Filter<T> => ({ key: 'machines', head: 'Machines', values: (r) => (r.machines > 0 ? kinds(r) : 'None') });

// Leaderboard ranks people, teams or institutions by what their machines did.
export function Leaderboard() {
  const view = useView();
  const unit = pick(units, view.get('unit'));
  const period = pick(periods, view.get('period'));
  const by = pick(bys, view.get('by'));
  const session = useSession().data;
  const staff = session?.staff ?? false;
  // Another unit has other columns and filters.
  const switchTo = (u: Unit) => view.set({ unit: u === 'people' ? '' : u, sort: '', q: '', institution: '', machines: '' });
  const choices = (
    <>
      <Pick id="board-period" label="Period" value={period} options={periods} onChange={(v) => view.set({ period: v === '7d' ? '' : v })} />
      <Pick id="board-by" label="Rank by" value={by} options={bys} onChange={(v) => view.set({ by: v === 'gpu' ? '' : v })} />
    </>
  );
  return (
    <Page title="Leaderboard" actions={<Segmented label="Show" value={unit} options={units} onChange={switchTo} />}>
      <p className="text-sm text-muted">{intro[unit]}</p>
      {staff && session?.public_board && (
        <p className="text-[0.8125rem] text-muted">
          <Link href="/public/leaderboard" prefetch={false} className="link">
            Public leaderboard
          </Link>
          : anybody can read it, without signing in. It names only the people who chose to show their name there.
        </p>
      )}
      <BoardHours by={by} />
      {unit === 'people' ? (
        <People period={period} by={by} staff={staff} publicBoard={session?.public_board ?? false} choices={choices} />
      ) : (
        <Groups unit={unit} period={period} by={by} staff={staff} choices={choices} />
      )}
    </Page>
  );
}

function People({
  period,
  by,
  staff,
  publicBoard,
  choices,
}: {
  period: BoardPeriod;
  by: BoardBy;
  staff: boolean;
  publicBoard: boolean;
  choices: React.ReactNode;
}) {
  const view = useView();
  const board = useQuery({ queryKey: ['board', 'people', period, by], queryFn: () => api.peopleBoard(period, by), refetchInterval: 60_000 });
  return (
    <Loaded query={board}>
      {(b) => (
        <>
          <DataTable
            label="Leaderboard"
            noun="board"
            small={0}
            wide
            rows={b.entries}
            rowKey={(e) => String(b.entries.indexOf(e))}
            rowClass={(e) => (e.you ? 'bg-busy-bg' : '')}
            view={view}
            extra={choices}
            columns={[
              rank<Contributor>(),
              { key: 'name', head: 'Contributor', sort: (e) => (e.you ? '' : (e.name ?? '~')), cell: (e) => <Name entry={e} you={b.you} staff={staff} /> },
              ...figures<Contributor>(),
              ...(staff ? [{ key: 'hide', head: '', cell: (e: Contributor) => e.person?.principal && <HideButton entry={e} /> }] : []),
            ]}
            filters={[machineFilter<Contributor>()]}
            words={(e) => [e.name ?? 'A contributor', ...(e.you ? ['you'] : []), ...(e.person ? [personText(e.person)] : [])]}
            placeholder="Name"
            sort="rank"
            empty="Nobody’s machines have run jobs in this period yet."
          />
          <HowTo>
            the rank follows “Rank by” and “Period”; sorting by another column changes the order, not the rank. GPU-hours: hours a job had a GPU. CPU core-hours:
            processor cores in use by jobs, times hours. Offered: hours the machines were ready for jobs, with or without one running; it is shown, not ranked.
            Jobs you send to your own machine count. People who have not chosen a name appear as “A contributor”.
          </HowTo>
          {staff && (
            <p className="text-[0.8125rem] text-muted">
              Staff see who each person is, also those who have not chosen to show a name, and can hide an entry. A hidden entry has no rank, and only staff and
              the person see it.
            </p>
          )}
          {(b.you.machines > 0 || b.entries.some((e) => e.you)) && (
            <Appear key={`${b.you.shown} ${b.you.public} ${b.you.name}`} you={b.you} publicBoard={publicBoard} />
          )}
        </>
      )}
    </Loaded>
  );
}

function Name({ entry: e, you, staff }: { entry: Contributor; you: BoardSelf; staff: boolean }) {
  const shown = e.name ? <span className="wrap-anywhere">{e.name}</span> : <span className="text-muted">A contributor</span>;
  return (
    <span className="inline-flex flex-wrap items-center gap-x-1.5">
      {e.you ? (
        <>
          <strong className="font-semibold">You</strong>
          <span className="text-muted">(shown to others as “{you.shown && you.name ? you.name : 'A contributor'}”)</span>
        </>
      ) : (
        shown
      )}
      {staff && e.person && !e.you && <span className="text-xs text-muted">· {personText(e.person)}</span>}
      {e.hidden && <Badge tone="busy">Hidden by staff</Badge>}
    </span>
  );
}

function HideButton({ entry: e }: { entry: Contributor }) {
  const hide = useChange(() => api.hideOnBoard(e.person?.principal ?? '', !e.hidden));
  const who = e.name || (e.person ? personText(e.person) : 'this person');
  return (
    <>
      <button type="button" className="btn" disabled={hide.isPending} aria-label={`${e.hidden ? 'Show' : 'Hide'} ${who}`} onClick={() => hide.mutate(undefined)}>
        {e.hidden ? 'Show' : 'Hide'}
      </button>
      <ErrorText error={hide.error} />
    </>
  );
}

// Appear is how the person appears to others, and, if there is a public
// leaderboard, to anybody there. Only a shown name may be public.
function Appear({ you, publicBoard }: { you: BoardSelf; publicBoard: boolean }) {
  const [shown, setShown] = useState(you.shown);
  const [name, setName] = useState(you.name);
  const [publicToo, setPublicToo] = useState(you.public);
  const [saved, setSaved] = useState(false);
  const save = useChange((v: { shown: boolean; name: string; publicToo: boolean }) => api.setBoardName(v.shown, v.name, v.publicToo), () => setSaved(true));
  const same = shown === you.shown && name.trim() === you.name && (shown && publicToo) === you.public;
  return (
    <Card title="How you appear">
      <form
        className="space-y-3"
        onSubmit={(e) => {
          e.preventDefault();
          save.mutate({ shown, name: name.trim(), publicToo: shown && publicToo });
        }}
      >
        {you.hidden && <p className="rounded-sm bg-busy-bg p-2 text-sm text-busy">Staff have taken you off the leaderboard. Others do not see you on it.</p>}
        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            className="size-4"
            checked={shown}
            onChange={(e) => {
              setShown(e.target.checked);
              setSaved(false);
            }}
          />
          Show my name on the leaderboard
        </label>
        {publicBoard && (
          <div className="ms-6">
            <label className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                className="size-4"
                checked={shown && publicToo}
                disabled={!shown}
                onChange={(e) => {
                  setPublicToo(e.target.checked);
                  setSaved(false);
                }}
              />
              Also show it on the public leaderboard
            </label>
            <p className="text-xs text-muted">Anybody can read the public leaderboard, without signing in. There, you are otherwise “A contributor”.</p>
          </div>
        )}
        <div className="max-w-sm">
          <label htmlFor="board-name" className="mb-1 block text-sm font-medium">
            Name to show
          </label>
          <input
            id="board-name"
            className="field"
            maxLength={40}
            disabled={!shown}
            required={shown}
            value={name}
            onChange={(e) => {
              setName(e.target.value);
              setSaved(false);
            }}
          />
        </div>
        <p className="text-sm text-muted">Your machines&apos; names are never shown. Others see how many machines you lend and what kind they are.</p>
        <div className="flex flex-wrap items-center gap-3">
          <button type="submit" className="btn btn-primary" disabled={save.isPending || same}>
            Save
          </button>
          {saved && same && (
            <p role="status" className="text-sm text-muted">
              Saved.
            </p>
          )}
        </div>
        <ErrorText error={save.error} />
      </form>
    </Card>
  );
}

function Groups({ unit, period, by, staff, choices }: { unit: BoardUnit; period: BoardPeriod; by: BoardBy; staff: boolean; choices: React.ReactNode }) {
  const view = useView();
  const board = useQuery({ queryKey: ['board', unit, period, by], queryFn: () => api.board(unit, period, by), refetchInterval: 60_000 });
  const teams = unit === 'teams';
  const name: Column<BoardEntry> = {
    key: 'title',
    head: teams ? 'Team' : 'Institution',
    sort: (e) => e.title,
    cell: (e) => (
      <span className="inline-flex flex-wrap items-center gap-x-1.5">
        <Link href={`/${unit}/${e.id}`} prefetch={false} className="link font-semibold wrap-anywhere">
          {e.title}
        </Link>
        {e.mine && <span className="text-muted">{teams ? '(your team)' : '(your institution)'}</span>}
        {!e.visible && <Badge tone="busy">Not yet visible</Badge>}
      </span>
    ),
  };
  const columns: Column<BoardEntry>[] = teams
    ? [
        rank(),
        name,
        {
          key: 'institution',
          head: 'Institution',
          sort: (e) => e.institution?.title,
          cell: (e) =>
            e.institution ? (
              <Link href={`/institutions/${e.institution.id}`} prefetch={false} className="link wrap-anywhere">
                {e.institution.title}
              </Link>
            ) : (
              <span className="text-muted">—</span>
            ),
        },
        ...figures<BoardEntry>(),
      ]
    : [rank(), name, { key: 'teams', head: 'Teams', kind: 'number', figures: true, down: true, sort: (e) => e.teams ?? 0, cell: (e) => e.teams ?? 0 }, ...figures<BoardEntry>()];
  return (
    <Loaded query={board}>
      {(b) => (
        <>
          <DataTable
            label={teams ? 'Teams leaderboard' : 'Institutions leaderboard'}
            noun="board"
            small={0}
            wide
            rows={b.entries}
            rowKey={(e) => e.id}
            rowClass={(e) => (e.mine ? 'bg-busy-bg' : '')}
            view={view}
            extra={choices}
            columns={columns}
            filters={teams ? [{ key: 'institution', head: 'Institution', values: (e) => e.institution?.title ?? 'None' }, machineFilter<BoardEntry>()] : []}
            words={(e) => [e.title, e.institution?.title ?? '']}
            placeholder={teams ? 'Team or institution' : 'Institution'}
            sort="rank"
            empty={teams ? 'No team is visible yet.' : 'There are no institutions yet.'}
          />
          <HowTo>
            the rank follows “Rank by” and “Period”; sorting by another column changes the order, not the rank. Each machine counts toward one team, chosen by its
            owner, and a team toward one institution. Hours stay with the team a machine counted toward at the time.
          </HowTo>
          {staff && teams && <p className="text-[0.8125rem] text-muted">Staff also see teams that are not yet visible; they are not ranked.</p>}
        </>
      )}
    </Loaded>
  );
}

const byUnit: Record<BoardBy, string> = { gpu: 'GPU-hours', cpu: 'CPU core-hours' };

// seriesOf names the parts of the leaderboard's chart.
export function seriesOf(chart: BoardChart): Series[] {
  let named = 0;
  return chart.series.map((s, i) => {
    const key = `${s.kind} ${i}`;
    if (s.kind === 'team') return { key, name: s.title ?? 'A team', tone: named++, total: s.total, values: s.values };
    return { key, name: s.kind === 'other' ? 'Other teams' : 'No team', tone: s.kind, total: s.total, values: s.values };
  });
}

// BoardHours charts what machines gave in each hour of the last 7 days, by
// team, in what the leaderboard ranks by: that of the public leaderboard for
// anybody.
export function BoardHours({ by, anybody = false }: { by: BoardBy; anybody?: boolean }) {
  const chart = useQuery({
    queryKey: [anybody ? 'public-board' : 'board', 'hours', by],
    queryFn: () => (anybody ? api.publicBoardHours(by) : api.boardHours(by)),
    refetchInterval: 60_000,
  });
  const [hidden, setHidden] = useState<string[]>([]);
  const unit = byUnit[by];
  return (
    <section aria-label="By team, hour by hour" className="rounded-lg border border-line bg-card p-4 sm:p-5">
      <div className="mb-2 flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-lg font-semibold text-strong">{unit} by team, hour by hour</h2>
        <p className="text-sm text-muted">Last 7 days</p>
      </div>
      <Loaded query={chart}>
        {(c) => {
          const series = seriesOf(c);
          if (series.length === 0 || c.hours.length === 0) return <p className="text-sm">No machine has run jobs in the last 7 days.</p>;
          return (
            <div className="space-y-2">
              <SeriesBars label={`${unit} that jobs used in each hour of the last 7 days, by team`} starts={c.hours} series={series} hidden={hidden} unit={unit} />
              <SeriesToggles label="Teams: choose which to show" series={series} hidden={hidden} unit={unit} onChange={setHidden} />
              <HowTo>
                each bar is one hour, oldest on the left. Its height is the {unit} that jobs used in that hour; its colours are the teams the machines counted
                toward. The 5 teams that gave the most in these 7 days have their own colour. Point at a bar, or move to the chart with Tab and along it with the
                arrow keys, for that hour. Choose a team in the legend to show or hide it.
              </HowTo>
            </div>
          );
        }}
      </Loaded>
    </section>
  );
}

// rankText is where the person is among those ranked, for My machines.
export function rankText(entries: Contributor[], by: BoardBy): string {
  const mine = entries.find((e) => e.you);
  const ranked = entries.filter((e) => e.rank !== null).length;
  if (!mine?.rank) return 'Leaderboard';
  return `You are ${nth(mine.rank)} of ${ranked} by ${by === 'gpu' ? 'GPU-hours' : 'CPU core-hours'}, 7 day`;
}

export function Pick<T extends string>({ id, label, value, options, onChange }: { id: string; label: string; value: T; options: [T, string][]; onChange: (v: T) => void }) {
  return (
    <div className="min-w-0 grow basis-32 sm:max-w-48">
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
