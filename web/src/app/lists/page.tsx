'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { DataTable } from '@/components/DataTable';
import { PersonName, personKey, personNames, personWords } from '@/components/Person';
import { Ago, Card, Loaded, Page } from '@/components/ui';
import { api, type ApprovedList } from '@/lib/api';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';

const ended = (l: ApprovedList) => Date.parse(l.expires) <= Date.now();

const columns: Column<ApprovedList>[] = [
  {
    key: 'group',
    head: 'List',
    sort: (l) => l.group,
    cell: (l) => (
      <>
        <Link href={`/lists/${l.id}`} prefetch={false} className="link text-base font-semibold wrap-anywhere md:text-sm">
          {l.group}
        </Link>
        <p className="text-muted wrap-anywhere">{l.source}</p>
      </>
    ),
  },
  { key: 'profile', head: 'Profile', sort: (l) => l.profile, cell: (l) => l.profile },
  { key: 'by', head: 'Approved by', sort: (l) => `${l.by}\n${l.principal}`, cell: (l) => <PersonName person={l.by_person} fallback={l.by} /> },
  { key: 'created', head: 'Approved', kind: 'time', down: true, sort: (l) => l.created_at, cell: (l) => <Ago at={l.created_at} /> },
  {
    key: 'expires',
    head: 'Ends',
    kind: 'time',
    sort: (l) => l.expires,
    cell: (l) => (ended(l) ? 'Ended' : new Date(l.expires).toLocaleDateString(undefined, { dateStyle: 'medium' })),
  },
  { key: 'used', head: 'Joined', kind: 'number', down: true, sort: (l) => l.used, cell: (l) => l.used },
  { key: 'unused', head: 'Not yet', kind: 'number', down: true, sort: (l) => l.unused, cell: (l) => l.unused },
  { key: 'ended', head: 'Expired or withdrawn', kind: 'number', down: true, sort: (l) => l.expired + l.withdrawn, cell: (l) => l.expired + l.withdrawn },
];

const filters: Filter<ApprovedList>[] = [
  { key: 'state', head: 'State', values: (l) => (ended(l) ? 'Ended' : 'Open') },
  { key: 'profile', head: 'Profile', values: (l) => l.profile },
  // Its choices are named by the list.
  { key: 'by', head: 'Approved by', values: (l) => personKey(l.by_person, l.principal) },
];

export default function Lists() {
  const lists = useQuery({ queryKey: ['lists'], queryFn: api.lists, refetchInterval: 30_000 });
  const view = useView();
  return (
    <Page
      title="Machine lists"
      actions={
        <Link href="/lists/new" prefetch={false} className="btn btn-primary">
          Upload a list
        </Link>
      }
    >
      <p>A machine on one of these lists joins by itself when it asks, if its key, serial number and host name are those on the list.</p>
      <Loaded query={lists}>
        {(all) =>
          all.length > 0 ? (
            <DataTable
              label="Lists of machines"
              noun="lists"
              rows={all}
              rowKey={(l) => l.id}
              view={view}
              columns={columns}
              filters={filters.map((f) => (f.key === 'by' ? { ...f, name: personNames(all, (l) => [l.by_person, l.principal]) } : f))}
              words={(l) => [l.id, l.group, l.source, l.profile, l.by, ...personWords(l.by_person)]}
              placeholder="Name, source or person"
              sort="-created"
            />
          ) : (
            <Card>No list was uploaded yet.</Card>
          )
        }
      </Loaded>
    </Page>
  );
}
