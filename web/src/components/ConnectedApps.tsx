'use client';

import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import { api, type ConnectedApp } from '@/lib/api';
import { dateTime, personText } from '@/lib/format';
import { useChange, useSession } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';
import { ConfirmDialog } from './ConfirmDialog';
import { DataTable } from './DataTable';
import { PersonName, personWords } from './Person';
import { Ago, Badge, Card, Loaded, Page } from './ui';

const columns = (everyone: boolean): Column<ConnectedApp>[] => [
  { key: 'app', head: 'App', sort: (a) => a.app.toLowerCase(), cell: (a) => <AppName app={a} /> },
  ...(everyone
    ? [{ key: 'person', head: 'Person', sort: (a: ConnectedApp) => `${a.person.name ?? ''}\n${a.person.principal ?? ''}`, cell: (a: ConnectedApp) => <PersonName person={a.person} /> }]
    : []),
  { key: 'approved', head: 'Allowed', kind: 'time', down: true, sort: (a) => a.approved_at, cell: (a) => <Ago at={a.approved_at} /> },
  { key: 'used', head: 'Last used', kind: 'time', down: true, sort: (a) => a.used_at, cell: (a) => <Ago at={a.used_at} /> },
  { key: 'ends', head: 'Ends', kind: 'time', sort: (a) => a.ends_at, cell: (a) => dateTime(a.ends_at) },
  { key: 'remove', head: 'Remove', cell: (a) => <Remove app={a} everyone={everyone} /> },
];

const filters: Filter<ConnectedApp>[] = [
  { key: 'host', head: 'Described on', values: (a) => a.client_host },
  { key: 'sees', head: 'Sees', values: (a) => (a.staff ? 'Every machine' : 'Own machines') },
];

function AppName({ app: a }: { app: ConnectedApp }) {
  return (
    <span>
      <strong>{a.app || a.client_host}</strong>{' '}
      <span className="text-sm text-ink-500" title={a.client_id}>
        on {a.client_host}
      </span>{' '}
      {a.staff && <Badge tone="busy">Sees every machine</Badge>}
    </span>
  );
}

// ConnectedApps lists the apps that may read machines as the person, and
// lets them remove one. Staff may list and remove everybody's.
export function ConnectedApps() {
  const session = useSession().data;
  const view = useView();
  const everyone = !!session?.staff && view.get('everyone') === 'true';
  const on = !!session?.apps;
  const apps = useQuery({ queryKey: ['connected-apps', everyone], queryFn: () => api.connectedApps(everyone), refetchInterval: 60_000, enabled: on });
  if (session && !on) {
    return (
      <Page title="Connected apps">
        <Card>This fleet has no connected apps. Apps such as Claude cannot read machines here.</Card>
      </Page>
    );
  }
  return (
    <Page title="Connected apps">
      <p>
        These apps, such as Claude, can read machines as {everyone ? 'the person who allowed them' : 'you'}. Signing out does not stop them. Remove an
        app to stop it at once; to use it again, connect it again from the app.
      </p>
      {session?.staff && (
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" checked={everyone} onChange={(e) => view.set({ everyone: e.target.checked ? 'true' : '' })} />
          Show everyone&apos;s apps
        </label>
      )}
      <Loaded query={apps}>
        {(all) =>
          all.length > 0 ? (
            <DataTable
              label="Connected apps"
              noun="apps"
              rows={all}
              rowKey={(a) => a.id}
              view={view}
              columns={columns(everyone)}
              filters={filters}
              words={(a) => [a.app, a.client_host, a.client_id, ...personWords(a.person)]}
              placeholder={everyone ? 'App, name or address' : 'App'}
              sort="-approved"
            />
          ) : (
            <Card>{everyone ? 'Nobody has connected an app.' : 'You have not connected an app.'}</Card>
          )
        }
      </Loaded>
    </Page>
  );
}

function Remove({ app: a, everyone }: { app: ConnectedApp; everyone: boolean }) {
  const [asking, setAsking] = useState(false);
  const remove = useChange(() => api.revokeApp(a.id), () => setAsking(false));
  const name = a.app || a.client_host;
  return (
    <>
      <button type="button" className="btn" onClick={() => setAsking(true)}>
        Remove
      </button>
      {asking && (
        <ConfirmDialog
          title={everyone ? `Remove ${name} for ${personText(a.person)}?` : `Remove ${name}?`}
          confirmLabel="Remove"
          onConfirm={() => remove.mutate(undefined)}
          onClose={() => setAsking(false)}
          pending={remove.isPending}
          error={remove.error}
        >
          <p>It stops reading machines at once. To use it again, connect it again from the app.</p>
        </ConfirmDialog>
      )}
    </>
  );
}
