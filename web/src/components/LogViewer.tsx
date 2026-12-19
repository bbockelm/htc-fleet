'use client';

import { useCallback, useEffect, useLayoutEffect, useReducer, useRef, useState } from 'react';
import { api, logDownload, type LogLine, type LogPage, type Machine } from '@/lib/api';
import { clock, count, day, number, size } from '@/lib/format';
import { useView } from '@/lib/useView';
import { cleared, TextFilter, TimeFilter, Tools } from './DataTable';
import { Ago, ErrorText, Notice, useShown } from './ui';

// LogViewer shows the logs of the software that a machine runs.
export function LogViewer({ machine: m }: { machine: Machine }) {
  const view = useView('log');
  const [follow, setFollow] = useState(false);
  const shown = useShown();
  const chosen = view.get('source');
  const source = m.logs.find((l) => l.name === chosen)?.name ?? m.logs[0]?.name;
  const off = m.sends_logs === false && (
    <Notice title="The owner turned off log sending.">
      <p>The owner can turn it back on from the machine.{source && ' Earlier logs are still shown.'}</p>
    </Notice>
  );
  if (!source) return off || <p className="text-sm text-muted">No logs received yet.</p>;

  const query = new URLSearchParams({ source });
  for (const k of ['q', 'from', 'to']) if (view.get(k)) query.set(k, view.get(k));
  const active = ['q', 'from', 'to'].filter((k) => view.get(k) !== '');
  const set = (key: string) => (value: string) => view.set({ [key]: value });
  const of = m.logs.find((l) => l.name === source);
  // Nothing new falls before an end.
  const live = follow && !view.get('to');
  return (
    <div className="space-y-3">
      {off}
      <Tools label="Filter: lines of the log">
        <div className="min-w-0 grow basis-40 sm:max-w-60">
          <label htmlFor="log-source" className="mb-1 block text-sm font-medium">
            Log
          </label>
          <select id="log-source" value={source} onChange={(e) => view.set({ source: e.target.value })} className="field">
            {m.logs.map((l) => (
              <option key={l.name} value={l.name}>
                {`${l.name} (${size(l.bytes)})`}
              </option>
            ))}
          </select>
        </div>
        <TextFilter id="log-q" label="Search" placeholder="Words in a line" value={view.get('q')} onChange={set('q')} wide />
        <TimeFilter id="log-from" label="From" value={view.get('from')} onChange={set('from')} />
        <TimeFilter id="log-to" label="Until" value={view.get('to')} onChange={set('to')} />
      </Tools>
      <div className="flex min-h-10 flex-wrap items-center gap-x-4 gap-y-2 text-sm">
        <label className="inline-flex min-h-10 items-center gap-2">
          <input type="checkbox" className="size-4" checked={live} disabled={!!view.get('to')} onChange={(e) => setFollow(e.target.checked)} />
          Follow
        </label>
        <span className="text-muted">
          Last line <Ago at={of?.last} />
        </span>
        <a className="btn" href={logDownload(m.id, query)} download>
          Download
        </a>
        {active.length > 0 && (
          <button type="button" className="btn" onClick={() => view.set(cleared(active))}>
            Clear filters
          </button>
        )}
      </div>
      <Lines key={query.toString()} machine={m.id} query={query.toString()} follow={live && shown} filtered={active.length > 0} />
    </div>
  );
}

// Part is a run of lines, with the position it starts at.
interface Part {
  key: number;
  before: string;
  lines: LogLine[];
}

interface Shown {
  parts: Part[];
  newer: string;
  next: number;
  loaded: boolean;
}

type News = { kind: 'first' | 'older' | 'newer'; page: LogPage; after: string };

// What the browser holds at most.
const most = 5000;
const total = (parts: Part[]) => parts.reduce((n, p) => n + p.lines.length, 0);

export function addLines(s: Shown, { kind, page, after }: News): Shown {
  const part = { key: s.next, before: kind === 'newer' ? after : (page.older ?? ''), lines: page.lines };
  const next = s.next + 1;
  if (kind === 'first') return { parts: [part], newer: page.newer || start, next, loaded: true };
  if (kind === 'older') return { ...s, parts: [part, ...s.parts], next };
  const parts = page.lines.length > 0 ? [...s.parts, part] : [...s.parts];
  while (parts.length > 1 && total(parts) > most) parts.shift();
  return { ...s, parts, newer: page.newer || start, next };
}

const start = '0.0'; // of a log that has no lines yet

