'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { CommitLog } from '@/components/AuditLog';
import { ConfigNotes } from '@/components/ConfigNotes';
import { DataTable } from '@/components/DataTable';
import { Impacts } from '@/components/Impacts';
import { Refusals } from '@/components/Refusals';
import { SlackNotifications } from '@/components/SlackNotifications';
import { UpdateStatus } from '@/components/UpdateStatus';
import { Ago, Badge, Card, ErrorText, Facts, Loaded, Notice, Page, SignedElsewhere } from '@/components/ui';
import { api, type Configuration, type Profile, type Release } from '@/lib/api';
import { count, number } from '@/lib/format';
import { useChange } from '@/lib/hooks';
import type { Column } from '@/lib/table';
import { useView } from '@/lib/useView';

export default function ConfigurationPage() {
  const configuration = useQuery({ queryKey: ['configuration'], queryFn: api.configuration, refetchInterval: 10_000 });
  const updates = useQuery({ queryKey: ['updates'], queryFn: api.updates, refetchInterval: 10_000 });
  const resume = useChange((digest: string) => api.resumeUpdate(digest));
  return (
    <Page title="Configuration">
      <SignedElsewhere />
      <Loaded query={configuration}>{(c) => <InForce configuration={c} />}</Loaded>
      <Card title="htc-zygote" id="updates">
        <Loaded query={updates}>
          {(u) => <UpdateStatus updates={u} pending={resume.isPending} error={resume.error} onResume={() => resume.mutate(u.digest ?? '')} />}
        </Loaded>
      </Card>
      <Branch />
      <Card title="Configuration history">
        <CommitLog prefix="commit" />
      </Card>
    </Page>
  );
}

const short = (commit: string) => commit.slice(0, 12);

function InForce({ configuration: c }: { configuration: Configuration }) {
  const check = useChange(api.checkNow);
  return (
    <>
      {c.refused_commit && (
        <Notice tone="bad" title={`Commit ${short(c.refused_commit)} was refused.`}>
          <pre className="my-2 overflow-x-auto font-mono text-xs whitespace-pre-wrap">{c.refused_reason}</pre>
          <p>{c.commit ? 'None of it is used. The last good commit stays in effect.' : 'There is no good commit yet, so machines get no configuration.'}</p>
        </Notice>
      )}
      {c.check_error && (
        <Notice tone="bad" title="The repository could not be read.">
          <p className="break-words">{c.check_error}</p>
        </Notice>
      )}
      {!!c.notes?.length && <ConfigNotes notes={c.notes} />}
      <Card title="Current configuration">
        <Facts
          rows={[
            ['Repository', c.repository],
            ['Branch', c.branch],
            ['Commit', c.commit ? <code key="c">{short(c.commit)}</code> : 'none yet'],
            ['Active since', c.since && <Ago key="s" at={c.since} />],
            ['Last checked', <Ago key="l" at={c.checked_at} />],
            ['Trusted keys', c.keys.map((k) => k.replace(/(.{4})(?=.)/g, '$1 ')).join(', ')],
          ]}
        />
        <button type="button" className="btn mt-4" disabled={check.isPending} onClick={() => check.mutate(undefined)}>
          Check now
        </button>
        <ErrorText error={check.error} />
      </Card>
      <SlackNotifications n={c.notifications} />
      {!!c.refusals?.length && (
        <Card title="Machines that refused their configuration">
          <Refusals list={c.refusals} live={c.commit} />
        </Card>
      )}
      {!!c.held?.length && (
        <Card title="Machines on a previous configuration">
          <p className="mb-2 text-sm">They keep their previous configuration until the problem is fixed.</p>
          <Impacts list={c.held} prefix="held" label="Machines on a previous configuration" />
        </Card>
      )}
      {c.profiles && <Contents profiles={c.profiles} releases={c.releases ?? []} />}
    </>
  );
}

