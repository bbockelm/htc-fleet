'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { MachineList } from '@/components/MachineList';
import { Loaded, Notice, Page } from '@/components/ui';
import { api } from '@/lib/api';
import { count } from '@/lib/format';

export default function Fleet() {
  const machines = useQuery({ queryKey: ['fleet'], queryFn: api.fleet, refetchInterval: (q) => ((q.state.data?.length ?? 0) > 500 ? 30_000 : 10_000) });
  const updates = useQuery({ queryKey: ['updates'], queryFn: api.updates, refetchInterval: 30_000 }).data;
  return (
    <Page title="Fleet">
      {updates?.stopped_at ? (
        <Notice tone="bad" title={`The htc-zygote update to ${updates.version} is stopped.`}>
          <Link href="/configuration#updates" prefetch={false} className="underline">
            See why
          </Link>
        </Notice>
      ) : (
        !!updates?.behind && (
          <Notice tone="busy">
            {count(updates.behind, 'machine')} {updates.behind === 1 ? 'runs' : 'run'} an htc-zygote older than {updates.version}.{' '}
            <Link href="/configuration#updates" prefetch={false} className="underline">
              Update status
            </Link>
          </Notice>
        )
      )}
      <Loaded query={machines}>{(list) => <MachineList machines={list} owners />}</Loaded>
    </Page>
  );
}
