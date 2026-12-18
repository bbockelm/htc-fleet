'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { DataTable } from '@/components/DataTable';
import { ListedMachine, Said } from '@/components/ListedMachine';
import { PersonName } from '@/components/Person';
import { Ago, Badge, Card, Facts, Loaded, Page } from '@/components/ui';
import { api, type ApprovedList, type ListEntry, type State } from '@/lib/api';
import { count, dateTime } from '@/lib/format';
import { useChange, useNow } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useResolvedParams } from '@/lib/useResolvedParams';
import { useView } from '@/lib/useView';

const states: Record<ListEntry['state'], { text: string; tone: State['tone'] }> = {
  used: { text: 'Joined', tone: 'good' },
  waiting: { text: 'Not joined yet', tone: 'busy' },
  refused: { text: 'Turned down', tone: 'bad' },
  expired: { text: 'Expired', tone: 'idle' },
  withdrawn: { text: 'Withdrawn', tone: 'idle' },
  moved: { text: 'Moved to a newer list', tone: 'idle' },
};

const columns = (list: string): Column<ListEntry>[] => [
  { key: 'machine', head: 'On the list', sort: (k) => k.label || k.hostname || k.thumbprint, cell: (k) => <ListedMachine entry={k} /> },
  {
    key: 'state',
    head: 'State',
    sort: (k) => Object.keys(states).indexOf(k.state),
    cell: (k) => (
      <>
        <Badge tone={states[k.state].tone}>{states[k.state].text}</Badge>
        {k.machine_id && (
          <p className="mt-1">
            as{' '}
            <Link href={`/machines/${k.machine_id}`} prefetch={false} className="link">
              {k.machine_label || k.machine_id}
            </Link>
            , <Ago at={k.used_at} />
          </p>
        )}
        {k.state === 'refused' && <p className="mt-1">Turned down after the list was approved. The list no longer admits it.</p>}
        {k.moved_to && (
          <p className="mt-1">
            <Link href={`/lists/${k.moved_to}`} prefetch={false} className="link">
              See the newer list
            </Link>
          </p>
        )}
        {k.withdrawn_at && (
          <p className="mt-1 text-muted">
            <Ago at={k.withdrawn_at} />
          </p>
        )}
        {k.disagrees.length > 0 && (
          <ul className="mt-1 list-disc space-y-1 pl-5 text-sm">
            {k.disagrees.map((d) => (
              <li key={d}>{d}</li>
            ))}
          </ul>
        )}
      </>
    ),
  },
  {
    key: 'says',
    head: 'Reported details',
    sort: (k) => k.contact?.machine.hostname,
    cell: (k) => (k.contact ? <Said contact={k.contact} /> : <span className="text-muted">It has not asked to join.</span>),
  },
  { key: 'first', head: 'First request', kind: 'time', sort: (k) => k.contact?.first_seen, cell: (k) => (k.contact ? <Ago at={k.contact.first_seen} /> : 'not yet') },
  { key: 'last', head: 'Last request', kind: 'time', down: true, sort: (k) => k.contact?.last_seen, cell: (k) => (k.contact ? <Ago at={k.contact.last_seen} /> : 'not yet') },
  { key: 'take', head: 'Action', cell: (k) => (k.state === 'waiting' || k.state === 'refused' ? <TakeOff list={list} entry={k} /> : null) },
];

const filters: Filter<ListEntry>[] = [
  { key: 'state', head: 'State', values: (k) => k.state, name: (s) => states[s as ListEntry['state']]?.text ?? s },
  { key: 'asked', head: 'Asked to join', values: (k) => (k.contact ? 'Yes' : 'No') },
  { key: 'differs', head: 'Differs from the list', values: (k) => (k.disagrees.length > 0 ? 'Yes' : 'No') },
];

export function ListPage() {
  const { id } = useResolvedParams<{ id: string }>('/lists/[id]');
  const list = useQuery({ queryKey: ['list', id], queryFn: () => api.list(id), enabled: id !== '' && id !== '_', refetchInterval: 10_000 });
  const view = useView();
  const now = useNow();
  return (
    <Page title={list.data?.list.group ?? 'Machine list'}>
      <Loaded query={list}>
        {({ list: l, keys }) => (
          <>
            <Card>
              <Facts
                rows={[
                  ['Source', l.source],
                  ['Profile', l.profile],
                  [
                    'Approved by',
                    <span key="by">
                      <PersonName person={l.by_person} fallback={l.by} />
                      <span className="block">{dateTime(l.created_at)}</span>
                    </span>,
                  ],
                  [Date.parse(l.expires) <= now ? 'Ended' : 'Ends', dateTime(l.expires)],
                  ['Machines', `${l.used} joined, ${l.unused} not yet, ${l.expired} expired, ${l.withdrawn} withdrawn`],
                ]}
              />
              {l.unused > 0 && <Withdraw list={l} />}
            </Card>
            <DataTable
              label="Machines on the list"
              noun="keys"
              rows={keys}
              rowKey={(k) => k.thumbprint}
              view={view}
              columns={columns(l.id)}
              filters={filters}
              words={(k) => [k.thumbprint, k.serial ?? '', k.hostname ?? '', k.label ?? '', k.machine_label ?? '', k.contact?.machine.hostname ?? '']}
              placeholder="Thumbprint, serial number or name"
              sort="state"
            />
          </>
        )}
      </Loaded>
    </Page>
  );
}

function TakeOff({ list, entry: k }: { list: string; entry: ListEntry }) {
  const [asking, setAsking] = useState(false);
  const name = k.label || k.hostname || k.thumbprint;
  const take = useChange(() => api.withdrawKey(list, k.thumbprint), () => setAsking(false));
  return (
    <>
      <button type="button" className="btn" onClick={() => setAsking(true)}>
        Take off<span className="sr-only"> {name}</span>
      </button>
      {asking && (
        <ConfirmDialog
          title={`Take ${name} off the list?`}
          confirmLabel="Take off"
          onConfirm={() => take.mutate(undefined)}
          onClose={() => setAsking(false)}
          pending={take.isPending}
          error={take.error}
        >
          <p>It will need approval when it asks to join.</p>
        </ConfirmDialog>
      )}
    </>
  );
}

function Withdraw({ list: l }: { list: ApprovedList }) {
  const [asking, setAsking] = useState(false);
  const withdraw = useChange(() => api.withdrawList(l.id), () => setAsking(false));
  return (
    <>
      <button type="button" className="btn mt-4" onClick={() => setAsking(true)}>
        Withdraw
      </button>
      {asking && (
        <ConfirmDialog
          title="Withdraw the list?"
          confirmLabel="Withdraw"
          onConfirm={() => withdraw.mutate(undefined)}
          onClose={() => setAsking(false)}
          pending={withdraw.isPending}
          error={withdraw.error}
        >
          <p>
            {count(l.unused, 'machine')} that {l.unused === 1 ? 'has' : 'have'} not joined will need approval. Machines that already joined stay.
          </p>
        </ConfirmDialog>
      )}
    </>
  );
}
