'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { GrantForm, GrantList } from '@/components/Grants';
import { Card, Loaded, Page } from '@/components/ui';
import { api } from '@/lib/api';

export default function Grants() {
  const grants = useQuery({ queryKey: ['grants'], queryFn: api.grants, refetchInterval: 30_000 });
  return (
    <Page title="Grants">
      <p>
        People with a grant can add machines without approval, like members of the groups that may add machines. A grant takes effect at once; they do
        not need to sign in again. It does not make them staff. Machines they added before the grant still wait on the{' '}
        <Link href="/approvals" prefetch={false} className="link">
          Approvals
        </Link>{' '}
        page.
      </p>
      <Card title="Add a grant">
        <GrantForm />
      </Card>
      <Loaded query={grants}>{(all) => (all.length > 0 ? <GrantList grants={all} /> : <Card>No grants yet.</Card>)}</Loaded>
    </Page>
  );
}
