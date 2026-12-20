'use client';

import { keepPreviousData, useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { HourBars, HowTo, LegendToggles, Segmented, Tile, Tiles } from '@/components/charts';
import { anySent, ContributionTable, joined, shows, useShow, type Row } from '@/components/Contribution';
import { MachineList } from '@/components/MachineList';
import { Loaded, Notice, Page } from '@/components/ui';
import { bytes, day, hours, moved, offered, percent, stateNames, sum } from '@/lib/activity';
import { api, type ActivityState, type FleetActivity, type MachineSummary } from '@/lib/api';
import { count, number } from '@/lib/format';

const names = stateNames(false);

export default function Fleet() {
  const machines = useQuery({ queryKey: ['fleet'], queryFn: api.fleet, refetchInterval: (q) => ((q.state.data?.length ?? 0) > 500 ? 30_000 : 10_000) });
  const activity = useQuery({ queryKey: ['fleet', 'activity'], queryFn: api.fleetActivity, refetchInterval: 60_000 });
  const updates = useQuery({ queryKey: ['updates'], queryFn: api.updates, refetchInterval: 30_000 }).data;
  const a = activity.data;
  return (
    <Page title="Fleet" actions={a && <span className="text-sm text-muted">{`7 day, ${day(a.from)} – ${day(a.to)}`}</span>}>
      {updates?.stopped_at ? (
        <Notice tone="bad" title={`The htc-zygote update to ${updates.version} is stopped.`}>
          <Link href="/configuration#updates" prefetch={false} className="underline">
            See why
          </Link>
        </Notice>
      ) : (
        !!updates?.behind && (
          <Notice tone="busy">
            {count(updates.behind, 'machine')} {updates.behind === 1 ? 'runs' : 'run'} an htc-zygote older than {updates.version}.{' '}
            <Link href="/configuration#updates" prefetch={false} className="underline">
              Update status
            </Link>
          </Notice>
        )
      )}
      <Loaded query={activity}>{(all) => <Selected all={all} summaries={machines.data} />}</Loaded>
      <p className="text-[0.8125rem] text-muted">Each machine&apos;s page has its status timeline. The jobs that ran on a machine are in the access points&apos; history, not here.</p>
    </Page>
  );
}

function Selected({ all, summaries }: { all: FleetActivity; summaries?: MachineSummary[] }) {
  const [view, show, setShow] = useShow();
  // null is every machine.
  const [chosen, setChosen] = useState<Set<string> | null>(null);
  const [hidden, setHidden] = useState<ActivityState[]>([]);
  const rows = joined(all.machines, summaries);
  const picked = chosen === null ? rows : rows.filter((r) => chosen.has(r.m.id));
  const ids = picked.map((r) => r.m.id).sort();
  const some = useQuery({
    queryKey: ['fleet', 'activity', ids.join(' ')],
    queryFn: ({ signal }) => api.selectedActivity(ids, signal),
    enabled: chosen !== null && ids.length > 0,
    placeholderData: keepPreviousData,
    refetchInterval: 60_000,
  });
  const chart = chosen === null ? all : some.data;
  const choose = (next: Set<string>) => setChosen(next.size === rows.length ? null : next);
  const has = (id: string) => chosen === null || chosen.has(id);
  const actions = (matching: Row[]) => (
    <div role="group" aria-label="Which machines the chart shows" className="flex flex-wrap gap-2">
      <button type="button" className="btn" onClick={() => choose(new Set([...picked, ...matching].map((r) => r.m.id)))}>
        Select all shown ({number(matching.length)})
      </button>
      <button type="button" className="btn" onClick={() => choose(new Set(matching.map((r) => r.m.id)))}>
        Select only these ({number(matching.length)})
      </button>
      <button type="button" className="btn" onClick={() => setChosen(new Set())}>
        Select none
      </button>
      <button type="button" className="btn" onClick={() => setChosen(null)}>
        Select all
      </button>
    </div>
  );
  return (
    <>
      <FleetTiles rows={picked} total={rows.length} />
      <section aria-label="Selected machines over time" className="rounded-lg border border-line bg-card p-4 sm:p-5">
        <div className="mb-2 flex flex-wrap items-center justify-between gap-3">
          <h2 className="text-lg font-semibold text-strong">Selected machines, hour by hour</h2>
          <p role="status" className="text-sm text-muted">
            {`${number(picked.length)} of ${number(rows.length)} ${rows.length === 1 ? 'machine' : 'machines'} selected`}
          </p>
        </div>
        {picked.length === 0 ? (
          <p className="rounded-lg border border-dashed border-line p-3 text-sm text-muted">No machines selected. Choose some in the table below.</p>
        ) : !anySent(picked) ? (
          <p className="text-sm">No status yet. Once these machines report what they do, each hour shows how they spent it.</p>
        ) : chart ? (
          <div className="space-y-2">
            <HourBars
              label={`How the ${number(picked.length)} selected ${picked.length === 1 ? 'machine' : 'machines'} spent each hour of the last 7 days`}
              buckets={chart.buckets}
              marks={chart.markers}
              machines={picked.length}
              gpus={picked.some((r) => r.m.gpus)}
              hidden={hidden}
              names={names}
            />
            <LegendToggles names={names} hidden={hidden} onChange={setHidden} />
            <HowTo>
              each bar is one hour, oldest on the left. Its full height is the machines selected below, one hour each; its colours are the hours they spent in each
              state. Point at a bar, or move to the chart with Tab and along it with the arrow keys, for that hour in hours and percent. Choose a state in the legend
              to show or hide it. Marks above are rollouts and drains among the selected machines.
            </HowTo>
          </div>
        ) : (
          <p className="text-muted">Loading…</p>
        )}
      </section>
      <section aria-label="Machines" className="space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h2 className="text-lg font-semibold text-strong">Machines</h2>
          <Segmented label="Show" value={show} options={shows} onChange={setShow} />
        </div>
        {show === 'software' ? (
          summaries ? <MachineList machines={summaries} owners /> : <p className="text-muted">Loading…</p>
        ) : (
          <ContributionTable
            rows={rows}
            view={view}
            owners
            pick={{
              has,
              set: (id, on) => {
                const next = new Set(chosen ?? rows.map((r) => r.m.id));
                if (on) next.add(id);
                else next.delete(id);
                choose(next);
              },
            }}
            actions={actions}
          />
        )}
      </section>
    </>
  );
}

function FleetTiles({ rows, total }: { rows: Row[]; total: number }) {
  const t = sum(rows.map((r) => r.m.totals));
  const gpus = rows.filter((r) => r.m.gpus).length;
  const data = moved(t);
  return (
    <Tiles>
      <Tile name="Machines selected" unit={`of ${number(total)}`} about={`${number(gpus)} with a GPU`}>
        {number(rows.length)}
      </Tile>
      <Tile name="Running jobs" unit="hours" about={offered(t) > 0 ? `${percent(t.states.working ?? 0, offered(t))} of the hours offered` : ''}>
        {hours(t.states.working)}
      </Tile>
      <Tile name="Offered" unit="hours" about="ready for jobs, with or without one running">
        {hours(offered(t))}
      </Tile>
      <Tile name="GPU-hours" about={gpus > 0 ? '' : 'none of these has a GPU'}>
        {gpus > 0 ? hours(t.gpu_s) : <span className="text-muted">no GPU</span>}
      </Tile>
      <Tile name="CPU core-hours">{hours(t.cpu_core_s)}</Tile>
      <Tile name="Jobs finished" about={`${number(t.jobs_cut)} stopped early`}>
        {number(t.jobs_done)}
      </Tile>
      {data !== undefined && <Tile name="Data moved">{bytes(data)}</Tile>}
    </Tiles>
  );
}
