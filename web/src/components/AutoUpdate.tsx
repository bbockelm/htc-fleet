'use client';

import { ErrorText } from '@/components/ui';
import { api, type Machine } from '@/lib/api';
import { dateTime } from '@/lib/format';
import { useChange } from '@/lib/hooks';

// AutoUpdate lets the owner of a machine, or staff, have it install new
// versions of htc-zygote itself: a Mac, or a Linux machine whose htc-zygote
// came from a package.
export function AutoUpdate({ machine: m }: { machine: Machine }) {
  const change = useChange((on: boolean) => api.setAutoUpdate(m.id, on));
  const a = m.auto_update;
  if (!a) return null;
  let about = 'Off. Install each new version by hand.';
  if (a.blocked) about = 'This machine’s own settings keep it from updating itself, whatever is chosen here.';
  else if (a.local) about = 'This machine’s own settings have it install each new version itself, whatever is chosen here.';
  else if (a.on) about = 'The machine installs each new version itself.';
  return (
    <div className="mt-4 space-y-2 border-t border-line pt-4 text-sm">
      <label className="flex min-h-8 items-center gap-2 font-medium text-strong">
        <input type="checkbox" className="size-4" checked={a.on} disabled={change.isPending} onChange={(e) => change.mutate(e.target.checked)} />
        Update automatically
      </label>
      <p className="text-muted">{about}</p>
      {m.agent.last && (
        <p>
          Last updated itself to {m.agent.last.version} on {dateTime(m.agent.last.time)}.
        </p>
      )}
      <ErrorText error={change.error} />
    </div>
  );
}
