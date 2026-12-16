'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { MachineList } from '@/components/MachineList';
import { Card, Loaded, Page } from '@/components/ui';
import { api } from '@/lib/api';

export default function MyMachines() {
  const machines = useQuery({ queryKey: ['machines'], queryFn: api.myMachines, refetchInterval: 10_000 });
  const add = (
    <Link href="/add" prefetch={false} className="btn btn-primary">
      Add a machine
    </Link>
  );
  return (
    <Page title="My machines" actions={machines.data?.length ? add : undefined}>
      <Loaded query={machines}>
        {(list) =>
          list.length > 0 ? (
            <MachineList machines={list} />
          ) : (
            <Card>
              <p className="mb-4">You have no machines here yet.</p>
              {add}
            </Card>
          )
        }
      </Loaded>
    </Page>
  );
}
