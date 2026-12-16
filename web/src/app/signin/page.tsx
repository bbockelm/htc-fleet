'use client';

import Link from 'next/link';
import { Page } from '@/components/ui';

// The sign-in itself is shown by AppShell. This is for somebody who already
// has signed in.
export default function SignedIn() {
  return (
    <Page title="You are signed in">
      <Link href="/" prefetch={false} className="link">
        Go to your machines
      </Link>
    </Page>
  );
}
