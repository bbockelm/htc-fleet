'use client';

import { useQuery } from '@tanstack/react-query';
import { useSearchParams } from 'next/navigation';
import { Ago, Card, ErrorText, Loaded, Notice, Page } from '@/components/ui';
import { api, type ToolLogin } from '@/lib/api';
import { useChange, useSession } from '@/lib/hooks';

// A command-line tool (htc-fleetd login) asks to read machines as the person.
// Machines are authorized at /authorize; neither page finds the other's codes.
export default function ApproveTool() {
  const code = useSearchParams().get('user_code') ?? '';
  const request = useQuery({ queryKey: ['tool-login', code], queryFn: () => api.toolLogin(code), enabled: code !== '', staleTime: Infinity });
  return (
    <Page title="Allow a command-line tool">
      {code === '' ? <p>The link has no code. Open the link that the tool shows.</p> : <Loaded query={request}>{(l) => <Request key={l.code} request={l} />}</Loaded>}
    </Page>
  );
}

const closed: Record<string, string> = {
  expired: 'This code has expired. Run htc-fleetd login again to get a new one.',
  refused: 'You refused this tool. Run htc-fleetd login again if that was a mistake.',
  approved: 'This tool can read machines as you. You can close this page.',
};

function Request({ request: r }: { request: ToolLogin }) {
  const session = useSession().data;
  const decide = useChange((accept: boolean) => api.decideToolLogin(r.code, accept));
  const state = decide.data?.state ?? r.state;
  if (state !== 'open') return <Notice tone={state === 'approved' ? 'good' : 'busy'}>{closed[state]}</Notice>;
  return (
    <Card>
      <p className="mb-2">
        A command-line tool is asking to read machines as you{session?.name ? `, ${session.name}` : ''}. Continue only if you ran{' '}
        <code>htc-fleetd login</code> yourself just now and it shows this code:
      </p>
      <p className="my-4 text-center font-mono text-3xl font-bold tracking-widest text-strong">{r.code}</p>
      <ul className="mb-4 list-disc space-y-1 pl-5 text-sm">
        <li>
          It can see {r.staff ? 'every machine in the fleet, as staff do' : 'your machines'}: their state, what they report, their history and their
          logs.
        </li>
        <li>It cannot change anything.</li>
        <li>Its access ends after an hour, or when you sign out here.</li>
        <li>
          It asked from {r.source_ip}
          {r.same_ip ? ', the same network address as yours' : ''}, <Ago at={r.created_at} />.
        </li>
      </ul>
      <ErrorText error={decide.error} />
      <div className="flex flex-wrap gap-2">
        <button type="button" className="btn btn-primary" disabled={decide.isPending} onClick={() => decide.mutate(true)}>
          Allow it to read as me
        </button>
        <button type="button" className="btn" disabled={decide.isPending} onClick={() => decide.mutate(false)}>
          I did not start this
        </button>
      </div>
    </Card>
  );
}
