// What machines did, in words and numbers. Every page names and orders the
// states, and their marks, as this does.

import type { ActivityBucket, ActivityMark, ActivityNow, ActivityState, ActivityTotals, MarkKind, State } from './api';
import { count, number } from './format';

// states are in the order in which charts stack them.
export const states: ActivityState[] = ['working', 'ready', 'owner', 'paused', 'updating', 'problem', 'off'];

const names: Record<ActivityState, string> = {
  working: 'Running jobs',
  ready: 'Ready for jobs',
  owner: 'In use by you',
  paused: 'Paused',
  updating: 'Updating',
  problem: 'Not working',
  off: 'Off or out of touch',
};

// stateNames names the states to the machine's owner, or to others.
export const stateNames = (own: boolean): Record<ActivityState, string> => (own ? names : { ...names, owner: 'In use by its owner' });

const tones: Record<ActivityState, State['tone']> = { working: 'good', ready: 'good', owner: 'idle', paused: 'idle', updating: 'busy', problem: 'bad', off: 'bad' };

// nowState is what a machine does now, as the badge of its state. The
// service's own state says it for a machine that sends no activity, and
// comes first where something else is to be said.
export function nowState(now: ActivityNow | undefined, state: State, own: boolean): { key: string; name: string; tone: State['tone'] } | null {
  if (!now || now.state === 'off' || !['running', 'updating', 'paused'].includes(state.key)) return null;
  return { key: now.state, name: stateNames(own)[now.state], tone: tones[now.state] };
}

export const markKinds: MarkKind[] = ['update', 'rollback', 'agent', 'agent_rollback', 'drain', 'pause', 'resume'];

export const markNames: Record<MarkKind, string> = {
  update: 'Software updated',
  rollback: 'Rolled back',
  agent: 'htc-zygote updated',
  agent_rollback: 'htc-zygote rolled back',
  drain: 'Drain started',
  pause: 'Paused',
  resume: 'Resumed',
};

export const markGlyphs: Record<MarkKind, string> = { update: '▲', rollback: '↺', agent: '△', agent_rollback: '↺', drain: '◆', pause: '❚❚', resume: '▶' };

// markColor is the colour of a mark: a state's, or that of quiet text.
export const markColor = (k: MarkKind) => (k === 'rollback' || k === 'agent_rollback' ? 'problem' : k === 'pause' || k === 'resume' ? 'muted' : 'updating');

// sentence begins a text of a machine's with a capital letter.
export const sentence = (t: string | undefined) => (t ? t[0].toUpperCase() + t.slice(1) : '');

// markText says what happened, on one machine or several.
export function markText(m: ActivityMark): string {
  const on = m.hosts ? ` on ${count(m.hosts, 'machine')}` : '';
  const why = m.reason ? `: ${m.reason}` : '';
  switch (m.kind) {
    case 'update':
      return `${m.name || 'A release'} works${on}`;
    case 'rollback':
      return `${m.name || 'A release'} did not work${on}${why}`;
    case 'agent':
      return `htc-zygote ${m.name ?? ''}`.trim() + ' works';
    case 'agent_rollback':
      return sentence(m.reason) || 'An update did not work';
    case 'drain':
      if (m.hosts) return `${count(m.hosts, 'machine')} stopped taking jobs; running ones may finish`;
      return `No new jobs; running ones may finish${why}`;
    case 'pause':
      return 'Paused by the owner';
    case 'resume':
      return 'Resumed by the owner';
  }
}

export const none: ActivityTotals = { states: {}, cpu_core_s: 0, gpu_s: 0, jobs_done: 0, jobs_cut: 0 };

export function sum(list: ActivityTotals[]): ActivityTotals {
  const out: ActivityTotals = { ...none, states: {} };
  for (const t of list) {
    for (const s of states) if (t.states[s]) out.states[s] = (out.states[s] ?? 0) + t.states[s];
    for (const k of ['cpu_core_s', 'gpu_s', 'jobs_done', 'jobs_cut'] as const) out[k] += t[k];
    for (const k of ['bytes_in', 'bytes_out'] as const) if (t[k] !== undefined) out[k] = (out[k] ?? 0) + t[k];
  }
  return out;
}

