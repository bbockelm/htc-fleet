'use client';

import { useMutation, useQuery } from '@tanstack/react-query';
import { useRouter } from 'next/navigation';
import { useState } from 'react';
import { DataTable } from '@/components/DataTable';
import { ListedMachine, outcomes, Said } from '@/components/ListedMachine';
import { Ago, Badge, Card, ErrorText, Notice, Page } from '@/components/ui';
import { api, ApiError, type ListCheck, type ListInput, type ListRow, type Outcome } from '@/lib/api';
import { count } from '@/lib/format';
import { useChange } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';

const maxFile = 1 << 20;
const maxDays = 90;

// columns are those of a checked list. On a row to look at, a person may
// choose to approve it anyway.
const columns = (chosen: Set<string>, choose: (thumbprint: string, on: boolean) => void): Column<ListRow>[] => [
  { key: 'machine', head: 'Machine', sort: (r) => r.label || r.hostname || r.thumbprint, cell: (r) => <ListedMachine entry={r} /> },
  {
    key: 'says',
    head: 'Reported details',
    sort: (r) => r.contact?.machine.hostname,
    cell: (r) => (r.contact ? <Said contact={r.contact} /> : <span className="text-muted">It has not asked to join.</span>),
  },
  { key: 'first', head: 'First request', kind: 'time', sort: (r) => r.contact?.first_seen, cell: (r) => (r.contact ? <Ago at={r.contact.first_seen} /> : 'not yet') },
  {
    key: 'outcome',
    head: 'Outcome',
    sort: (r) => Object.keys(outcomes).indexOf(r.outcome),
    cell: (r) => (
      <>
        <Badge tone={outcomes[r.outcome].tone}>{outcomes[r.outcome].text}</Badge>
        {r.warnings.length > 0 && (
          <ul className="mt-1 list-disc space-y-1 pl-5 text-sm">
            {r.warnings.map((w, i) => (
              <li key={i}>{w.text}</li>
            ))}
          </ul>
        )}
        {r.outcome === 'look' && (
          <label className="mt-2 flex items-center gap-2 text-sm">
            <input type="checkbox" checked={chosen.has(r.thumbprint)} onChange={(e) => choose(r.thumbprint, e.target.checked)} />
            Approve it anyway
          </label>
        )}
      </>
    ),
  },
];

const filters: Filter<ListRow>[] = [
  { key: 'outcome', head: 'Outcome', values: (r) => r.outcome, name: (o) => outcomes[o as Outcome]?.text ?? o, options: Object.keys(outcomes) },
  { key: 'asked', head: 'Asked to join', values: (r) => (r.contact ? 'Yes' : 'No') },
];

