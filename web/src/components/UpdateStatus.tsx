'use client';

import Link from 'next/link';
import type { Updates } from '@/lib/api';
import { count, dateTime } from '@/lib/format';
import { ErrorText, Notice } from './ui';

// spread turns Go's way of writing a duration into words.
export function spread(d: string): string {
  const hours = Number(d.match(/(\d+)h/)?.[1] ?? 0);
  const minutes = Number(d.match(/(\d+)m/)?.[1] ?? 0);
  if (hours > 0 && hours % 24 === 0 && minutes === 0) return count(hours / 24, 'day');
  return [hours > 0 && count(hours, 'hour'), minutes > 0 && count(minutes, 'minute')].filter(Boolean).join(' and ') || d;
}

// UpdateStatus says how the update of htc-zygote is going.
export function UpdateStatus({ updates: u, onResume, pending, error }: { updates: Updates; onResume: () => void; pending: boolean; error: Error | null }) {
  if (u.problem) {
    return (
      <Notice tone="busy" title="No update of htc-zygote is offered.">
        <p className="break-words">The reason: {u.problem}.</p>
      </Notice>
    );
  }
  return (
    <div className="space-y-3 text-sm">
      <p>
        The current version is <strong className="break-all">{u.version}</strong>.{' '}
        {u.behind === 0 ? 'No machine is behind.' : `${count(u.behind, 'machine')} of ${u.behind + u.current} ${u.behind === 1 ? 'is' : 'are'} behind.`}
      </p>
      {u.behind > 0 && (u.offered > 0 || u.package > 0 || u.off > 0) && (
        <ul className="list-disc pl-5">
          {u.offered > 0 && <li>{count(u.offered, 'machine')} offered the update</li>}
          {u.package > 0 && <li>{count(u.package, 'machine')} updated by a package manager</li>}
          {u.off > 0 && <li>{count(u.off, 'machine')} with updates turned off by the owner</li>}
        </ul>
      )}
      {!u.offer ? (
        <p>Updates are switched off in the repository, in fleet.json.</p>
      ) : u.stopped_at ? (
        <Notice tone="bad" title="This update is stopped.">
          <p className="mb-2 break-words">
            {u.stopped_reason}. It has not been offered since {dateTime(u.stopped_at)}.
          </p>
          <ErrorText error={error} />
          <button type="button" className="btn" disabled={pending} onClick={onResume}>
            Offer it again
          </button>
        </Notice>
      ) : (
        <p>
          Machines are offered it in turn over {spread(u.spread)}
          {u.only_profiles.length > 0 && `, only those with the profile ${u.only_profiles.join(' or ')}`}. It stops after{' '}
          {count(u.stop_after, 'machine')} could not install it.
        </p>
      )}
      {u.failing.length > 0 && (
        <div>
          <p className="font-medium">Machines that could not update</p>
          <ul className="list-disc pl-5">
            {u.failing.map((f) => (
              <li key={f.id} className="break-words">
                <Link href={`/machines/${f.id}`} prefetch={false} className="link">
                  {f.label}
                </Link>
                : {f.problem}
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  );
}
