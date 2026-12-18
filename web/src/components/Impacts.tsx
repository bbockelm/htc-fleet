'use client';

import Link from 'next/link';
import type { Impact } from '@/lib/api';
import type { Column } from '@/lib/table';
import { useView } from '@/lib/useView';
import { DataTable } from './DataTable';

const impacts: Column<Impact>[] = [
  {
    key: 'name',
    head: 'Machine',
    sort: (i) => i.label,
    cell: (i) => (
      <Link href={`/machines/${i.id}`} prefetch={false} className="link">
        {i.label}
      </Link>
    ),
  },
  { key: 'what', head: 'What', sort: effect, cell: effect },
];

function effect(i: Impact): string {
  return i.problem || (i.from === i.to ? `${i.to}, with changed values` : `${i.from || 'nothing'} becomes ${i.to || 'nothing'}`);
}

// Impacts lists machines and what happens to each.
export function Impacts({ list, prefix, label }: { list: Impact[]; prefix: string; label: string }) {
  const view = useView(prefix);
  return (
    <DataTable
      label={label}
      noun={prefix}
      rows={list}
      rowKey={(i) => i.id}
      small={10}
      view={view}
      columns={impacts}
      words={(i) => [i.id, i.label, effect(i)]}
      sort="name"
    />
  );
}