// offered is the time in which a machine was ready for jobs, with or without
// one running.
export const offered = (t: ActivityTotals) => (t.states.working ?? 0) + (t.states.ready ?? 0);

// known is the time in which the machines sent what they did.
export const known = (t: ActivityTotals) => states.reduce((n, s) => n + (s === 'off' ? 0 : (t.states[s] ?? 0)), 0);
export const whole = (t: ActivityTotals) => known(t) + (t.states.off ?? 0);

export const moved = (t: ActivityTotals) => (t.bytes_in === undefined ? undefined : t.bytes_in + (t.bytes_out ?? 0));

// hours are those of some seconds.
export const hours = (seconds: number | undefined, digits = 0) => ((seconds ?? 0) / 3600).toLocaleString(undefined, { maximumFractionDigits: digits });

export const percent = (part: number, all: number) => `${number(all > 0 ? Math.round((part / all) * 100) : 0)}%`;

// changed compares with the period before.
export const changed = (fraction: number | undefined, before: string) =>
  fraction === undefined ? '' : `${fraction < 0 ? '−' : '+'}${number(Math.round(Math.abs(fraction) * 100))}% on the ${before} before`;

export function bytes(n: number): string {
  for (const [unit, size] of [['TB', 1e12], ['GB', 1e9], ['MB', 1e6]] as const) {
    if (n >= size) return `${(n / size).toLocaleString(undefined, { maximumFractionDigits: n >= 10 * size ? 0 : 1 })} ${unit}`;
  }
  return n > 0 ? `${number(Math.ceil(n / 1000))} kB` : '0';
}

// length is how long a time was, in its two largest units.
export function length(ms: number): string {
  const min = Math.round(ms / 60_000);
  const parts = [[Math.floor(min / 1440), 'd'], [Math.floor((min % 1440) / 60), 'h'], [min % 60, 'min']] as const;
  return (
    parts
      .filter(([n]) => n > 0)
      .slice(0, 2)
      .map(([n, unit]) => `${n} ${unit}`)
      .join(' ') || 'less than a minute'
  );
}

const weekday = (t: Date) => t.toLocaleDateString(undefined, { weekday: 'short', month: 'short', day: 'numeric' });
export const clock = (t: Date) => t.toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' });
export const day = (at: string | Date) => weekday(new Date(at));
export const when = (at: string | Date) => `${day(at)}, ${clock(new Date(at))}`;
export const hourRange = (at: string) => `${when(at)} – ${clock(new Date(Date.parse(at) + 3600e3))}`;

// byDay sums hours by the day of this clock.
export function byDay(list: ActivityBucket[]): ActivityBucket[] {
  const days = new Map<string, ActivityBucket[]>();
  for (const h of list) {
    const t = new Date(h.start);
    const start = new Date(t.getFullYear(), t.getMonth(), t.getDate()).toISOString();
    days.set(start, [...(days.get(start) ?? []), h]);
  }
  return [...days].map(([start, l]) => ({ ...sum(l), start }));
}

// ticks are whole numbers from 0 to n, few enough to read.
export function ticks(n: number): number[] {
  let step = 1;
  for (let i = 0; n / step > 5; i++) step *= [2, 2.5, 2][i % 3];
  const out: number[] = [];
  for (let v = 0; v <= n; v += step) out.push(v);
  return out;
}

// timeTicks are the midnights in a time, or every third hour of a day.
export function timeTicks(from: number, to: number): { at: number; text: string }[] {
  const short = to - from <= 25 * 3600e3;
  const t = new Date(from);
  const out: { at: number; text: string }[] = [];
  for (let d = new Date(t.getFullYear(), t.getMonth(), t.getDate()); d.getTime() < to; d = new Date(d.getFullYear(), d.getMonth(), d.getDate(), d.getHours() + (short ? 3 : 24))) {
    if (d.getTime() >= from) out.push({ at: d.getTime(), text: short && d.getHours() !== 0 ? clock(d) : weekday(d) });
  }
  return out;
}

// nth is a place in a ranking.
export function nth(n: number): string {
  const end = n % 100 > 10 && n % 100 < 14 ? 'th' : (['th', 'st', 'nd', 'rd'][n % 10] ?? 'th');
  return number(n) + end;
}
