'use client';

import { useQuery } from '@tanstack/react-query';
import { useSearchParams } from 'next/navigation';
import { useState } from 'react';
import { AgentUpdates } from '@/components/AgentUpdates';
import { AgentUpgrade } from '@/components/AgentUpgrade';
import { AuditLog } from '@/components/AuditLog';
import { AutoUpdate } from '@/components/AutoUpdate';
import { ComponentStatuses, running } from '@/components/ComponentStatuses';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { DataTable } from '@/components/DataTable';
import { HostProblems } from '@/components/HostProblems';
import { HostSettings } from '@/components/HostSettings';
import { LogViewer } from '@/components/LogViewer';
import { MachineActivity, useMachineActivity } from '@/components/MachineActivity';
import { MachineFactsList } from '@/components/MachineFactsList';
import { MachineTeamChoice } from '@/components/MachineTeam';
import { PersonName } from '@/components/Person';
import { ProfileForm } from '@/components/ProfileForm';
import { SettingsForm, type Changes as NewValues } from '@/components/SettingsForm';
import { MachineSponsors } from '@/components/Sponsors';
import { WindowsReports } from '@/components/WindowsReports';
import { AgentVersion, Ago, ErrorText, Facts, Loaded, Notice, Page, NowBadge, Section, SignedElsewhere, StaffOnly } from '@/components/ui';
import { api, type Machine } from '@/lib/api';
import { count, dateTime, memory, shortKey } from '@/lib/format';
import { useChange, useSession } from '@/lib/hooks';
import type { Column } from '@/lib/table';
import { useResolvedParams } from '@/lib/useResolvedParams';
import { useView } from '@/lib/useView';

export function MachinePage() {
  const { id } = useResolvedParams<{ id: string }>('/machines/[id]');
  const machine = useQuery({ queryKey: ['machine', id], queryFn: () => api.machine(id), enabled: id !== '' && id !== '_', refetchInterval: 5_000 });
  const activity = useMachineActivity(id, machine.data !== undefined && sends(machine.data));
  return (
    <Page
      title={machine.data?.label ?? 'Machine'}
      actions={machine.data && <NowBadge now={activity.data?.now} state={machine.data.state} own={!machine.data.staff} />}
    >
      <Loaded query={machine}>{(m) => <Details machine={m} />}</Loaded>
    </Page>
  );
}

// sends says whether a machine may have sent what it does.
const sends = (m: Machine) => m.state.key !== 'awaiting';

