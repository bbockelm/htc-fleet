'use client';

import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import { api, type Machine } from '@/lib/api';
import { useChange } from '@/lib/hooks';
import { ErrorText, Loaded, Notice } from './ui';

// ProfileForm shows what another profile would change before it is chosen.
export function ProfileForm({ machine }: { machine: Machine }) {
  const [choice, setChoice] = useState(machine.profile);
  const preview = useQuery({
    queryKey: ['profile', machine.id, choice],
    queryFn: () => api.previewProfile(machine.id, choice),
    enabled: choice !== machine.profile,
  });
  const change = useChange((a: { profile: string; remove: string[] }) => api.setProfile(machine.id, a.profile, a.remove));
  return (
    <div className="space-y-3">
      <label htmlFor="profile" className="block font-medium text-strong">
        Profile
      </label>
      <select id="profile" className="field sm:max-w-md" value={choice} disabled={change.isPending} onChange={(e) => setChoice(e.target.value)}>
        <option value="">none: run nothing</option>
        {[...new Set([...(machine.profiles ?? []), machine.profile])].filter(Boolean).map((p) => (
          <option key={p}>{p}</option>
        ))}
      </select>
      {choice === machine.profile ? (
        machine.profile_description && <p className="text-sm text-muted">{machine.profile_description}</p>
      ) : (
        <Loaded query={preview}>
          {(p) => (
            <div className="space-y-3 text-sm">
              {p.description && <p className="text-muted">{p.description}</p>}
              <p>{p.from === p.to ? `It goes on running ${p.to}.` : `It would run ${p.to} instead of ${p.from}.`}</p>
              {p.values.length > 0 && (
                <ul className="list-disc space-y-1 pl-5">
                  {p.values.map((v) => (
                    <li key={v.name} className="break-words">
                      <code>{v.name}</code>: {v.from ?? 'none'} becomes {v.to ?? 'none'}
                    </li>
                  ))}
                </ul>
              )}
              {p.waiting.length > 0 && (
                <Notice tone="busy" title="It would keep its present configuration until these have a value:">
                  <p>{p.waiting.map((w) => w.variable).join(', ')}</p>
                </Notice>
              )}
              {p.unused.length > 0 && (
                <Notice tone="busy">The owner set {p.unused.join(', ')}, which this profile does not leave to owners. Those values would have no effect.</Notice>
              )}
              {p.problems.length > 0 && (
                <Notice tone="bad" title="These values of the machine do not fit, and would be removed:">
                  <ul className="list-disc pl-5">
                    {p.problems.map((b) => (
                      <li key={b.variable}>
                        {b.variable}: {b.reason}
                      </li>
                    ))}
                  </ul>
                </Notice>
              )}
              <ErrorText error={change.error} />
              <div className="flex flex-wrap gap-2">
                <button
                  type="button"
                  className="btn btn-primary"
                  disabled={change.isPending}
                  onClick={() => change.mutate({ profile: choice, remove: p.problems.map((b) => b.variable) })}
                >
                  {p.problems.length > 0 ? 'Remove them and change the profile' : 'Change the profile'}
                </button>
                <button type="button" className="btn" onClick={() => setChoice(machine.profile)}>
                  Cancel
                </button>
              </div>
            </div>
          )}
        </Loaded>
      )}
    </div>
  );
}
