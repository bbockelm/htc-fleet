'use client';

import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import { api, type Machine } from '@/lib/api';
import { useChange } from '@/lib/hooks';
import { ErrorText, Loaded, Notice, StaffOnly } from './ui';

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
      <div className="flex flex-wrap items-center gap-3">
        <label htmlFor="profile" className="font-medium text-strong">
          Profile
        </label>
        <StaffOnly />
      </div>
      <select id="profile" className="field sm:max-w-md" value={choice} disabled={change.isPending} onChange={(e) => setChoice(e.target.value)}>
        <option value="">None (runs nothing)</option>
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
              <p>{p.from === p.to ? `It keeps running ${p.to}.` : `It would switch from ${p.from} to ${p.to}.`}</p>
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
                <Notice tone="busy" title="It keeps its current configuration until these have values:">
                  <p>{p.waiting.map((w) => w.variable).join(', ')}</p>
                </Notice>
              )}
              {p.held && (
                <Notice tone="bad" title="It would keep its current configuration:">
                  <p className="break-words">{p.held}</p>
                </Notice>
              )}
              {p.unused.length > 0 && (
                <Notice tone="busy">The owner set {p.unused.join(', ')}, but this profile does not let owners set them. Those values would be ignored.</Notice>
              )}
              {p.problems.length > 0 && (
                <Notice tone="bad" title="These values do not fit the new profile and will be removed:">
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
