'use client';

import { keepPreviousData, useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { api, auditExport, type AuditEntry, type AuditPage } from '@/lib/api';
import { number, seconds } from '@/lib/format';
import { order, type Column, type View } from '@/lib/table';
import { useView } from '@/lib/useView';
import { Choice, cleared, Found, Nothing, Pager, SortChoice, Table, TextFilter, TimeFilter, Tools } from './DataTable';
import { PersonName } from './Person';
import { Badge, Loaded, Notice, useShown } from './ui';

const filterKeys = ['q', 'source', 'machine', 'actor', 'event', 'from', 'to', 'failed'];

// auditQuery asks the service for what a view shows. events limits what there
// is to choose from.
export function auditQuery(view: View, events: string[] = []): URLSearchParams {
  const q = new URLSearchParams();
  for (const key of filterKeys) {
    const v = view.get(key);
    if (v && key !== 'event') q.set(key, v);
  }
  for (const e of view.get('event') ? [view.get('event')] : events) q.append('event', e);
  const by = order(view, '-at');
  q.set('sort', by.key);
  q.set('order', by.down ? 'desc' : 'asc');
  if (view.get('page')) q.set('page', view.get('page'));
  return q;
}

function useAudit(machine: string | undefined, query: URLSearchParams) {
  const shown = useShown();
  return useQuery({
    queryKey: ['audit', machine ?? '', query.toString()],
    queryFn: () => api.audit(machine, query),
    placeholderData: keepPreviousData,
    enabled: shown,
    refetchInterval: shown ? 15_000 : false,
  });
}

// The service sorts, so the columns only say by what it can.
const bySort = () => null;

const when: Column<AuditEntry> = {
  key: 'at',
  head: 'Time',
  kind: 'time',
  down: true,
  sort: bySort,
  cell: (e) => (
    <time dateTime={e.at} className="text-muted md:whitespace-nowrap">
      {seconds(e.at)}
    </time>
  ),
};
const who: Column<AuditEntry> = {
  key: 'actor',
  head: 'Who',
  sort: bySort,
  cell: (e) => (
    <>
      {e.who_person ? <PersonName person={e.who_person} fallback={e.who} /> : <span title={e.principal}>{e.who || 'unknown'}</span>}
      {e.source === 'machine' && (
        <div>
          <Badge tone="idle">From the machine</Badge>
        </div>
      )}
    </>
  ),
};
const where: Column<AuditEntry> = {
  key: 'host',
  head: 'Machine',
  sort: bySort,
  cell: (e) =>
    e.host && (
      <Link href={`/machines/${e.host}`} prefetch={false} className="link">
        {e.label || e.host}
      </Link>
    ),
};
const what: Column<AuditEntry> = { key: 'event', head: 'What', sort: bySort, cell: (e) => <What entry={e} /> };

// AuditLog shows what the service recorded and what machines say about
// themselves: of one machine, or of all.
export function AuditLog({ machine, prefix = '', scroll }: { machine?: string; prefix?: string; scroll?: boolean }) {
  const view = useView(prefix);
  const query = auditQuery(view);
  const log = useAudit(machine, query);
  const columns = [when, who, ...(machine ? [] : [where]), what];
  const set = (key: string) => (value: string) => view.set({ [key]: value });
  const field = (key: string) => ({ id: `audit-${key}`, value: view.get(key), onChange: set(key) });
  const active = filterKeys.filter((k) => view.get(k) !== '');
  return (
    <div className="space-y-3">
      <Tools label="Filter: audit log">
        <TextFilter {...field('q')} label="Find" placeholder="Any words" wide />
        {!machine && <TextFilter {...field('machine')} label="Machine" placeholder="Name or identifier" />}
        <TextFilter {...field('actor')} label="Who" placeholder="Part of the name" />
        <Choice {...field('source')} label="Source">
          <option value="service">This service</option>
          <option value="machine">{machine ? 'The machine' : 'Machines'}</option>
        </Choice>
        <Choice {...field('event')} label="Event">
          <Events page={log.data} chosen={view.get('event')} />
        </Choice>
        <Choice {...field('failed')} label="Result">
          <option value="1">Refused, failed or incomplete</option>
        </Choice>
        <TimeFilter {...field('from')} label="From" />
        <TimeFilter {...field('to')} label="Until" />
        <SortChoice id="audit-sort" columns={columns} view={view} fallback="-at" />
      </Tools>
      <Loaded query={log}>
        {(p) => (
          <>
            {!!p.behind && (
              <Notice tone="bad" title={`${number(p.behind)} entries are not in the journal file yet.`}>
                <p className="break-words">{p.problem}. They are still shown here.</p>
              </Notice>
            )}
            <div className="flex flex-wrap items-center justify-between gap-3">
              <Found shown={p.total} all={p.all} most={p.most} onClear={active.length > 0 ? () => view.set(cleared(active)) : undefined} />
              {p.total > 0 && (
                <a className="btn" href={auditExport(machine, query)} download>
                  Download as JSON lines
                </a>
              )}
            </div>
            {p.entries.length === 0 ? (
              <Nothing filtered={active.length > 0} />
            ) : (
              <Table label="Audit log" columns={columns} rows={p.entries} rowKey={(e) => e.id} view={view} fallback="-at" scroll={scroll} />
            )}
            <Pager page={p.page} pages={Math.ceil(p.total / p.size)} onPage={(n) => view.set({ page: String(n) })} />
          </>
        )}
      </Loaded>
    </div>
  );
}

function Events({ page, chosen }: { page?: AuditPage; chosen: string }) {
  const known = page && (page.events.some((e) => e.name === chosen) || page.machine_events.includes(chosen));
  return (
    <>
      {chosen && !known && <option value={chosen}>{chosen}</option>}
      <optgroup label="This service">
        {page?.events.map((e) => (
          <option key={e.name} value={e.name}>
            {e.name.replace(/^fleet\./, '')}
          </option>
        ))}
      </optgroup>
      {!!page?.machine_events.length && (
        <optgroup label="From machines">
          {page.machine_events.map((e) => (
            <option key={e} value={e}>
              {e}
            </option>
          ))}
        </optgroup>
      )}
    </>
  );
}

function What({ entry: e }: { entry: AuditEntry }) {
  const facts: [string, React.ReactNode][] = [
    ['Event', e.event],
    ['Result', e.outcome],
    ['About', e.target],
    ['Identity', e.principal],
    ['Address', e.address],
    ['Record', e.seq && `${number(e.seq)} of trail ${e.stream}`],
    ['Received', e.received && seconds(e.received)],
    ['Machine time', e.claimed && seconds(e.claimed)],
  ];
  const more = e.record || (e.fields && Object.keys(e.fields).length > 0 ? JSON.stringify(e.fields, null, 2) : '');
  const bad = e.problem || (e.outcome && e.outcome !== 'success');
  return (
    <div className="space-y-1">
      <p>
        {e.action || <code className="wrap-anywhere">{e.event}</code>} {bad && !e.problem && <Badge tone="bad">{e.outcome}</Badge>}
      </p>
      {e.target && <p className="wrap-anywhere">{e.target}</p>}
      {e.detail && <p className="wrap-anywhere text-muted">{e.detail}</p>}
      {e.problem && <p className="font-medium text-bad">{e.problem}</p>}
      <details>
        <summary className="inline-block min-h-8 cursor-pointer text-muted">Details</summary>
        <dl className="space-y-1 py-1">
          {facts
            .filter(([, v]) => v)
            .map(([name, value]) => (
              <div key={name} className="flex flex-wrap gap-x-2">
                <dt className="text-muted">{name}</dt>
                <dd className="min-w-0 wrap-anywhere">{value}</dd>
              </div>
            ))}
        </dl>
        {more && <pre className="rounded-sm bg-sunk p-3 font-mono text-xs wrap-anywhere whitespace-pre-wrap">{more}</pre>}
      </details>
    </div>
  );
}

const commitEvents = ['fleet.configuration.accepted', 'fleet.configuration.refused'];
const text = (v: unknown) => (v === undefined || v === null ? '' : String(v));

const commits: Column<AuditEntry>[] = [
  when,
  { key: 'commit', head: 'Commit', cell: (e) => <code>{text(e.fields?.Commit).slice(0, 12)}</code> },
  {
    key: 'event',
    head: 'Result',
    sort: bySort,
    ways: ['used first', 'refused first'],
    cell: (e) => (e.event.endsWith('.accepted') ? <Badge tone="good">Used</Badge> : <Badge tone="bad">Refused</Badge>),
  },
  {
    key: 'effect',
    head: 'Effect',
    cell: (e) =>
      e.fields?.Reason ? (
        <span className="whitespace-pre-wrap">{text(e.fields.Reason)}</span>
      ) : (
        `${text(e.fields?.Changed)} machines changed${e.fields?.Held ? `, ${text(e.fields.Held)} kept the previous configuration` : ''}`
      ),
  },
];

// CommitLog is the history of the configuration.
export function CommitLog({ prefix }: { prefix: string }) {
  const view = useView(prefix);
  const log = useAudit(undefined, auditQuery(view, commitEvents));
  const set = (key: string) => (value: string) => view.set({ [key]: value });
  const field = (key: string) => ({ id: `${prefix}-${key}`, value: view.get(key), onChange: set(key) });
  const active = ['q', 'event', 'from', 'to'].filter((k) => view.get(k) !== '');
  return (
    <div className="space-y-3">
      <Tools label="Filter: commits">
        <TextFilter {...field('q')} label="Find" placeholder="Commit or reason" wide />
        <Choice {...field('event')} label="Result">
          <option value={commitEvents[0]}>Used</option>
          <option value={commitEvents[1]}>Refused</option>
        </Choice>
        <TimeFilter {...field('from')} label="From" />
        <TimeFilter {...field('to')} label="Until" />
        <SortChoice id={`${prefix}-sort`} columns={commits} view={view} fallback="-at" />
      </Tools>
      <Loaded query={log}>
        {(p) => (
          <>
            <Found shown={p.total} most={p.most} onClear={active.length > 0 ? () => view.set(cleared(active)) : undefined} />
            {p.entries.length === 0 ? (
              <Nothing filtered={active.length > 0} />
            ) : (
              <Table label="Commits" columns={commits} rows={p.entries} rowKey={(e) => e.id} view={view} fallback="-at" />
            )}
            <Pager page={p.page} pages={Math.ceil(p.total / p.size)} onPage={(n) => view.set({ page: String(n) })} />
          </>
        )}
      </Loaded>
    </div>
  );
}
