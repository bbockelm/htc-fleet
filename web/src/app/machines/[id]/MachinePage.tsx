'use client';

import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import { AuditLog } from '@/components/AuditLog';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { DataTable } from '@/components/DataTable';
import { HostProblems } from '@/components/HostProblems';
import { HostSettings } from '@/components/HostSettings';
import { LogViewer } from '@/components/LogViewer';
import { MachineFactsList } from '@/components/MachineFactsList';
import { PersonName } from '@/components/Person';
import { ProfileForm } from '@/components/ProfileForm';
import { SettingsForm, type Changes as NewValues } from '@/components/SettingsForm';
import { AgentVersion, Ago, Badge, Card, ErrorText, Facts, Loaded, Notice, Page, SignedElsewhere, StateBadge } from '@/components/ui';
import { api, type Machine } from '@/lib/api';
import { dateTime, shortImage, shortKey } from '@/lib/format';
import { useChange } from '@/lib/hooks';
import type { Column } from '@/lib/table';
import { useResolvedParams } from '@/lib/useResolvedParams';
import { useView } from '@/lib/useView';

export function MachinePage() {
  const { id } = useResolvedParams<{ id: string }>('/machines/[id]');
  const machine = useQuery({ queryKey: ['machine', id], queryFn: () => api.machine(id), enabled: id !== '' && id !== '_', refetchInterval: 5_000 });
  return (
    <Page title={machine.data?.label ?? 'Machine'} actions={machine.data && <StateBadge state={machine.data.state} />}>
      <Loaded query={machine}>{(m) => <Details machine={m} />}</Loaded>
    </Page>
  );
}

function Details({ machine: m }: { machine: Machine }) {
  const revoked = m.state.key === 'revoked';
  const save = useChange((changes: NewValues) => api.setValues(m.id, changes));
  return (
    <>
      <Notice tone={m.state.tone}>
        <p className="break-words">{m.state.text}</p>
        {m.suspended && m.state.key !== 'suspended' && <p>Suspended by staff.</p>}
        {m.paused && m.state.key !== 'paused' && <p>Paused by the owner.</p>}
        {m.clock_off !== 0 && <p>Its clock is off by about {Math.round(Math.abs(m.clock_off) / 60)} minutes. It cannot get pool tokens until the clock is fixed.</p>}
      </Notice>
      {!revoked && <HostProblems machine={m} />}

      {m.settings.length > 0 && (
        <Card title="Settings">
          <SettingsForm settings={m.settings} pending={save.isPending} error={save.error} onSave={(c, done) => save.mutate(c, { onSuccess: done })} />
        </Card>
      )}

      <Card title="Status">
        <Facts
          rows={[
            ['Release', m.release || 'none'],
            ['Running', m.running || 'nothing'],
            ['Held', m.held],
            ['Profile', m.profile || 'none'],
            ['htc-zygote', <AgentVersion key="v" agent={m.agent} />],
            ['Updates', m.agent.text],
            ['Update error', m.agent.error],
          ]}
        />
        {m.components.length > 0 && (
          <ul className="mt-4 divide-y divide-line border-t border-line text-sm">
            {m.components.map((c) => (
              <li key={c.name} className="py-2">
                <span className="mr-2 font-medium">{c.name}</span>
                <Badge tone={c.state === 'running' ? 'good' : c.state === 'failed' ? 'bad' : 'idle'}>{c.state}</Badge>
                <span className="ml-2 break-all text-muted">{shortImage(c.image)}</span>
                {c.error && <p className="break-words text-bad">{c.error}</p>}
              </li>
            ))}
          </ul>
        )}
      </Card>

      {m.staff && !revoked && (
        <Card title="Staff">
          <div className="space-y-5">
            <ProfileForm key={m.profile} machine={m} />
            {m.state.key !== 'awaiting' && <Suspend machine={m} />}
          </div>
        </Card>
      )}

      <Card title="Machine details">
        <MachineFactsList
          machine={m.machine}
          more={[
            ['Owner', <PersonName key="owner" person={m.owner_person} fallback={m.owner} />],
            ['Last contact', <Ago key="seen" at={m.seen_at} />],
            ['Network address', m.source_ip],
            ['Added', dateTime(m.created_at)],
            ['Revoked', dateTime(m.revoked_at)],
            ['Identifier', m.id],
            ['Key', <code key="key">{shortKey(m.fingerprint)}</code>],
          ]}
        />
        {!revoked && <Rename key={m.label} machine={m} />}
      </Card>

      {m.host_settings && (
        <Card title="Settings on the machine">
          <HostSettings settings={m.host_settings} />
        </Card>
      )}

      {m.rendered.length > 0 && (
        <Card title="Software running">
          <div className="mb-3">
            <SignedElsewhere />
          </div>
          {m.rendered.map((c) => (
            <details key={c.name} className="border-t border-line py-2 text-sm">
              <summary className="min-h-8 cursor-pointer font-medium">{c.name}</summary>
              <div className="space-y-3 pt-2">
                <Facts
                  rows={[
                    ['Image', <code key="i" className="break-all">{c.image}</code>],
                    ['Command', c.command?.length ? <code key="c" className="break-all">{c.command.join(' ')}</code> : ''],
                    ['Network', c.network],
                    ['Environment', Object.entries(c.env ?? {}).map(([k, v]) => `${k}=${v}`).join(', ')],
                    ['Mounts', c.mounts.join('; ')],
                    ['Privileges', c.powers.join('; ')],
                    ['Pool token', c.token_file],
                  ]}
                />
                {c.files.map((f) => (
                  <figure key={f.path}>
                    <figcaption className="text-muted">{f.path}</figcaption>
                    <pre className="overflow-x-auto rounded-sm bg-sunk p-3 font-mono text-xs" tabIndex={0}>
                      {f.text}
                    </pre>
                  </figure>
                ))}
              </div>
            </details>
          ))}
          {m.isolation && (
            <details className="border-t border-line py-2 text-sm">
              <summary className="min-h-8 cursor-pointer font-medium">Isolated networks</summary>
              <div className="space-y-3 pt-2">
                <p className="text-muted">
                  Containers on these networks are blocked from the machine and its local networks, except for what is listed here.
                </p>
                <Facts
                  rows={[
                    ...m.isolation.zones.map((z): [string, string] => [
                      `Zone ${z.name}`,
                      `Network ${z.network}, bridge ${z.bridge}. Can reach ${z.reaches.length > 0 ? z.reaches.join('; ') : 'nothing else'}.`,
                    ]),
                    // Facts leaves out the row when there are no blocks.
                    ['Also blocked', m.isolation.blocks.join('; ')],
                  ]}
                />
              </div>
            </details>
          )}
        </Card>
      )}

      {m.pool_tokens.length > 0 && (
        <Card title="Pool tokens">
          <p className="mb-2 text-sm text-muted">
            The machine joins the pool as {m.pool_tokens[0].subject} with these tokens. They stay valid until they expire, even if the machine is
            revoked, unless the pool blocks them.
          </p>
          <ul className="space-y-1 text-sm">
            {m.pool_tokens.map((t) => (
              <li key={t.id} className="break-all">
                <code>{t.id}</code>, expires {dateTime(t.expires)}
              </li>
            ))}
          </ul>
        </Card>
      )}

      {m.state.key !== 'awaiting' && (
        <Card title="Logs">
          <LogViewer machine={m} />
        </Card>
      )}

      <Card title="Change history">
        <Changes machine={m} />
      </Card>

      <Card title="Audit log">
        <p className="mb-3 text-sm text-muted">
          Entries marked <em>From the machine</em> are reported by the machine.
        </p>
        <AuditLog machine={m.id} prefix="audit" />
      </Card>

      {!revoked && <Revoke machine={m} />}
    </>
  );
}

