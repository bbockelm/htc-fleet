'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { DataTable } from '@/components/DataTable';
import { ListedMachine, Said } from '@/components/ListedMachine';
import { Ago, Badge, Card, Facts, Loaded, Page } from '@/components/ui';
import { api, type ApprovedList, type ListEntry, type State } from '@/lib/api';
import { count, dateTime } from '@/lib/format';
import { useChange, useNow } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useResolvedParams } from '@/lib/useResolvedParams';
import { useView } from '@/lib/useView';

const states: Record<ListEntry['state'], { text: string; tone: State['tone'] }> = {
  used: { text: 'Joined', tone: 'good' },
  waiting: { text: 'Not yet', tone: 'busy' },
  expired: { text: 'Expired', tone: 'idle' },
  withdrawn: { text: 'Withdrawn', tone: 'idle' },
};

const columns: Column<ListEntry>[] = [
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
    head: 'What it said',
    sort: (k) => k.contact?.machine.hostname,
    cell: (k) => (k.contact ? <Said contact={k.contact} /> : <span className="text-muted">It has not asked to join.</span>),
  },
  { key: 'first', head: 'First asked', kind: 'time', sort: (k) => k.contact?.first_seen, cell: (k) => (k.contact ? <Ago at={k.contact.first_seen} /> : 'not yet') },
  { key: 'last', head: 'Last asked', kind: 'time', down: true, sort: (k) => k.contact?.last_seen, cell: (k) => (k.contact ? <Ago at={k.contact.last_seen} /> : 'not yet') },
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
                  ['Keys from', l.source],
                  ['Profile', l.profile],
                  ['Approved by', `${l.by}, ${dateTime(l.created_at)}`],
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
              columns={columns}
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
            {count(l.unused, 'machine')} that {l.unused === 1 ? 'has' : 'have'} not joined will wait for a person instead. Machines that joined stay.
          </p>
        </ConfirmDialog>
      )}
    </>
  );
}
