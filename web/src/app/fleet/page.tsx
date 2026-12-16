'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useState } from 'react';
import { MachineList } from '@/components/MachineList';
import { Loaded, Notice, Page, stateName } from '@/components/ui';
import { api } from '@/lib/api';
import { matches } from '@/lib/filter';
import { count } from '@/lib/format';

export default function Fleet() {
  const machines = useQuery({ queryKey: ['fleet'], queryFn: api.fleet, refetchInterval: 10_000 });
  const updates = useQuery({ queryKey: ['updates'], queryFn: api.updates, refetchInterval: 30_000 }).data;
  const [text, setText] = useState('');
  const [state, setState] = useState('');
  return (
    <Page title="Fleet">
      {updates?.stopped_at ? (
        <Notice tone="bad" title={`The update of htc-zygote to ${updates.version} is stopped.`}>
          <Link href="/configuration#updates" prefetch={false} className="underline">
            See why
          </Link>
        </Notice>
      ) : (
        !!updates?.behind && (
          <Notice tone="busy">
            {count(updates.behind, 'machine')} {updates.behind === 1 ? 'has' : 'have'} an older htc-zygote than {updates.version}.{' '}
            <Link href="/configuration#updates" prefetch={false} className="underline">
              How the update is going
            </Link>
          </Notice>
        )
      )}
      <Loaded query={machines}>
        {(list) => {
          const shown = list.filter((m) => matches(m, text, state));
          const states = [...new Set(list.map((m) => m.state.key))].sort();
          return (
            <>
              <div className="flex flex-wrap gap-3">
                <div className="grow basis-56">
                  <label htmlFor="find" className="mb-1 block text-sm font-medium">
                    Find
                  </label>
                  <input id="find" type="search" value={text} onChange={(e) => setText(e.target.value)} placeholder="Name, owner, profile or release" className="field" />
                </div>
                <div className="grow basis-44 sm:grow-0">
                  <label htmlFor="state" className="mb-1 block text-sm font-medium">
                    State
                  </label>
                  <select id="state" value={state} onChange={(e) => setState(e.target.value)} className="field">
                    <option value="">Any</option>
                    {states.map((s) => (
                      <option key={s} value={s}>
                        {stateName(s)}
                      </option>
                    ))}
                    <option value="older">Older htc-zygote</option>
                    <option value="update-failing">Update failing</option>
                  </select>
                </div>
              </div>
              <p role="status" className="text-sm text-muted">
                {shown.length === list.length ? count(list.length, 'machine') : `${shown.length} of ${count(list.length, 'machine')}`}
              </p>
              {shown.length > 0 && <MachineList machines={shown} owners />}
            </>
          );
        }}
      </Loaded>
    </Page>
  );
}
