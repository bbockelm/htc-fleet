'use client';

import { useQuery } from '@tanstack/react-query';
import { MachineFactsList } from '@/components/MachineFactsList';
import { Ago, Card, ErrorText, Loaded, Page } from '@/components/ui';
import { api, type Approval } from '@/lib/api';
import { useChange } from '@/lib/hooks';

export default function Approvals() {
  const waiting = useQuery({ queryKey: ['approvals'], queryFn: api.approvals, refetchInterval: 10_000 });
  return (
    <Page title="Approvals">
      <p>These machines were added by people who are in no group that may add machines.</p>
      <Loaded query={waiting}>{(list) => (list.length > 0 ? list.map((a) => <Waiting key={a.id} approval={a} />) : <Card>No machine is waiting.</Card>)}</Loaded>
    </Page>
  );
}

function Waiting({ approval: a }: { approval: Approval }) {
  const decide = useChange((approve: boolean) => api.decideApproval(a.id, approve));
  return (
    <Card title={a.label}>
      <MachineFactsList
        machine={a.machine}
        more={[
          ['Added by', a.owner === a.principal ? a.owner : `${a.owner} (${a.principal})`],
          ['Network address', a.source_ip],
          ['Added', <Ago key="at" at={a.created_at} />],
        ]}
      />
      <ErrorText error={decide.error} />
      <div className="mt-4 flex flex-wrap gap-2">
        <button type="button" className="btn btn-primary" disabled={decide.isPending} onClick={() => decide.mutate(true)}>
          Approve
        </button>
        <button type="button" className="btn" disabled={decide.isPending} onClick={() => decide.mutate(false)}>
          Turn down
        </button>
      </div>
    </Card>
  );
}