function pause(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const t = setTimeout(resolve, ms);
    signal.addEventListener('abort', () => {
      clearTimeout(t);
      resolve();
    });
  });
}

function Lines({ machine, query, follow, filtered }: { machine: string; query: string; follow: boolean; filtered: boolean }) {
  const [shown, add] = useReducer(addLines, { parts: [], newer: '', next: 0, loaded: false });
  const [error, setError] = useState<Error | null>(null);
  const [busy, setBusy] = useState(false);
  const box = useRef<HTMLDivElement>(null);
  const fromEnd = useRef<number | null>(null);
  const newer = useRef('');

  const ask = useCallback(
    (more: Record<string, string>, signal?: AbortSignal) => {
      const q = new URLSearchParams(query);
      for (const [k, v] of Object.entries(more)) q.set(k, v);
      return api.logs(machine, q, signal);
    },
    [machine, query],
  );

  // The first page, and while following, what comes after it.
  useEffect(() => {
    const ended = new AbortController();
    const { signal } = ended;
    const run = async () => {
      while (!signal.aborted) {
        try {
          const after = newer.current;
          if (after === '') {
            const page = await ask({}, signal);
            newer.current = page.newer || start;
            add({ kind: 'first', page, after });
          } else if (!follow) {
            return;
          } else {
            const page = await ask({ after, wait: '1' }, signal);
            newer.current = page.newer || start;
            add({ kind: 'newer', page, after });
          }
          setError(null);
        } catch (err) {
          if (signal.aborted) return;
          setError(err as Error);
          if (!follow) return;
          await pause(5000, signal);
        }
      }
    };
    void run();
    return () => ended.abort();
  }, [ask, follow]);

  // New lines keep the end in view, and older ones what was in view.
  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    if (fromEnd.current !== null) {
      el.scrollTop = el.scrollHeight - fromEnd.current;
      fromEnd.current = null;
    } else {
      el.scrollTop = el.scrollHeight;
    }
  }, [shown]);

  const older = shown.parts[0]?.before ?? '';
  const full = total(shown.parts) >= most;
  const back = async () => {
    setBusy(true);
    try {
      const page = await ask({ before: older });
      const el = box.current;
      fromEnd.current = el ? el.scrollHeight - el.scrollTop : null;
      add({ kind: 'older', page, after: '' });
      setError(null);
    } catch (err) {
      setError(err as Error);
    }
    setBusy(false);
  };
  const lines = shown.parts.flatMap((p) => p.lines.map((l, i) => ({ l, key: `${p.key}.${i}` })));
  return (
    <div className="space-y-2">
      <ErrorText error={error} />
      {older && older !== start && (full && !follow ? (
        <p className="text-sm text-muted">Showing {number(most)} lines. For older lines, set an earlier time or download the log.</p>
      ) : (
        !follow && (
          <button type="button" className="btn" disabled={busy} onClick={back}>
            Show older lines
          </button>
        )
      ))}
      {!shown.loaded && !error && <p className="text-muted">Loading…</p>}
      {shown.loaded && (
        <div ref={box} role="region" aria-label="Lines of the log" tabIndex={0} className="max-h-[28rem] overflow-y-auto rounded-sm bg-sunk p-3 font-mono text-xs">
          {lines.length === 0 && <p>{older ? 'Nothing found yet. Older lines may match.' : filtered ? 'No matching lines.' : 'The log is empty.'}</p>}
          {lines.map(({ l, key }, i) => (
            <Line key={key} line={l} heading={i === 0 || day(lines[i - 1].l.time) !== day(l.time) ? day(l.time) : ''} />
          ))}
        </div>
      )}
    </div>
  );
}

function Line({ line: l, heading }: { line: LogLine; heading: string }) {
  return (
    <>
      {heading && <p className="pt-1 font-semibold">{heading}</p>}
      {l.missing || l.restarted ? (
        <p className="my-1 border-y border-line py-1 text-busy">
          {l.missing ? `${count(l.missing, 'line')} ${l.missing === 1 ? 'is' : 'are'} missing here` : 'The machine restarted here. Some lines may be missing.'}
        </p>
      ) : (
        <p className="flex gap-3">
          <time dateTime={l.time} className="shrink-0 text-muted">
            {clock(l.time)}
          </time>
          <span className="min-w-0 wrap-anywhere whitespace-pre-wrap" dir="ltr">
            {l.text}
          </span>
        </p>
      )}
    </>
  );
}
