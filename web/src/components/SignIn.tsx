'use client';

import type { Session } from '@/lib/api';
import { Notice } from './ui';

const reasons: Record<string, string> = {
  busy: 'There were too many sign-ins from your network. Wait a minute and try again.',
  unavailable: 'Signing in does not work at the moment. Try again later.',
  expired: 'That took too long, or was started in another browser. Try again.',
  refused: 'The sign-in was not accepted. Try again, or ask the people who run this service.',
  cancelled: 'You cancelled the sign-in.',
};

export function SignIn({ session, returnTo, reason }: { session: Session; returnTo: string; reason?: string | null }) {
  return (
    <main className="mx-auto flex min-h-screen max-w-md flex-col justify-center gap-5 p-6">
      <title>Sign in - Fleet</title>
      <h1 className="text-3xl font-semibold text-strong">Fleet</h1>
      <p>Add your machine to the fleet, see what it runs, and change its settings.</p>
      {reason && reasons[reason] && <Notice tone="busy">{reasons[reason]}</Notice>}
      <a href={'/login?return_to=' + encodeURIComponent(returnTo)} className="btn btn-primary text-base">
        Sign in
      </a>
      <p className="text-sm text-muted">You sign in at {session.provider}. This service has no passwords.</p>
      <p className="text-xs text-muted">Version {session.version}</p>
    </main>
  );
}
