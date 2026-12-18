'use client';

import Link from 'next/link';
import type { Refusal } from '@/lib/api';
import type { Column } from '@/lib/table';
import { useView } from '@/lib/useView';
import { DataTable } from './DataTable';

/** The commit as a person reads it: "this commit" for the one in force. */
function commitText(r: Refusal, live: string | undefined): string {
  if (!r.commit) return 'unknown';
  return r.commit === live ? 'this commit' : r.commit.slice(0, 12);
}

// Refusals lists machines that refused the configuration that a commit gave
// them, or rolled it back.
export function Refusals({ list, live }: { list: Refusal[]; live?: string }) {
  const view = useView('refused');
  const columns: Column<Refusal>[] = [
    {
      key: 'name',
      head: 'Machine',
      sort: (r) => r.label,
      cell: (r) => (
        <Link href={`/machines/${r.id}`} prefetch={false} className="link">
          {r.label}
        </Link>
      ),
    },
    { key: 'commit', head: 'Commit', sort: (r) => commitText(r, live), cell: (r) => <code className="text-xs">{commitText(r, live)}</code> },
    { key: 'reason', head: 'Reason', sort: (r) => r.reason, cell: (r) => <span className="break-words">{r.rolled_back ? `Rolled back: ${r.reason}` : r.reason}</span> },
  ];
  return (
    <DataTable
      label="Machines that refused their configuration"
      noun="refused"
      rows={list}
      rowKey={(r) => r.id}
      small={10}
      view={view}
      columns={columns}
      filters={[{ key: 'commit', head: 'Commit', values: (r) => commitText(r, live) }]}
      words={(r) => [r.id, r.label, r.reason, r.commit]}
      sort="name"
    />
  );
}