export default function NewList() {
  const router = useRouter();
  const configuration = useQuery({ queryKey: ['configuration'], queryFn: api.configuration }).data;
  const [list, setList] = useState('');
  const [fileError, setFileError] = useState<Error | null>(null);
  const [group, setGroup] = useState('');
  const [source, setSource] = useState('');
  const [profile, setProfile] = useState<string | null>(null);
  const [days, setDays] = useState('14');
  const [changed, setChanged] = useState(false);
  const [picked, setPicked] = useState<Set<string>>(new Set());
  const choose = (thumbprint: string, on: boolean) =>
    setPicked((was) => {
      const next = new Set(was);
      if (on) next.add(thumbprint);
      else next.delete(thumbprint);
      return next;
    });
  const chosen = profile ?? configuration?.default_profile ?? '';
  const view = useView();

  const input = (): ListInput => ({
    group,
    source,
    profile: chosen,
    expires: new Date(Date.now() + Number(days) * 86_400_000).toISOString(),
    csv: list,
  });
  const check = useMutation({ mutationFn: (l: ListInput) => api.checkList(l) });
  const approve = useChange(
    (c: ListCheck) =>
      api.approveList({ group: c.group, source: c.source, profile: c.profile, expires: c.expires, csv: list, token: c.token, accept: [...picked] }),
    (r) => router.push(`/lists/${r.id}`),
  );
  const edited = () => {
    check.reset();
    approve.reset();
    setChanged(false);
    setPicked(new Set());
  };
  const result = check.data;
  const approves = result ? (result.counts.ready ?? 0) + (result.counts.asked ?? 0) + (result.counts.expected ?? 0) + picked.size : 0;

  return (
    <Page title="Add a list">
      <p>
        Paste or upload the keys of machines you already know, for example from a device management service. Each key lets one machine join once without
        approval. A machine whose serial number or host name does not match the list needs approval.
      </p>
      <Card title="The list">
        <form
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault();
            approve.reset();
            setChanged(false);
            setPicked(new Set());
            check.mutate(input());
          }}
        >
          <div>
            <label htmlFor="list" className="mb-1 block font-medium text-strong">
              Machines
            </label>
            <p id="list-help" className="mb-2 text-sm text-muted">
              Paste the list, or choose a CSV file. The first line names the columns: <code>thumbprint</code>, and optionally <code>serial</code>,{' '}
              <code>hostname</code> and <code>label</code>. Run <code>htc-zygote key</code> on a machine to see its thumbprint.
            </p>
            <textarea
              id="list"
              aria-describedby="list-help"
              value={list}
              onChange={(e) => {
                edited();
                setFileError(null);
                setList(e.target.value);
              }}
              required
              rows={6}
              autoComplete="off"
              autoCapitalize="off"
              spellCheck={false}
              placeholder={'thumbprint,label\n…'}
              className="field font-mono text-xs"
            />
            <input
              type="file"
              aria-label="CSV file"
              accept=".csv,.tsv,.txt,text/csv,text/plain"
              className="mt-2 block w-full text-sm file:mr-3 file:min-h-10 file:rounded-sm file:border file:border-line file:bg-card file:px-3 file:text-text"
              onChange={async (e) => {
                edited();
                const f = e.target.files?.[0];
                setFileError(null);
                if (!f) return;
                if (f.size > maxFile) {
                  setFileError(new Error('The file is larger than 1 MB.'));
                  return;
                }
                setList(await f.text());
              }}
            />
          </div>
          <div className="grid gap-4 sm:grid-cols-2">
            <div>
              <label htmlFor="group" className="mb-1 block font-medium text-strong">
                Name
              </label>
              <input
                id="group"
                value={group}
                onChange={(e) => {
                  setGroup(e.target.value);
                  edited();
                }}
                required
                maxLength={200}
                placeholder="Lab 120"
                className="field"
              />
            </div>
            <div>
              <label htmlFor="source" className="mb-1 block font-medium text-strong">
                Source
              </label>
              <input
                id="source"
                value={source}
                onChange={(e) => {
                  setSource(e.target.value);
                  edited();
                }}
                required
                maxLength={200}
                placeholder="Jamf inventory"
                className="field"
              />
            </div>
            <div>
              <label htmlFor="profile" className="mb-1 block font-medium text-strong">
                Profile
              </label>
              <select
                id="profile"
                value={chosen}
                onChange={(e) => {
                  setProfile(e.target.value);
                  edited();
                }}
                required
                className="field"
              >
                <option value="" disabled>
                  Choose one
                </option>
                {configuration?.profiles?.map((p) => (
                  <option key={p.name}>{p.name}</option>
                ))}
              </select>
            </div>
            <div>
              <label htmlFor="days" className="mb-1 block font-medium text-strong">
                Valid for (days)
              </label>
              <input
                id="days"
                type="number"
                min={1}
                max={maxDays}
                value={days}
                onChange={(e) => {
                  setDays(e.target.value);
                  edited();
                }}
                required
                className="field sm:max-w-32"
              />
            </div>
          </div>
          <ErrorText error={fileError ?? check.error} />
          <button type="submit" className="btn" disabled={check.isPending || list.trim() === ''}>
            Check the list
          </button>
        </form>
      </Card>

      {result && (
        <Card title="Preview">
          <div className="space-y-4">
            {changed && <Notice tone="busy">Machines changed since you checked. The preview is updated.</Notice>}
            <ul className="list-disc space-y-1 pl-5 text-sm">
              <li>{count(result.rows.length, 'machine')} on the list.</li>
              {!!result.counts.ready && <li>{count(result.counts.ready, 'machine')} waiting for an answer would join now.</li>}
              {!!result.counts.asked && <li>{count(result.counts.asked, 'machine')} that asked before would join at their next request.</li>}
              {!!result.counts.expected && <li>{count(result.counts.expected, 'machine')} would join when they ask.</li>}
              {!!result.counts.look && (
                <li>
                  {count(result.counts.look, 'machine')} need review. Select them one by one to approve them.
                </li>
              )}
              {!!(result.counts.member || result.counts.revoked) && (
                <li>{count((result.counts.member ?? 0) + (result.counts.revoked ?? 0), 'machine')} are already in the fleet or revoked.</li>
              )}
              {result.others > 0 && <li>{count(result.others, 'other machine')} waiting to join are not on the list.</li>}
              {result.unused_columns.length > 0 && <li>Ignored columns: {result.unused_columns.join(', ')}.</li>}
            </ul>
            <DataTable
              label="Machines on the list"
              noun="rows"
              rows={result.rows}
              rowKey={(r) => r.thumbprint}
              view={view}
              columns={columns(picked, choose)}
              filters={filters}
              words={(r) => [r.thumbprint, r.serial ?? '', r.hostname ?? '', r.label ?? '', r.contact?.machine.hostname ?? '', r.contact?.machine.serial ?? '']}
              placeholder="Thumbprint, serial number or name"
              sort="outcome"
            />
            <ErrorText error={approve.error} />
            <button
              type="button"
              className="btn btn-primary"
              disabled={approves === 0 || approve.isPending}
              onClick={() =>
                approve.mutate(result, {
                  onError: (err) => {
                    if (err instanceof ApiError && err.code === 'changed') {
                      approve.reset();
                      setChanged(true);
                      setPicked(new Set());
                      check.mutate({ ...input(), expires: result.expires });
                    }
                  },
                })
              }
            >
              {approves === 0 ? 'Nothing to approve' : `Approve ${count(approves, 'machine')}`}
            </button>
          </div>
        </Card>
      )}
    </Page>
  );
}
