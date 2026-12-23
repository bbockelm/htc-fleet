'use client';

import { ErrorText } from '@/components/ui';
import { api, type Machine } from '@/lib/api';
import { useChange } from '@/lib/hooks';

// AgentUpdates is how a machine's htc-zygote is updated. For its owner and
// staff it offers the update to a machine that waits for its turn.
export function AgentUpdates({ machine: m }: { machine: Machine }) {
  const update = useChange(() => api.updateNow(m.id));
  if (!m.may_update_now && !update.error) return <>{m.agent.text}</>;
  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center gap-3">
        <span>{m.agent.text}</span>
        {m.may_update_now && (
          <button type="button" className="btn" disabled={update.isPending} onClick={() => update.mutate(undefined)}>
            Update now
          </button>
        )}
      </div>
      <ErrorText error={update.error} />
    </div>
  );
}
