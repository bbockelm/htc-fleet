'use client';

import { useState } from 'react';
import { api, type FoundPerson, type Grant } from '@/lib/api';
import { dateTime, fromLocal, personText } from '@/lib/format';
import { useChange } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';
import { ConfirmDialog } from './ConfirmDialog';
import { DataTable } from './DataTable';
import { FindPerson } from './FindPerson';
import { PersonName, personKey, personNames, personWords } from './Person';
import { Ago, Badge, ErrorText } from './ui';

const columns: Column<Grant>[] = [
  {
    key: 'person',
    head: 'Person',
    sort: (g) => `${g.person.name ?? ''}\n${g.person.principal ?? ''}`,
    cell: (g) => <PersonName person={g.person} />,
  },
  { key: 'by', head: 'Granted by', sort: (g) => `${g.by.name ?? ''}\n${g.by.principal ?? ''}`, cell: (g) => <PersonName person={g.by} /> },
  { key: 'created', head: 'Granted', kind: 'time', down: true, sort: (g) => g.created_at, cell: (g) => <Ago at={g.created_at} /> },
  {
    key: 'expires',
    head: 'Ends',
    kind: 'time',
    sort: (g) => g.expires_at,
    cell: (g) => (g.live ? (g.expires_at ? dateTime(g.expires_at) : 'Never') : <Badge tone="idle">Ended</Badge>),
  },
  { key: 'withdraw', head: 'Withdraw', cell: (g) => (g.live && g.person.principal ? <Withdraw grant={g} /> : null) },
];

const filters: Filter<Grant>[] = [
  { key: 'state', head: 'State', values: (g) => (g.live ? 'In force' : 'Ended') },
  // Its choices are named by the table.
  { key: 'by', head: 'Granted by', values: (g) => personKey(g.by, '') },
];

// GrantList shows the grants, which staff can withdraw.
export function GrantList({ grants }: { grants: Grant[] }) {
  const view = useView();
  const by = personNames(grants, (g) => [g.by, '']);
  return (
    <DataTable
      label="Grants"
      noun="grants"
      rows={grants}
      rowKey={(g) => g.person.principal ?? ''}
      view={view}
      columns={columns}
      filters={filters.map((f) => (f.key === 'by' ? { ...f, name: by } : f))}
      words={(g) => [...personWords(g.person), ...personWords(g.by)]}
      placeholder="Name, address or identifier"
      sort="-created"
    />
  );
}

function Withdraw({ grant: g }: { grant: Grant }) {
  const [asking, setAsking] = useState(false);
  const withdraw = useChange(() => api.withdrawGrant(g.person.principal ?? ''), () => setAsking(false));
  return (
    <>
      <button type="button" className="btn" onClick={() => setAsking(true)}>
        Withdraw
      </button>
      {asking && (
        <ConfirmDialog
          title={`Withdraw the grant for ${personText(g.person)}?`}
          confirmLabel="Withdraw"
          onConfirm={() => withdraw.mutate(undefined)}
          onClose={() => setAsking(false)}
          pending={withdraw.isPending}
          error={withdraw.error}
        >
          <p>Machines they add from now on will need staff approval.</p>
        </ConfirmDialog>
      )}
    </>
  );
}

// GrantForm lets staff pick a person who signed in, and let them add machines
// without approval.
export function GrantForm() {
  const [picked, setPicked] = useState<FoundPerson | null>(null);
  const [until, setUntil] = useState('');
  const [round, setRound] = useState(0);
  const grant = useChange(
    () => api.grant(picked?.principal ?? '', until ? fromLocal(until) : null),
    () => {
      setPicked(null);
      setRound((r) => r + 1);
      setUntil('');
    },
  );
  return (
    <form
      className="space-y-4"
      onSubmit={(e) => {
        e.preventDefault();
        if (picked) grant.mutate(undefined);
      }}
    >
      <FindPerson key={round} id="grant" picked={picked} onPick={setPicked} />
      <div className="max-w-60">
        <label htmlFor="grant-until" className="mb-1 block text-sm font-medium">
          Until (optional)
        </label>
        <input id="grant-until" type="datetime-local" className="field" value={until} onChange={(e) => setUntil(e.target.value)} />
      </div>
      <button type="submit" className="btn btn-primary" disabled={!picked || grant.isPending}>
        {picked ? `Let ${personText(picked)} add machines` : 'Choose a person first'}
      </button>
      <ErrorText error={grant.error} />
    </form>
  );
}
