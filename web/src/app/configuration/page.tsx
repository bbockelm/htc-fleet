'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { UpdateStatus } from '@/components/UpdateStatus';
import { Ago, Badge, Card, ErrorText, Facts, Loaded, Notice, Page, SignedElsewhere } from '@/components/ui';
import { api, type Configuration, type Impact, type Profile, type Release } from '@/lib/api';
import { count } from '@/lib/format';
import { useChange } from '@/lib/hooks';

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
          <p>{c.commit ? 'Nothing of it is used. The last good commit stays in force.' : 'There is no good commit yet, so machines get no configuration.'}</p>
        </Notice>
      )}
      {c.check_error && (
        <Notice tone="bad" title="The repository could not be read.">
          <p className="break-words">{c.check_error}</p>
        </Notice>
      )}
      <Card title="In force">
        <Facts
          rows={[
            ['Repository', c.repository],
            ['Branch', c.branch],
            ['Commit', c.commit ? <code key="c">{short(c.commit)}</code> : 'none yet'],
            ['In force since', c.since && <Ago key="s" at={c.since} />],
            ['Last checked', <Ago key="l" at={c.checked_at} />],
            ['Trusted keys', c.keys.map((k) => k.replace(/(.{4})(?=.)/g, '$1 ')).join(', ')],
          ]}
        />
        <button type="button" className="btn mt-4" disabled={check.isPending} onClick={() => check.mutate(undefined)}>
          Check now
        </button>
        <ErrorText error={check.error} />
      </Card>
      {!!c.held?.length && (
        <Card title="Machines on an earlier configuration">
          <p className="mb-2 text-sm">Their own values do not fit their profile, so they keep what they had.</p>
          <Impacts list={c.held} />
        </Card>
      )}
      {c.profiles && <Contents profiles={c.profiles} releases={c.releases ?? []} />}
    </>
  );
}

function Impacts({ list }: { list: Impact[] }) {
  return (
    <ul className="list-disc space-y-1 pl-5 text-sm">
      {list.map((i) => (
        <li key={i.id} className="break-words">
          <Link href={`/machines/${i.id}`} prefetch={false} className="link">
            {i.label}
          </Link>
          {i.problem ? `: ${i.problem}` : i.from === i.to ? `: other values for ${i.to}` : `: ${i.from} becomes ${i.to}`}
        </li>
      ))}
    </ul>
  );
}

function Contents({ profiles, releases }: { profiles: Profile[]; releases: Release[] }) {
  return (
    <>
      <Card title="Profiles">
        <ul className="divide-y divide-line text-sm">
          {profiles.map((p) => (
            <li key={p.name} className="space-y-1 py-3 first:pt-0 last:pb-0">
              <p>
                <strong className="mr-2">{p.name}</strong>
                {p.default && <Badge tone="idle">for new machines</Badge>}
              </p>
              {p.description && <p>{p.description}</p>}
              <p className="text-muted">
                Runs {p.release.replace('/', ' ')} on {count(p.machines, 'machine')}
              </p>
              {Object.entries(p.values ?? {}).map(([k, v]) => (
                <p key={k} className="font-mono text-xs break-all">
                  {k} = {v}
                </p>
              ))}
              {!!p.owner_may_set?.length && <p className="text-muted">Owners may set {p.owner_may_set.join(', ')}</p>}
            </li>
          ))}
        </ul>
      </Card>
      <Card title="Releases">
        <ul className="divide-y divide-line text-sm">
          {releases.map((r) => (
            <li key={r.digest} className="py-3 first:pt-0 last:pb-0">
              <strong>
                {r.name} {r.version}
              </strong>
              <p className="text-muted">
                Assigned to {count(r.machines, 'machine')}, epoch {r.epoch}
              </p>
              <p className="font-mono text-xs break-all">{r.digest}</p>
            </li>
          ))}
        </ul>
      </Card>
    </>
  );
}

function Branch() {
  const [branch, setBranch] = useState('');
  const preview = useChange((name: string) => api.previewBranch(name));
  const p = preview.data;
  return (
    <Card title="Try a branch">
      <form
        className="space-y-2"
        onSubmit={(e) => {
          e.preventDefault();
          preview.mutate(branch.trim());
        }}
      >
        <label htmlFor="branch" className="block text-sm">
          See what another branch of the repository would change, without using it.
        </label>
        <div className="flex flex-wrap gap-2">
          <input id="branch" value={branch} required onChange={(e) => setBranch(e.target.value)} placeholder="Branch" autoComplete="off" autoCapitalize="off" spellCheck={false} className="field max-w-md flex-1 basis-48" />
          <button type="submit" className="btn" disabled={preview.isPending}>
            Check
          </button>
        </div>
        <ErrorText error={preview.error} />
      </form>
      {p && (
        <div role="status" className="mt-4 space-y-3 text-sm">
          {p.refused_reason ? (
            <Notice tone="bad" title="It would be refused.">
              <pre className="mt-2 overflow-x-auto font-mono text-xs whitespace-pre-wrap">{p.refused_reason}</pre>
            </Notice>
          ) : (
            <>
              <p>
                Commit <code>{short(p.commit)}</code> is good. It would change {count(p.changed?.length ?? 0, 'machine')}.
              </p>
              <Impacts list={p.changed ?? []} />
              {!!p.held?.length && (
                <Notice tone="bad" title={`${count(p.held.length, 'machine')} would keep the previous configuration:`}>
                  <Impacts list={p.held} />
                </Notice>
              )}
            </>
          )}
        </div>
      )}
    </Card>
  );
}
