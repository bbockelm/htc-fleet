'use client';

import { Steps } from '@/components/CopyLine';
import { Notice, StaffOnly } from '@/components/ui';
import type { Machine } from '@/lib/api';
import { useSession } from '@/lib/hooks';
import { upgradeOf } from '@/lib/install';

// AgentUpgrade says how to bring a machine's htc-zygote to the version that the
// service has, when a package keeps it from updating itself.
export function AgentUpgrade({ machine: m }: { machine: Machine }) {
  const session = useSession().data;
  const up = session ? upgradeOf(m.agent, m.machine, session) : null;
  if (!up) return null;
  if (up.ways.length === 0) {
    return <p className="mt-4 text-sm text-muted">This service has no package of htc-zygote {up.version} for this machine yet.</p>;
  }
  return (
    <div className="mt-4 space-y-3 border-t border-line pt-4 text-sm">
      <p className="font-medium text-strong">To update htc-zygote to {up.version}:</p>
      {up.unsigned && (
        <Notice tone="busy" title="Unsigned, for testing">
          <p className="mt-1 flex flex-wrap items-center gap-2">
            Install it only on Macs that you test with. <StaffOnly />
          </p>
        </Notice>
      )}
      {up.ways.map((w) => (
        <div key={w.label ?? ''} className="space-y-2">
          {w.label && <p>{w.label}</p>}
          <Steps steps={w.steps} />
        </div>
      ))}
    </div>
  );
}
