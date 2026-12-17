'use client';

import { useQuery } from '@tanstack/react-query';
import { Loaded, Page } from '@/components/ui';
import { WhoAmI } from '@/components/WhoAmI';
import { api } from '@/lib/api';

export default function Info() {
  const me = useQuery({ queryKey: ['me'], queryFn: api.me });
  return (
    <Page title="Your sign-in">
      <Loaded query={me}>{(m) => <WhoAmI me={m} />}</Loaded>
    </Page>
  );
}
