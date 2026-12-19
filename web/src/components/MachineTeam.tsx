'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { api, type MachineTeam } from '@/lib/api';
import { day } from '@/lib/format';
import { useChange } from '@/lib/hooks';
import { ErrorText, Loaded } from './ui';

// MachineTeamChoice says which team a machine counts toward, and lets its
// owner choose another of their teams once every 7 days. Staff may choose at
// any time, among the owner's teams.
export function MachineTeamChoice({ machine, label, staff }: { machine: string; label: string; staff: boolean }) {
  const team = useQuery({ queryKey: ['machine-team', machine], queryFn: () => api.machineTeam(machine) });
  return <Loaded query={team}>{(t) => <Choose key={t.team?.id ?? ''} machine={machine} label={label} staff={staff} info={t} />}</Loaded>;
}

function Choose({ machine, label, staff, info }: { machine: string; label: string; staff: boolean; info: MachineTeam }) {
  const now = info.team?.id ?? '';
  const [team, setTeam] = useState(now);
  const save = useChange(() => api.setMachineTeam(machine, team));
  const waiting = info.next_change !== null && !staff;
  if (info.choices.length === 0 && !now) {
    return (
      <p className="text-sm text-muted">
        {staff ? 'Its owner is in no team.' : 'You are in no team. '}
        {!staff && (
          <Link href="/teams" prefetch={false} className="link">
            Join or create one
          </Link>
        )}
      </p>
    );
  }
  return (
    <form
      className="flex flex-wrap items-end gap-3"
      onSubmit={(e) => {
        e.preventDefault();
        save.mutate(undefined);
      }}
    >
      <div>
        <label htmlFor={`team-${machine}`} className="sr-only">
          Team that {label} counts toward
        </label>
        <select id={`team-${machine}`} className="field max-w-60" value={team} disabled={waiting || save.isPending} onChange={(e) => setTeam(e.target.value)}>
          <option value="">No team</option>
          {info.choices.map((c) => (
            <option key={c.id} value={c.id}>
              {c.title}
              {c.visible ? '' : ' (not yet visible)'}
            </option>
          ))}
        </select>
      </div>
      {!waiting && (
        <button type="submit" className="btn" disabled={team === now || save.isPending}>
          Save <span className="sr-only">the team of {label}</span>
        </button>
      )}
      {info.next_change && (
        <p className="w-full text-sm text-muted">
          {info.since && `Since ${day(info.since)}. `}
          It can change again from {day(info.next_change)}
          {staff && ', or now by staff'}.
        </p>
      )}
      <ErrorText error={save.error} />
    </form>
  );
}
