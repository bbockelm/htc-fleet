import type { HostSettings as Settings } from '@/lib/api';
import { Facts, Notice } from './ui';

/** Where the machine's own settings come from, and what it allows. */
export function HostSettings({ settings: s }: { settings: Settings }) {
  return (
    <div className="space-y-3">
      {s.allow_lacks && (
        <Notice tone="bad">
          <p className="break-words">{s.allow_lacks}</p>
        </Notice>
      )}
      <Facts rows={s.origins.map((o) => [o.name, o.from])} />
      {s.allow_left_out && <p className="text-sm text-muted">Its allow policy is too large to report.</p>}
      {s.allow && (
        <details className="text-sm">
          <summary className="min-h-8 cursor-pointer font-medium">What it allows</summary>
          <pre className="overflow-x-auto rounded-sm bg-sunk p-3 font-mono text-xs" tabIndex={0}>
            {JSON.stringify(s.allow, null, 2)}
          </pre>
        </details>
      )}
    </div>
  );
}
