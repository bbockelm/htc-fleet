'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { HourBars, HowTo, Legend, LegendToggles, Segmented, Tile, Tiles } from '@/components/charts';
import { anySent, ContributionTable, joined, shows, useShow, type Row } from '@/components/Contribution';
import { rankText } from '@/components/Leaderboard';
import { MachineList } from '@/components/MachineList';
import { Card, Loaded, Page } from '@/components/ui';
import { bytes, hours, moved, offered, stateNames, sum } from '@/lib/activity';
import { api, type ActivityState, type MachineSummary, type MyActivity } from '@/lib/api';
import { count, number } from '@/lib/format';

export default function MyMachines() {
  const machines = useQuery({ queryKey: ['machines'], queryFn: api.myMachines, refetchInterval: 10_000 });
  const add = (
    <Link href="/add" prefetch={false} className="btn btn-primary">
      Add a machine
    </Link>
  );
  return (
    <Page title="My machines" actions={machines.data?.length ? add : undefined}>
      <Loaded query={machines}>
        {(list) =>
          list.length > 0 ? (
            <Mine machines={list} />
          ) : (
            <Card>
              <p className="mb-4">You have no machines yet.</p>
              {add}
            </Card>
          )
        }
      </Loaded>
    </Page>
  );
}

function Mine({ machines }: { machines: MachineSummary[] }) {
  const [view, show, setShow] = useShow();
  const activity = useQuery({ queryKey: ['machines', 'activity'], queryFn: api.myActivity, refetchInterval: 60_000 });
  return (
    <>
      <Loaded query={activity}>
        {(a) => (
          <>
            <Summary rows={joined(a.machines, machines)} />
            <ByHour activity={a} rows={joined(a.machines, machines)} />
          </>
        )}
      </Loaded>
      <section aria-label="Your machines" className="space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h2 className="text-lg font-semibold text-strong">Machines</h2>
          <Segmented label="Show" value={show} options={shows} onChange={setShow} />
        </div>
        {show === 'software' ? (
          <MachineList machines={machines} />
        ) : (
          <Loaded query={activity}>
            {(a) => (
              <>
                <ContributionTable rows={joined(a.machines, machines)} view={view} owners={false} />
                <Legend names={stateNames(true)} />
                <HowTo of="the “7 day” column">each column is one day, oldest on the left. Its colours show how the day was spent, in the order of the legend.</HowTo>
              </>
            )}
          </Loaded>
        )}
      </section>
    </>
  );
}

const names = stateNames(true);

// ByHour charts how the person's machines spent each hour.
function ByHour({ activity: a, rows }: { activity: MyActivity; rows: Row[] }) {
  const [hidden, setHidden] = useState<ActivityState[]>([]);
  if (!a.buckets?.length || !anySent(rows)) return null;
  return (
    <section aria-label="Your machines over time" className="rounded-lg border border-line bg-card p-4 sm:p-5">
      <h2 className="mb-2 text-lg font-semibold text-strong">Your machines, hour by hour</h2>
      <div className="space-y-2">
        <HourBars
          label={`How your ${rows.length === 1 ? 'machine' : `${number(rows.length)} machines`} spent each hour of the last 7 days`}
          buckets={a.buckets}
          marks={a.markers ?? []}
          machines={a.machines.length}
          gpus={a.machines.some((m) => m.gpus)}
          hidden={hidden}
          names={names}
        />
        <LegendToggles names={names} hidden={hidden} onChange={setHidden} />
        <HowTo>
          each bar is one hour, oldest on the left. Its full height is your machines, one hour each; its colours are the hours they spent in each state. Point
          at a bar, or move to the chart with Tab and along it with the arrow keys, for that hour in hours and percent. Choose a state in the legend to show or
          hide it. Marks above are updates, rollbacks and drains of your machines.
        </HowTo>
      </div>
    </section>
  );
}

function Summary({ rows }: { rows: Row[] }) {
  const gpus = rows.filter((r) => r.m.gpus).length;
  const by = gpus > 0 ? 'gpu' : 'cpu';
  const board = useQuery({ queryKey: ['board', 'people', '7d', by], queryFn: () => api.peopleBoard('7d', by), enabled: anySent(rows) });
  const all = sum(rows.map((r) => r.m.totals));
  const data = moved(all);
  return (
    <section aria-label="What your machines did" className="rounded-lg border border-line bg-card p-4 sm:p-5">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-lg font-semibold text-strong">What your machines did, 7 day</h2>
        {board.data && (
          <Link href={by === 'gpu' ? '/leaderboard' : '/leaderboard?by=cpu'} prefetch={false} className="link text-sm">
            {rankText(board.data.entries, by)}
          </Link>
        )}
      </div>
      {anySent(rows) ? (
        <Tiles>
          <Tile name="Running jobs" unit="hours" about={`on ${count(rows.length, 'machine')}`}>
            {hours(all.states.working)}
          </Tile>
          <Tile name="Offered" unit="hours" about="ready for jobs, with or without one running">
            {hours(offered(all))}
          </Tile>
          {gpus > 0 && (
            <Tile name="GPU-hours" about={`from the ${count(gpus, 'machine')} with a GPU`}>
              {hours(all.gpu_s)}
            </Tile>
          )}
          <Tile name="CPU core-hours" about="from all your machines">
            {hours(all.cpu_core_s)}
          </Tile>
          <Tile name="Jobs finished" about={`${number(all.jobs_cut)} more had to stop early`}>
            {number(all.jobs_done)}
          </Tile>
          {data !== undefined && (
            <Tile name="Data moved for jobs" about="up to yesterday">
              {bytes(data)}
            </Tile>
          )}
        </Tiles>
      ) : (
        <p className="text-sm">
          Nothing yet. Once your machines report what they do, this shows the hours they ran jobs and were ready for them, and what the jobs used.
        </p>
      )}
    </section>
  );
}
