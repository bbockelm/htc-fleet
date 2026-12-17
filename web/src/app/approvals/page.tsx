'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { DataTable } from '@/components/DataTable';
import { MachineFactsList } from '@/components/MachineFactsList';
import { PersonName, personKey, personNames, personWords } from '@/components/Person';
import { Ago, Card, ErrorText, Loaded, Page } from '@/components/ui';
import { api, type Approval } from '@/lib/api';
import { useChange } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';

const columns: Column<Approval>[] = [
  {
    key: 'name',
    head: 'Machine',
    sort: (a) => a.label,
    cell: (a) => (
      <>
        <p className="text-base font-semibold text-strong wrap-anywhere md:text-sm">{a.label}</p>
        {a.machine.hostname !== a.label && <p className="break-all text-muted">{a.machine.hostname}</p>}
        <p className="font-mono text-xs break-all text-muted" title="Key thumbprint">
          {a.thumbprint}
        </p>
        <details className="mt-1">
          <summary className="min-h-8 cursor-pointer text-muted">What the machine says about itself</summary>
          <MachineFactsList machine={a.machine} />
        </details>
      </>
    ),
  },
  {
    key: 'owner',
    head: 'Added by',
    sort: (a) => `${a.owner}\n${a.principal}`,
    cell: (a) => <PersonName person={a.owner_person} fallback={a.owner} />,
  },
  { key: 'address', head: 'Address', sort: (a) => a.source_ip, cell: (a) => a.source_ip },
  {
    key: 'first',
    head: 'Key first asked',
    kind: 'time',
    sort: (a) => a.first_seen,
    cell: (a) => <Ago at={a.first_seen} />,
  },
  { key: 'added', head: 'Added', kind: 'time', down: true, sort: (a) => a.created_at, cell: (a) => <Ago at={a.created_at} /> },
  { key: 'decide', head: 'Decision', cell: (a) => <Decide approval={a} /> },
];

const filters: Filter<Approval>[] = [
  // Its choices are named by the list.
  { key: 'owner', head: 'Added by', values: (a) => personKey(a.owner_person, a.principal) },
  { key: 'arch', head: 'Processor', values: (a) => a.machine.arch },
];

export default function Approvals() {
  const waiting = useQuery({ queryKey: ['approvals'], queryFn: api.approvals, refetchInterval: 10_000 });
  const view = useView();
  return (
    <Page title="Approvals">
      <p>
        These machines were added by people who are in no group that may add machines. Machines whose keys you know from elsewhere can join by
        themselves from a{' '}
        <Link href="/lists" prefetch={false} className="link">
          machine list
        </Link>
        .
      </p>
      <Loaded query={waiting}>
        {(list) =>
          list.length > 0 ? (
            <DataTable
              label="Machines that wait"
              noun="approvals"
              rows={list}
              rowKey={(a) => a.id}
              view={view}
              columns={columns}
              filters={filters.map((f) => (f.key === 'owner' ? { ...f, name: personNames(list, (a) => [a.owner_person, a.principal]) } : f))}
              words={(a) => [a.id, a.thumbprint, a.label, a.owner, ...personWords(a.owner_person), a.source_ip, a.machine.hostname, a.machine.product, a.machine.os]}
              placeholder="Name, person or address"
              sort="added"
            />
          ) : (
            <Card>No machine is waiting.</Card>
          )
        }
      </Loaded>
    </Page>
  );
}

function Decide({ approval: a }: { approval: Approval }) {
  const decide = useChange((approve: boolean) => api.decideApproval(a.id, approve));
  return (
    <>
      <div className="flex flex-wrap gap-2">
        <button type="button" className="btn btn-primary" aria-label={`Approve ${a.label}`} disabled={decide.isPending} onClick={() => decide.mutate(true)}>
          Approve
        </button>
        <button type="button" className="btn" aria-label={`Turn down ${a.label}`} disabled={decide.isPending} onClick={() => decide.mutate(false)}>
          Turn down
        </button>
      </div>
      <ErrorText error={decide.error} />
    </>
  );
}
