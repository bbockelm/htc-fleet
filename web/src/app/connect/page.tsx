'use client';

import { useMutation, useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useSearchParams } from 'next/navigation';
import { Ago, Card, ErrorText, Loaded, Notice, Page } from '@/components/ui';
import { api, type AppLogin } from '@/lib/api';
import { lasting } from '@/lib/format';
import { useSession } from '@/lib/hooks';
import { leave } from './leave';

// refusals are what the page says for each error code fleetd sends.
const refusals: Record<string, string> = {
  unavailable: 'The service could not check the request. Try again from the app in a few minutes.',
  pkce: 'The app did not ask in a way this service accepts. Update the app, or use another.',
  app: "The app's description could not be read or used. Connect again from the app.",
  request: "The request did not match the app's description. Connect again from the app.",
};

// refusal is the message for an error code; an unknown code gets a general one.
function refusal(code: string): string {
  return Object.hasOwn(refusals, code) ? refusals[code] : 'Connect again from the app.';
}

// An app, such as Claude, asks to read machines as the person.
export default function ConnectApp() {
  const params = useSearchParams();
  const request = params.get('request') ?? '';
  const error = params.get('error') ?? '';
  const login = useQuery({ queryKey: ['app-login', request], queryFn: () => api.appLogin(request), enabled: request !== '', staleTime: Infinity, retry: false });
  return (
    <Page title="Connect an app">
      {error !== '' ? (
        <Notice tone="bad" title="The app's request was refused">
          {refusal(error)}
        </Notice>
      ) : request === '' ? (
        <p>The link has no request. Connect again from the app.</p>
      ) : (
        <Loaded query={login}>{(l) => <Request request={request} login={l} />}</Loaded>
      )}
    </Page>
  );
}

function Request({ request, login: l }: { request: string; login: AppLogin }) {
  const session = useSession().data;
  const decide = useMutation({
    mutationFn: (accept: boolean) => api.decideAppLogin(request, accept),
    onSuccess: (r) => {
      if (r.redirect) leave.to(r.redirect);
    },
  });
  if (decide.data) {
    return (
      <Notice tone={decide.data.state === 'approved' ? 'good' : 'busy'}>
        {decide.data.state === 'approved' ? `${l.name} can read machines as you. Going back to it…` : `You refused ${l.name}.`}
      </Notice>
    );
  }
  return (
    <Card>
      <p className="mb-2">
        <strong>{l.name}</strong> is asking to read machines as you{session?.name ? `, ${session.name}` : ''}. Continue only if you connected it
        yourself just now.
      </p>
      <ul className="mb-4 list-disc space-y-1 pl-5 text-sm">
        <li>
          The app is described at <code className="wrap-anywhere">{l.client_id}</code>, on <strong>{l.client_host}</strong>.
        </li>
        <li>
          After you answer, your browser goes back to <strong>{l.redirect_host}</strong>.
        </li>
        <li>
          It can see {l.staff ? 'every machine in the fleet, as staff do' : 'your machines'}: their state, what they report, their history and their
          logs.
        </li>
        <li>It cannot change anything.</li>
        <li>
          Its access ends after {lasting(l.idle_seconds)} without use, {lasting(l.lifetime_seconds)} after you allow it, or when you remove it from{' '}
          <Link href="/apps" prefetch={false} className="link">
            Connected apps
          </Link>
          . Signing out here does not end it.
        </li>
        <li>
          The request came from {l.source_ip}, <Ago at={l.created_at} />.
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
