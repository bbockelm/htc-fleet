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
        These people may add machines without approval, as the members of the groups that may. A grant takes effect at their next step, without
        signing in again. It does not make anybody staff. Their machines that already wait for staff go on waiting on the{' '}
        <Link href="/approvals" prefetch={false} className="link">
          Approvals
        </Link>{' '}
        page.
      </p>
      <Card title="Let a person add machines">
        <GrantForm />
      </Card>
      <Loaded query={grants}>{(all) => (all.length > 0 ? <GrantList grants={all} /> : <Card>Nobody has a grant.</Card>)}</Loaded>
    </Page>
  );
}
