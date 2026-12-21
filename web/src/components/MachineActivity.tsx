'use client';

import { keepPreviousData, useQuery } from '@tanstack/react-query';
import { byDay, bytes, changed, day, hours, markGlyphs, markNames, markText, moved, offered, percent, stateNames, states, when, whole } from '@/lib/activity';
import { api, type ActivityBucket, type ActivityJob, type ActivityMark, type ActivityPeriod, type Machine, type MachineActivity as Activity } from '@/lib/api';
import { count, number } from '@/lib/format';
import type { Column } from '@/lib/table';
import { useView } from '@/lib/useView';
import { HowTo, Legend, MarkGlyph, Segmented, Tile, Tiles, Timeline } from './charts';
import { DataTable } from './DataTable';
import { Loaded, Section } from './ui';

const periods: [ActivityPeriod, string][] = [
  ['24h', '24 h'],
  ['7d', '7 day'],
];

const usePeriod = () => {
  const view = useView('status');
  const period: ActivityPeriod = view.get('period') === '24h' ? '24h' : '7d';
  return [period, (p: ActivityPeriod) => view.set({ period: p === '7d' ? '' : p })] as const;
};

// useMachineActivity is a machine's activity in the period that the page's
// address names.
export function useMachineActivity(id: string, enabled = true) {
  const [period] = usePeriod();
  return useQuery({
    queryKey: ['machine', id, 'activity', period],
    queryFn: () => api.machineActivity(id, period),
    refetchInterval: 60_000,
    enabled,
    placeholderData: keepPreviousData,
  });
}

// MachineActivity is what a machine has been doing, what it contributed and
// what happened to it, in the last 24 hours or 7 days.
export function MachineActivity({ machine: m }: { machine: Machine }) {
  const [period, setPeriod] = usePeriod();
  const activity = useMachineActivity(m.id);
  return <Loaded query={activity}>{(a) => <Cards machine={m} a={a} period={period} onPeriod={setPeriod} />}</Loaded>;
}

function Cards({ machine: m, a, period, onPeriod }: { machine: Machine; a: Activity; period: ActivityPeriod; onPeriod: (p: ActivityPeriod) => void }) {
  const names = stateNames(!m.staff);
  // A machine is only off before it first sends what it does.
  const any = a.spans.some((s) => s.state !== 'off');
  const name = m.label || 'this machine';
  const jobs = a.jobs ?? [];
  return (
    <>
      <section aria-label="Status" className="rounded-lg border border-line bg-card p-4 sm:p-5">
        <div className="mb-2 flex flex-wrap items-center justify-between gap-3">
          <h2 className="text-lg font-semibold text-strong">Status</h2>
          <Segmented label="Period" value={period} options={periods} onChange={onPeriod} />
        </div>
        {any ? (
          <div className="space-y-2">
            <Timeline
              label={`Status of ${name}, ${period === '24h' ? 'the last 24 hours' : 'the last 7 days'}`}
              spans={a.spans}
              marks={a.markers}
              from={a.from}
              to={a.to}
              names={names}
            />
            <Legend names={names} marks />
            <HowTo>
              time runs from left to right, up to now. The colour shows what the machine was doing. Point at a stretch, or move to the line with Tab and along it with
              the arrow keys, to see when it began and ended and why. Marks above the line are events.
            </HowTo>
            <p className="text-[0.8125rem] text-muted">
              {m.staff
                ? 'Its owner sees the same timeline and the same jobs.'
                : 'Staff can see this timeline too, including when you were using the machine.'}
            </p>
          </div>
        ) : (
          <p className="text-sm">No status yet. Once this machine reports what it is doing, it is shown here hour by hour: when it ran jobs, was ready for them, or was in use.</p>
        )}
      </section>
      {any && (
        <Section title="What this machine has done" hint={range(a, period)}>
          <Done machine={m} a={a} period={period} />
        </Section>
      )}
      {(a.markers.length > 0 || jobs.length > 0) && (
        <Section title="What happened">
          <div className="space-y-6">
            {a.markers.length > 0 && <Happened marks={a.markers} />}
            {jobs.length > 0 && <Jobs jobs={jobs} />}
          </div>
        </Section>
      )}
    </>
  );
}

const range = (a: Activity, period: ActivityPeriod) => (period === '24h' ? `Last 24 hours, from ${when(a.from)}` : `7 day, ${day(a.from)} – ${day(a.to)}`);

function Done({ machine: m, a, period }: { machine: Machine; a: Activity; period: ActivityPeriod }) {
  const t = a.totals;
  const before = period === '24h' ? 'day' : '7 days';
  const cores = m.machine.cpus > 0 ? count(m.machine.cpus, 'core') : '';
  const data = moved(t);
  // Owners read it for whole days only.
  const past = t.bytes_to !== undefined;
  const none = past && Date.parse(t.bytes_from ?? '') >= Date.parse(t.bytes_to ?? '');
  return (
    <div className="space-y-3">
      <Tiles>
        <Tile name="Running jobs" unit="hours" about={changed(a.change?.working, before)}>
          {hours(t.states.working, 1)}
        </Tile>
        <Tile name="Offered" unit="hours" about={`ready for jobs ${percent(offered(t), whole(t))} of the time`}>
          {hours(offered(t), 1)}
        </Tile>
        {a.gpus && (
          <Tile name="GPU-hours" about={changed(a.change?.gpu, before)}>
            {hours(t.gpu_s, 1)}
          </Tile>
        )}
        <Tile name="CPU core-hours" about={a.gpus ? cores && `${cores} on this machine` : [cores, 'no GPU, so jobs here use processor cores only'].filter(Boolean).join('; ')}>
          {hours(t.cpu_core_s)}
        </Tile>
        <Tile name="Jobs finished" about={`${number(t.jobs_cut)} more had to stop early`}>
          {number(t.jobs_done)}
        </Tile>
        {data !== undefined && !none && (
          <Tile name="Data moved for jobs" about={past ? 'into and out of this machine, up to yesterday' : 'into and out of this machine'}>
            {bytes(data)}
          </Tile>
        )}
      </Tiles>
      <p className="text-[0.8125rem] text-muted">
        Offered: hours the machine was ready for jobs, with or without one running. Jobs that the machine&apos;s owner sends to it count.
      </p>
      <details className="text-sm">
        <summary className="min-h-8 cursor-pointer font-medium">Hours per day, as a table</summary>
        <div className="pt-2">
          <Days hours={a.hours} gpus={a.gpus} own={!m.staff} />
        </div>
      </details>
    </div>
  );
}

