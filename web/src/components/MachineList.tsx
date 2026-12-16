'use client';

import Link from 'next/link';
import type { MachineSummary } from '@/lib/api';
import { AgentVersion, Ago, StateBadge } from './ui';

// MachineList is a table on a wide screen and a stack of cards on a phone.
export function MachineList({ machines, owners = false }: { machines: MachineSummary[]; owners?: boolean }) {
  const heads = ['Machine', 'State', ...(owners ? ['Owner'] : []), 'Release', 'htc-zygote', 'Last in touch'];
  return (
    <div className="rounded-lg border border-line bg-card">
      <table className="w-full text-sm">
        <thead className="hidden border-b border-line text-left text-muted md:table-header-group">
          <tr>
            {heads.map((h) => (
              <th key={h} scope="col" className="px-4 py-2 font-medium whitespace-nowrap">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody className="divide-y divide-line">
          {machines.map((m) => (
            <tr key={m.id} className="block px-4 py-3 md:table-row md:p-0">
              <td className="block md:table-cell md:px-4 md:py-3">
                <Link href={`/machines/${m.id}`} prefetch={false} className="link text-base font-semibold break-words md:text-sm">
                  {m.label}
                </Link>
                {m.hostname && m.hostname !== m.label && <div className="break-all text-muted">{m.hostname}</div>}
              </td>
              <td className="block py-1 md:table-cell md:px-4 md:py-3">
                <StateBadge state={m.state} />
              </td>
              {owners && <Cell head="Owner">{m.owner}</Cell>}
              <Cell head="Release">
                {m.running || 'none'}
                {m.release && m.release !== m.running && <div className="text-muted">should run {m.release}</div>}
              </Cell>
              <Cell head="htc-zygote">
                <AgentVersion agent={m.agent} />
                {m.agent.updates !== 'on' && m.agent.text && <div className="text-muted">{m.agent.text}</div>}
              </Cell>
              <Cell head="Last in touch">
                <Ago at={m.seen_at} />
              </Cell>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function Cell({ head, children }: { head: string; children: React.ReactNode }) {
  return (
    <td className="flex gap-2 py-0.5 md:table-cell md:px-4 md:py-3">
      <span className="w-28 shrink-0 text-muted md:hidden">{head}</span>
      <div className="min-w-0 break-words">{children}</div>
    </td>
  );
}