function Details({ machine: m }: { machine: Machine }) {
  const revoked = m.state.key === 'revoked';
  const awaiting = m.state.key === 'awaiting';
  const mine = useSession().data?.principal === m.principal;
  const save = useChange((changes: NewValues) => api.setValues(m.id, changes));
  // A section whose view is in the address, as a link to a log gives, starts open.
  const params = useSearchParams();
  const asked = (prefix: string) => [...params.keys()].some((k) => k.startsWith(prefix + '-'));
  const editable = m.settings.filter((s) => s.editable).length;
  const own = m.settings.filter((s) => s.own !== null).length;
  const kind = [m.machine.product, m.machine.cpus > 0 && count(m.machine.cpus, 'core'), m.machine.gpu || 'no GPU'].filter(Boolean).join(' · ');
  return (
    <>
      <Facts
        rows={[
          ['Owner', m.staff ? <PersonName key="owner" person={m.owner_person} fallback={m.owner} /> : ''],
          ['Kind', kind],
        ]}
      />
      <Notice tone={m.state.tone}>
        <p className="break-words">{m.state.text}</p>
        {m.suspended && m.state.key !== 'suspended' && <p>Suspended by staff.</p>}
        {m.paused && m.state.key !== 'paused' && <p>Paused by the owner.</p>}
        {m.clock_off !== 0 && <p>Its clock is off by about {Math.round(Math.abs(m.clock_off) / 60)} minutes. It cannot get pool tokens until the clock is fixed.</p>}
      </Notice>
      {!revoked && <HostProblems machine={m} />}
      {m.distress.length > 0 && (
        <Section title="Reports from Windows" open={m.state.key === 'distress' || asked('windows')} hint={count(m.distress.length, 'report')}>
          <p className="mb-3 text-sm text-muted">Windows sends these when the part of the machine that runs jobs does not start.</p>
          <WindowsReports reports={m.distress} />
        </Section>
      )}

      {sends(m) && <MachineActivity machine={m} />}

      <Section title="Release and components" hint={m.running || undefined}>
        <Facts
          rows={[
            ['Release', m.release || 'none'],
            ['Running', m.running || 'nothing'],
            ['Held', m.held],
            ['htc-zygote', <AgentVersion key="v" agent={m.agent} />],
            ['Updates', m.agent.text && <AgentUpdates key="updates" machine={m} />],
            ['Update error', m.agent.error],
            ['Last contact', <Ago key="seen" at={m.seen_at} />],
          ]}
        />
        {!revoked && !awaiting && <AutoUpdate machine={m} />}
        {!revoked && <AgentUpgrade machine={m} />}
        <ComponentStatuses components={m.components} />
        {m.staff && !revoked && !awaiting && <Suspend machine={m} />}
      </Section>

      {!revoked && (
        <Section title="Profile">
          {m.staff ? (
            <ProfileForm key={m.profile} machine={m} />
          ) : (
            <div className="space-y-2 text-sm">
              <Facts rows={[['Profile', m.profile || 'none']]} />
              {m.profile_description && <p className="text-muted">{m.profile_description}</p>}
              <p className="text-muted">Staff choose the profile.</p>
            </div>
          )}
        </Section>
      )}

      <MachineSponsors machine={m} own={mine} />

      {!revoked && !awaiting && (
        <Section title="Team">
          <p className="mb-2 text-sm text-muted">
            The team this machine counts toward, among its owner&apos;s teams. A change applies from now; earlier hours stay with the team they counted toward.
          </p>
          {m.sponsors.length > 0 && !m.staff && (
            <p className="mb-2 text-sm text-muted">Approved for {m.sponsors.map((s) => s.title).join(' and ')}; only staff can move it out.</p>
          )}
          <MachineTeamChoice machine={m.id} label={m.label || m.id} staff={m.staff} />
        </Section>
      )}

      {m.settings.length > 0 && (
        <Section title="Settings" hint={m.staff ? `${count(m.settings.length, 'setting')}, ${own} set for this machine` : editable > 0 ? `${editable} you can change` : 'set by staff'}>
          <p className="mb-2 text-sm text-muted">
            The values that {m.release || 'the release'} leaves open. A value set for this machine comes before the profile&apos;s and the release&apos;s.
          </p>
          <SettingsForm
            settings={m.settings}
            pending={save.isPending}
            error={save.error}
            onSave={(c, done) => save.mutate(c, { onSuccess: done })}
            onTest={(name, value) => api.testSetting(m.id, name, value)}
          />
        </Section>
      )}

      <Section
        title="Machine details"
        open={false}
        hint={[m.machine.hostname, m.machine.cpus > 0 && count(m.machine.cpus, 'CPU'), m.machine.memory_mb > 0 && memory(m.machine.memory_mb)].filter(Boolean).join(', ')}
      >
        <MachineFactsList
          machine={m.machine}
          more={[
            ['Owner', <PersonName key="owner" person={m.owner_person} fallback={m.owner} />],
            ['Network address', m.source_ip],
            ['Added', dateTime(m.created_at)],
            ['Revoked', dateTime(m.revoked_at)],
            ['Identifier', m.id],
            ['Key', <code key="key">{shortKey(m.fingerprint)}</code>],
          ]}
        />
        {!revoked && <Rename key={m.label} machine={m} />}
      </Section>

      {m.rendered.length > 0 && (
        <Section title="Software running" open={false} hint={[running(m.rendered), m.isolation && 'isolated networks'].filter(Boolean).join(', ')}>
          <div className="mb-3">
            <SignedElsewhere />
          </div>
          {m.rendered.map((c) => (
            <details key={c.name} className="border-t border-line py-2 text-sm">
              <summary className="min-h-8 cursor-pointer font-medium">{c.name}</summary>
              <div className="space-y-3 pt-2">
                <Facts
                  rows={[
                    c.program ? ['Program', <code key="p" className="break-all">{c.program}</code>] : ['Image', <code key="i" className="break-all">{c.image}</code>],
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
                    <pre className="max-h-96 overflow-auto rounded-sm bg-sunk p-3 font-mono text-xs" tabIndex={0}>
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
        </Section>
      )}

      {m.host_settings && (
        <Section title="Local configuration" open={!!m.host_settings.allow_lacks} hint={count(m.host_settings.origins.length, 'setting')}>
          <p className="mb-3 text-sm text-muted">Set on the machine itself, by whoever runs it. This service cannot change them.</p>
          <HostSettings settings={m.host_settings} />
        </Section>
      )}

      {m.pool_tokens.length > 0 && (
        <Section title="Pool tokens" open={false} hint={count(m.pool_tokens.length, 'token')}>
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
        </Section>
      )}

      {!awaiting && (
        <Section title="Logs" open={asked('log')} hint={m.logs.map((l) => l.name).join(', ')}>
          <LogViewer machine={m} />
        </Section>
      )}

      <Section title="Change history" open={asked('change')} hint={count(m.events.length, 'change')}>
        <Changes machine={m} />
      </Section>

      <Section title="Audit log" open={asked('audit')}>
        <p className="mb-3 text-sm text-muted">
          Entries marked <em>From the machine</em> are reported by the machine.
        </p>
        <AuditLog machine={m.id} prefix="audit" scroll />
      </Section>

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
    <div className="mt-4 space-y-2 border-t border-line pt-4">
      <div className="flex flex-wrap items-center gap-3">
        <button type="button" className="btn" disabled={change.isPending} onClick={() => change.mutate(!m.suspended)}>
          {m.suspended ? 'Resume' : 'Suspend'}
        </button>
        <StaffOnly />
      </div>
      <p className="text-sm text-muted">
        {m.suspended
          ? 'Suspended. The machine keeps its settings and its access.'
          : 'A suspended machine finishes its current work, then stops. It keeps its settings and its access to this service and the pool. To remove access, revoke it.'}
      </p>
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
    <Section title="Remove the machine">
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
    </Section>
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
      scroll
      view={view}
      columns={events}
      words={(e) => [e.text]}
      sort="-at"
    />
  );
}
