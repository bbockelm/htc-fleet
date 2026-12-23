'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useSearchParams } from 'next/navigation';
import { useState } from 'react';
import { MachineFactsList } from '@/components/MachineFactsList';
import { SponsorPicker, sponsorOf } from '@/components/Sponsors';
import { Ago, Card, ErrorText, Loaded, Notice, Page, SignedElsewhere } from '@/components/ui';
import { api, type Enrollment } from '@/lib/api';
import { useChange, useSession } from '@/lib/hooks';

export default function Authorize() {
  const code = useSearchParams().get('user_code') ?? '';
  const request = useQuery({ queryKey: ['enrollment', code], queryFn: () => api.enrollment(code), enabled: code !== '', staleTime: Infinity });
  return (
    <Page title="Authorize a machine">
      {code === '' ? <p>The link has no code.</p> : <Loaded query={request}>{(e) => <Request key={e.code} request={e} />}</Loaded>}
      <Link href="/add" prefetch={false} className="link text-sm">
        Enter another code
      </Link>
    </Page>
  );
}

const closed: Record<string, string> = {
  expired: 'This code has expired. Start again on the machine to get a new one.',
  refused: 'This machine was turned down. Start again on the machine if that was a mistake.',
  revoked: 'This machine was revoked. It needs a new key to join again.',
};

function Request({ request: r }: { request: Enrollment }) {
  const session = useSession().data;
  const [label, setLabel] = useState(r.machine.hostname);
  const [sponsorKey, setSponsorKey] = useState('');
  const sponsor = session?.may_enroll ? null : sponsorOf(r.sponsors, sponsorKey);
  const decide = useChange((accept: boolean) => api.decideEnrollment(r.code, accept, label, sponsor));
  const seen = (
    <MachineFactsList
      machine={r.machine}
      more={[
        ['Network address', r.source_ip + (r.same_ip ? ', the same as yours' : '')],
        ['Asked', <Ago key="at" at={r.created_at} />],
      ]}
    />
  );
  if (r.state === 'joined' || r.state === 'awaiting') {
    return (
      <Notice tone={r.state === 'joined' ? 'good' : 'busy'} title={r.state === 'joined' ? 'The machine is authorized.' : 'This machine needs approval.'}>
        <p className="mb-2">
          {r.state === 'joined' ? 'It will connect within a few seconds.' : 'Leave it on. It connects once it is approved; you do not need to come back here.'}
        </p>
        {r.machine_id && (
          <Link href={`/machines/${r.machine_id}`} prefetch={false} className="underline">
            See the machine
          </Link>
        )}
      </Notice>
    );
  }
  if (r.state !== 'open') return <Notice tone="busy">{closed[r.state]}</Notice>;
  return (
    <>
      <Card>
        <p className="mb-2">A machine is asking to join the fleet as yours. Continue only if you are setting it up now and it shows this code:</p>
        <p className="my-4 text-center font-mono text-3xl font-bold tracking-widest text-strong">{r.code}</p>
        <p className="mb-3 text-sm text-muted">Details reported by the machine:</p>
        {seen}
      </Card>
      <Card title="Claim the machine">
        <form
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault();
            decide.mutate(true);
          }}
        >
          <div>
            <label htmlFor="label" className="mb-1 block font-medium text-strong">
              Name
            </label>
            <input id="label" value={label} onChange={(e) => setLabel(e.target.value)} maxLength={80} className="field sm:max-w-md" />
          </div>
          <p className="text-sm">
            Staff choose which release the machine runs. You can pause it on the machine or revoke it here at any time.
          </p>
          <p className="text-sm">
            The machine sends this service an audit trail and the logs of its software. It does not send job output. You can turn off log sending on
            the machine.
          </p>
          <SignedElsewhere />
          {session && !session.may_enroll && (
            <>
              <Notice tone="busy">
                {r.sponsors.length > 0
                  ? 'You are not in a group that may add machines, so staff, or a team or institution you belong to, must approve this one.'
                  : 'You are not in a group that may add machines, so staff must approve this one.'}
              </Notice>
              {r.sponsors.length > 0 && <SponsorPicker id="enroll" options={r.sponsors} value={sponsorKey} onChange={setSponsorKey} />}
            </>
          )}
          <ErrorText error={decide.error} />
          <div className="flex flex-wrap gap-2">
            <button type="submit" className="btn btn-primary" disabled={decide.isPending}>
              {session?.may_enroll || sponsor?.approves ? 'Authorize' : sponsor ? `Ask ${sponsor.title} to approve` : 'Ask staff to approve'}
            </button>
            <button type="button" className="btn" disabled={decide.isPending} onClick={() => decide.mutate(false)}>
              This is not my machine
            </button>
          </div>
        </form>
      </Card>
    </>
  );
}