function Days({ hours: list, gpus, own }: { hours: ActivityBucket[]; gpus: boolean; own: boolean }) {
  const view = useView('day');
  const names = stateNames(own);
  const figure = (key: string, head: string, seconds: (d: ActivityBucket) => number | undefined, digits = 1): Column<ActivityBucket> => ({
    key,
    head,
    kind: 'number',
    figures: true,
    down: true,
    sort: (d) => seconds(d) ?? 0,
    cell: (d) => hours(seconds(d), digits),
  });
  return (
    <DataTable
      label="Hours per day"
      noun="days"
      small={Infinity}
      wide
      rows={byDay(list)}
      rowKey={(d) => d.start}
      view={view}
      columns={[
        { key: 'day', head: 'Day', kind: 'time', sort: (d) => d.start, cell: (d) => <span className="whitespace-nowrap">{day(d.start)}</span> },
        ...states.map((s) => figure(s, names[s], (d) => d.states[s])),
        ...(gpus ? [figure('gpu', 'GPU-hours', (d) => d.gpu_s)] : []),
        figure('cpu', 'CPU core-hours', (d) => d.cpu_core_s, 0),
      ]}
      sort="day"
    />
  );
}

const events: Column<ActivityMark>[] = [
  { key: 'when', head: 'When', kind: 'time', down: true, sort: (e) => e.at, cell: (e) => <span className="md:whitespace-nowrap">{when(e.at)}</span> },
  {
    key: 'what',
    head: 'What',
    sort: (e) => markNames[e.kind],
    cell: (e) => (
      <span className="md:whitespace-nowrap">
        <MarkGlyph kind={e.kind} />
        {markNames[e.kind]}
      </span>
    ),
  },
  { key: 'details', head: 'Details', sort: (e) => markText(e), cell: (e) => markText(e) },
];

function Happened({ marks }: { marks: ActivityMark[] }) {
  const view = useView('event');
  return (
    <DataTable
      label="What happened"
      noun="events"
      small={3}
      rows={marks}
      rowKey={(e) => `${e.at} ${e.kind} ${e.name}`}
      view={view}
      columns={events}
      filters={[{ key: 'kind', head: 'What', values: (e) => e.kind, name: (k) => markNames[k as ActivityMark['kind']] ?? k }]}
      words={(e) => [markNames[e.kind], markText(e)]}
      placeholder="Event"
      sort="-when"
    />
  );
}

export const jobEnds: Record<ActivityJob['ended'], string> = { done: 'Finished', cut: 'Stopped early' };

const jobColumns: Column<ActivityJob>[] = [
  { key: 'end', head: 'Ended', kind: 'time', down: true, sort: (j) => j.end, cell: (j) => <span className="md:whitespace-nowrap">{when(j.end)}</span> },
  { key: 'start', head: 'Started', kind: 'time', down: true, sort: (j) => j.start, cell: (j) => j.start && <span className="md:whitespace-nowrap">{when(j.start)}</span> },
  { key: 'ap', head: 'Access point', sort: (j) => j.ap, cell: (j) => <span className="break-all">{j.ap}</span> },
  { key: 'id', head: 'Job ID', kind: 'version', sort: (j) => j.id, cell: (j) => j.id },
  { key: 'project', head: 'Project', sort: (j) => j.project, cell: (j) => <span className="break-words">{j.project}</span> },
  { key: 'ended', head: 'How it ended', sort: (j) => jobEnds[j.ended], cell: (j) => jobEnds[j.ended] },
];

function Jobs({ jobs }: { jobs: ActivityJob[] }) {
  const view = useView('job');
  return (
    <div className="space-y-2">
      <h3 className="font-semibold text-strong">Jobs that ran here</h3>
      <DataTable
        label="Jobs that ran here"
        noun="jobs"
        small={3}
        wide
        rows={jobs}
        rowKey={(j) => `${j.ap ?? ''} ${j.id} ${j.end}`}
        view={view}
        columns={jobColumns}
        filters={[
          { key: 'ap', head: 'Access point', values: (j) => j.ap ?? [] },
          { key: 'project', head: 'Project', values: (j) => j.project ?? [] },
          { key: 'ended', head: 'How it ended', values: (j) => j.ended, name: (k) => jobEnds[k as ActivityJob['ended']] ?? k },
        ]}
        words={(j) => [j.ap ?? '', j.id, j.project ?? '']}
        placeholder="Access point, job ID or project"
        sort="-end"
      />
    </div>
  );
}
