'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { DataTable } from '@/components/DataTable';
import { MachineFactsList } from '@/components/MachineFactsList';
import { PersonName, personKey, personNames, personWords } from '@/components/Person';
import { Ago, Card, ErrorText, Loaded, Page, Section } from '@/components/ui';
import { api, type Approval, type Sponsored } from '@/lib/api';
import { useChange, useSession } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';

const askedOf = (a: Approval) => (a.sponsor ? a.sponsor.title : 'Staff');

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
          <summary className="min-h-8 cursor-pointer text-muted">Reported details</summary>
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
  { key: 'asked', head: 'Asked', sort: askedOf, cell: askedOf },
  { key: 'address', head: 'Address', sort: (a) => a.source_ip, cell: (a) => a.source_ip },
  {
    key: 'first',
    head: 'First seen',
    kind: 'time',
    sort: (a) => a.first_seen,
    cell: (a) => <Ago at={a.first_seen} />,
  },
  { key: 'added', head: 'Waiting since', kind: 'time', down: true, sort: (a) => a.asked_at, cell: (a) => <Ago at={a.asked_at} /> },
  { key: 'decide', head: 'Decision', cell: (a) => <Decide approval={a} /> },
];

const filters: Filter<Approval>[] = [
  // Its choices are named by the list.
  { key: 'owner', head: 'Added by', values: (a) => personKey(a.owner_person, a.principal) },
  { key: 'asked', head: 'Asked', values: askedOf },
  { key: 'arch', head: 'Processor', values: (a) => a.machine.arch },
];

const sponsoredColumns: Column<Sponsored>[] = [
  { key: 'name', head: 'Machine', sort: (m) => m.label, cell: (m) => <span className="font-semibold text-strong wrap-anywhere">{m.label}</span> },
  { key: 'owner', head: 'Owner', sort: (m) => m.owner, cell: (m) => m.owner },
  { key: 'team', head: 'Team', sort: (m) => m.team?.title ?? '', cell: (m) => m.team?.title ?? 'none' },
  { key: 'approved', head: 'Approved for', sort: (m) => m.sponsors.map((s) => s.title).join(', '), cell: (m) => m.sponsors.map((s) => s.title).join(', ') },
  { key: 'unenroll', head: 'Unenroll', cell: (m) => <Unenroll machine={m} /> },
];

const sponsoredFilters: Filter<Sponsored>[] = [
  { key: 'team', head: 'Team', values: (m) => m.team?.title ?? 'none' },
  { key: 'approved', head: 'Approved for', values: (m) => m.sponsors.map((s) => s.title) },
];

export default function Approvals() {
  const page = useQuery({ queryKey: ['approvals'], queryFn: api.approvals, refetchInterval: 10_000 });
  const staff = !!useSession().data?.staff;
  const view = useView();
  const joined = useView('joined');
  return (
    <Page title="Approvals">
      {staff ? (
        <p>
          These machines were added by people who are not in a group that may add machines. To let machines you already know join without approval,
          upload a{' '}
          <Link href="/lists" prefetch={false} className="link">
            machine list
          </Link>
          .
        </p>
      ) : (
        <p>These machines were added by people who asked a team or institution that you approve for.</p>
      )}
      <Loaded query={page}>
        {({ machines: list, sponsored }) => (
          <>
            {list.length > 0 ? (
              <DataTable
                label="Machines awaiting approval"
                noun="approvals"
                rows={list}
                rowKey={(a) => a.id}
                view={view}
                columns={staff ? columns : columns.filter((c) => c.key !== 'address')}
                filters={filters.map((f) => (f.key === 'owner' ? { ...f, name: personNames(list, (a) => [a.owner_person, a.principal]) } : f))}
                words={(a) => [a.id, a.thumbprint, a.label, a.owner, ...personWords(a.owner_person), a.source_ip, a.machine.hostname, a.machine.product, a.machine.os, askedOf(a)]}
                placeholder="Name, person or address"
                sort="added"
              />
            ) : (
              <Card>No machines are waiting for approval.</Card>
            )}
            {sponsored && sponsored.length > 0 && (
              <Section title="Approved machines" hint={`${sponsored.length}`}>
                <p className="mb-3 text-sm text-muted">
                  Machines that a team or institution you approve for vouched for, or holds now. Unenrolling one stops it and sends it back to wait for
                  approval.
                </p>
                <DataTable
                  label="Approved machines"
                  noun="machines"
                  rows={sponsored}
                  rowKey={(m) => m.id}
                  view={joined}
                  columns={sponsoredColumns}
                  filters={sponsoredFilters}
                  words={(m) => [m.id, m.label, m.owner, m.team?.title ?? '', ...m.sponsors.map((s) => s.title)]}
                  placeholder="Name or owner"
                  sort="name"
                />
              </Section>
            )}
          </>
        )}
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

function Unenroll({ machine: m }: { machine: Sponsored }) {
  const [asking, setAsking] = useState(false);
  const unenroll = useChange(() => api.unenroll(m.id), () => setAsking(false));
  return (
    <>
      <button type="button" className="btn" aria-label={`Unenroll ${m.label}`} onClick={() => setAsking(true)}>
        Unenroll
      </button>
      {asking && (
        <ConfirmDialog
          title={`Unenroll ${m.label}?`}
          confirmLabel="Unenroll the machine"
          pending={unenroll.isPending}
          error={unenroll.error}
          onConfirm={() => unenroll.mutate(undefined)}
          onClose={() => setAsking(false)}
        >
          <p>The machine stops running jobs at once. It joins again once it is approved.</p>
        </ConfirmDialog>
      )}
    </>
  );
}