const profileColumns: Column<Profile>[] = [
  {
    key: 'name',
    head: 'Profile',
    sort: (p) => p.name,
    cell: (p) => (
      <>
        <strong className="mr-2">{p.name}</strong>
        {p.default && <Badge tone="idle">for new machines</Badge>} {p.default_wsl && <Badge tone="idle">for new Windows PCs</Badge>} {p.default_mac && <Badge tone="idle">for new Macs</Badge>}
        {p.description && <p>{p.description}</p>}
        {p.file && <p className="font-mono text-xs text-muted">{p.file}</p>}
      </>
    ),
  },
  { key: 'release', head: 'Release', kind: 'version', sort: (p) => p.release, cell: (p) => p.release.replace('/', ' ') },
  { key: 'machines', head: 'Machines', kind: 'number', down: true, sort: (p) => p.machines, cell: (p) => number(p.machines) },
  {
    key: 'values',
    head: 'Values',
    cell: (p) => (
      <>
        {Object.entries(p.values ?? {}).map(([k, v]) => (
          <p key={k} className="font-mono text-xs break-all">
            {k} = {v}
          </p>
        ))}
        {!!p.owner_may_set?.length && <p className="text-muted">Owners may set {p.owner_may_set.join(', ')}</p>}
      </>
    ),
  },
];

const releaseColumns: Column<Release>[] = [
  {
    key: 'name',
    head: 'Release',
    sort: (r) => `${r.name} ${r.version}`,
    kind: 'version',
    cell: (r) => (
      <>
        <strong>{`${r.name} ${r.version}`}</strong>
        {r.problem && <p className="text-bad">Cannot be sent to machines: {r.problem}</p>}
      </>
    ),
  },
  { key: 'epoch', head: 'Epoch', kind: 'number', down: true, sort: (r) => r.epoch, cell: (r) => r.epoch },
  { key: 'machines', head: 'Machines', kind: 'number', down: true, sort: (r) => r.machines, cell: (r) => number(r.machines) },
  { key: 'digest', head: 'Digest', cell: (r) => <code className="text-xs break-all">{r.digest}</code> },
];

function Contents({ profiles, releases }: { profiles: Profile[]; releases: Release[] }) {
  const profileView = useView('profile');
  const releaseView = useView('release');
  return (
    <>
      <Card title="Profiles">
        <DataTable
          label="Profiles"
          noun="profiles"
          rows={profiles}
          rowKey={(p) => p.name}
          small={5}
          view={profileView}
          columns={profileColumns}
          words={(p) => [p.name, p.description, p.release]}
          sort="name"
        />
      </Card>
      <Card title="Releases">
        <DataTable
          label="Releases"
          noun="releases"
          rows={releases}
          rowKey={(r) => r.digest}
          small={5}
          view={releaseView}
          columns={releaseColumns}
          words={(r) => [r.name, r.version, r.digest]}
          sort="-name"
        />
      </Card>
    </>
  );
}

function Branch() {
  const [branch, setBranch] = useState('');
  const preview = useChange((name: string) => api.previewBranch(name));
  const p = preview.data;
  return (
    <Card title="Preview a branch">
      <form
        className="space-y-2"
        onSubmit={(e) => {
          e.preventDefault();
          preview.mutate(branch.trim());
        }}
      >
        <label htmlFor="branch" className="block text-sm">
          See what a branch would change before you merge it.
        </label>
        <div className="flex flex-wrap gap-2">
          <input id="branch" value={branch} required onChange={(e) => setBranch(e.target.value)} placeholder="Branch" autoComplete="off" autoCapitalize="off" spellCheck={false} className="field max-w-md flex-1 basis-48" />
          <button type="submit" className="btn" disabled={preview.isPending}>
            Preview
          </button>
        </div>
        <ErrorText error={preview.error} />
      </form>
      {p && (
        <div role="status" className="mt-4 space-y-3 text-sm">
          {p.refused_reason ? (
            <Notice tone="bad" title="This branch would be refused.">
              <pre className="mt-2 overflow-x-auto font-mono text-xs whitespace-pre-wrap">{p.refused_reason}</pre>
            </Notice>
          ) : (
            <>
              <p>
                Commit <code>{short(p.commit)}</code> is valid. It would change {count(p.changed?.length ?? 0, 'machine')}.
              </p>
              {!!p.changed?.length && <Impacts list={p.changed} prefix="changed" label="Machines that would change" />}
              {!!p.notes?.length && <ConfigNotes notes={p.notes} />}
              {!!p.held?.length && (
                <Notice tone="bad" title={`${count(p.held.length, 'machine')} would keep the previous configuration:`}>
                  <Impacts list={p.held} prefix="kept" label="Machines that would not change" />
                </Notice>
              )}
            </>
          )}
        </div>
      )}
    </Card>
  );
}
