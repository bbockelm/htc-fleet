'use client';

import { createContext, useContext, useId, useState } from 'react';
import { useNow } from '@/lib/hooks';
import { ago, dateTime } from '@/lib/format';
import { nowState } from '@/lib/activity';
import type { ActivityNow, Agent, State } from '@/lib/api';

export function Page({ title, children, actions }: { title: string; children: React.ReactNode; actions?: React.ReactNode }) {
  return (
    <div className="mx-auto max-w-6xl space-y-6 p-4 sm:p-8">
      <title>{`${title} - Fleet`}</title>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="min-w-0 text-2xl font-semibold break-words text-strong">{title}</h1>
        {actions}
      </div>
      {children}
    </div>
  );
}

export function Card({ title, children, id }: { title?: string; children: React.ReactNode; id?: string }) {
  return (
    <section id={id} aria-label={title} className="rounded-lg border border-line bg-card p-4 sm:p-5">
      {title && <h2 className="mb-3 text-lg font-semibold text-strong">{title}</h2>}
      {children}
    </section>
  );
}

// Shown says whether what is inside a Section is in view. What polls stops
// while its section is closed.
const Shown = createContext(true);
export const useShown = () => useContext(Shown);

// Section is a card whose heading opens and closes it. What it holds is made
// when it is first opened and hidden while it is closed. hint says, in the
// heading, what is inside.
export function Section({ title, hint, open: initial = true, children }: { title: string; hint?: string; open?: boolean; children: React.ReactNode }) {
  const [open, setOpen] = useState(initial);
  // What is inside is made on the first opening, and kept after: closing a
  // section keeps what was typed in it.
  const [opened, setOpened] = useState(initial);
  const id = useId();
  return (
    <section aria-label={title} className="rounded-lg border border-line bg-card">
      <h2 className="text-lg font-semibold text-strong">
        <button
          type="button"
          aria-expanded={open}
          aria-controls={id}
          onClick={() => {
            setOpen(!open);
            setOpened(true);
          }}
          className="flex min-h-12 w-full flex-wrap items-center gap-x-2 rounded-lg px-4 py-3 text-left sm:px-5"
        >
          <span aria-hidden="true" className={`inline-block w-4 text-center text-base text-muted transition-transform ${open ? 'rotate-90' : ''}`}>
            ▸
          </span>
          <span className="break-words">{title}</span>
          {hint && <span className="ml-auto min-w-0 pl-6 text-sm font-normal break-words text-muted">{hint}</span>}
        </button>
      </h2>
      <div id={id} hidden={!open} className="px-4 pb-4 sm:px-5 sm:pb-5">
        {opened && <Shown.Provider value={open}>{children}</Shown.Provider>}
      </div>
    </section>
  );
}

// StaffOnly marks what only staff see or do.
export function StaffOnly() {
  return <span className="inline-block rounded-full border border-line px-2 py-0.5 text-xs font-medium whitespace-nowrap text-muted">Staff only</span>;
}

const tones = {
  good: 'bg-good-bg text-good',
  busy: 'bg-busy-bg text-busy',
  bad: 'bg-bad-bg text-bad',
  idle: 'bg-sunk text-text',
};

const names: Record<string, string> = {
  revoked: 'Revoked',
  awaiting: 'Awaiting approval',
  unknown: 'Unknown',
  attention: 'Needs attention',
  distress: 'Windows problem',
  'not-in-pool': 'Not in pool',
  new: 'Not connected yet',
  offline: 'Offline',
  refused: 'Refused',
  stopped: 'Stopped',
  'rolled-back': 'Rolled back',
  failed: 'Failing',
  suspended: 'Suspended',
  paused: 'Paused by owner',
  unassigned: 'No profile',
  updating: 'Updating',
  running: 'Running',
};

export const stateName = (key: string) => names[key] ?? key;

export function Badge({ tone, children }: { tone: State['tone']; children: React.ReactNode }) {
  return <span className={`inline-block rounded-full px-2.5 py-0.5 text-xs font-semibold whitespace-nowrap ${tones[tone]}`}>{children}</span>;
}

export function StateBadge({ state }: { state: State }) {
  return <Badge tone={state.tone}>{stateName(state.key)}</Badge>;
}

// NowBadge is what a machine does now, if it says, and otherwise its state.
export function NowBadge({ now, state, own }: { now?: ActivityNow; state: State; own: boolean }) {
  const n = nowState(now, state, own);
  return n ? <Badge tone={n.tone}>{n.name}</Badge> : <StateBadge state={state} />;
}

// AgentVersion is a machine's htc-zygote and whether it is the current one.
export function AgentVersion({ agent }: { agent: Agent }) {
  return (
    <span className="inline-flex flex-wrap items-center gap-2">
      <span className="break-all">{agent.version || 'unknown'}</span>
      {agent.current === false && <Badge tone="busy">Older</Badge>}
      {agent.error && <Badge tone="bad">Update failing</Badge>}
    </span>
  );
}

export function Notice({ tone = 'idle', title, children }: { tone?: State['tone']; title?: string; children?: React.ReactNode }) {
  return (
    <div role={tone === 'bad' ? 'alert' : undefined} className={`rounded-lg p-4 text-sm ${tones[tone]}`}>
      {title && <p className="font-semibold">{title}</p>}
      {children}
    </div>
  );
}

export function ErrorText({ error }: { error: Error | null | undefined }) {
  return error ? (
    <p role="alert" className="rounded-sm bg-bad-bg p-2 text-sm text-bad">
      {error.message}
    </p>
  ) : null;
}

// Loaded shows a query's data once there is some, and otherwise why not.
export function Loaded<T>({ query, children }: { query: { data?: T; error: Error | null }; children: (data: T) => React.ReactNode }) {
  if (query.data !== undefined) return children(query.data);
  return query.error ? <Notice tone="bad">{query.error.message}</Notice> : <p className="text-muted">Loading…</p>;
}

export function Ago({ at }: { at: string | null | undefined }) {
  const now = useNow();
  return at ? (
    <time dateTime={at} title={dateTime(at)}>
      {ago(at, now)}
    </time>
  ) : (
    <>never</>
  );
}

export function Facts({ rows }: { rows: [string, React.ReactNode][] }) {
  return (
    <dl className="grid grid-cols-1 gap-x-6 gap-y-2 text-sm sm:grid-cols-[max-content_1fr]">
      {rows
        .filter(([, value]) => value !== '' && value !== null && value !== undefined)
        .map(([name, value]) => (
          <div key={name} className="contents">
            <dt className="text-muted">{name}</dt>
            <dd className="min-w-0 break-words">{value}</dd>
          </div>
        ))}
    </dl>
  );
}

// SignedElsewhere says what this service can and cannot do to a machine.
export function SignedElsewhere() {
  return (
    <p className="text-sm text-muted">
      This service assigns signed releases and sets the values each release leaves open. It cannot change or sign releases. Machines refuse anything
      not signed by a trusted key.
    </p>
  );
}