function Rename({ machine: m }: { machine: Machine }) {
  const [label, setLabel] = useState(m.label);
  const rename = useChange((name: string) => api.setLabel(m.id, name));
  return (
    <form
      className="mt-4 space-y-2"
      onSubmit={(e) => {
        e.preventDefault();
        rename.mutate(label);
      }}
    >
      <label htmlFor="name" className="block text-sm font-medium text-strong">
        Name
      </label>
      <div className="flex flex-wrap gap-2">
        <input id="name" value={label} maxLength={80} required onChange={(e) => setLabel(e.target.value)} className="field max-w-md flex-1 basis-48" />
        <button type="submit" className="btn" disabled={rename.isPending || label === m.label}>
          Rename
        </button>
      </div>
      <ErrorText error={rename.error} />
    </form>
  );
}

function Suspend({ machine: m }: { machine: Machine }) {
  const change = useChange((suspended: boolean) => api.suspend(m.id, suspended));
  return (
    <div className="space-y-2">
      <p className="text-sm">
        {m.suspended
          ? 'Suspended. The machine keeps its settings and its access.'
          : 'A suspended machine finishes its current work, then stops. It keeps its settings and its access to this service and the pool. To remove access, revoke it.'}
      </p>
      <button type="button" className="btn" disabled={change.isPending} onClick={() => change.mutate(!m.suspended)}>
        {m.suspended ? 'Resume' : 'Suspend'}
      </button>
      <ErrorText error={change.error} />
    </div>
  );
}

function Revoke({ machine: m }: { machine: Machine }) {
  const [asking, setAsking] = useState(false);
  const revoke = useChange(() => api.revoke(m.id), () => setAsking(false));
  const awaiting = m.state.key === 'awaiting';
  const verb = awaiting ? 'Withdraw' : 'Revoke';
  return (
    <Card title="Remove the machine">
      <p className="mb-3 text-sm">
        {awaiting
          ? 'Withdraw the machine if you no longer want it to join. It cannot rejoin with the same key.'
          : "Revoking removes the machine's access immediately. It cannot rejoin with the same key."}
      </p>
      <button type="button" className="btn" onClick={() => setAsking(true)}>
        {verb}
      </button>
      {asking && (
        <ConfirmDialog
          title={`${verb} ${m.label}?`}
          confirmLabel={`${verb} the machine`}
          pending={revoke.isPending}
          error={revoke.error}
          onConfirm={() => revoke.mutate(undefined)}
          onClose={() => setAsking(false)}
        >
          <p>This cannot be undone. To add the machine again, set it up with a new key.</p>
        </ConfirmDialog>
      )}
    </Card>
  );
}

const events: Column<Machine['events'][number] & { key: number }>[] = [
  { key: 'at', head: 'Time', kind: 'time', down: true, sort: (e) => e.at, cell: (e) => <time dateTime={e.at} className="text-muted md:whitespace-nowrap">{dateTime(e.at)}</time> },
  { key: 'text', head: 'Change', sort: (e) => e.text, cell: (e) => e.text },
];

function Changes({ machine: m }: { machine: Machine }) {
  const view = useView('change');
  if (m.events.length === 0) return <p className="text-sm text-muted">No changes reported yet.</p>;
  return (
    <DataTable
      label="Change history"
      noun="changes"
      rows={m.events.map((e, key) => ({ ...e, key }))}
      rowKey={(e) => String(e.key)}
      small={10}
      view={view}
      columns={events}
      words={(e) => [e.text]}
      sort="-at"
    />
  );
}
