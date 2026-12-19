'use client';

import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import { api, type FoundPerson } from '@/lib/api';
import { PersonName } from './Person';
import { ErrorText } from './ui';

// FindPerson finds a person who signed in, to pick by their principal; the
// name and the labels only help to find them. A new key clears it.
export function FindPerson({ id, picked, onPick }: { id: string; picked: FoundPerson | null; onPick: (p: FoundPerson) => void }) {
  const [text, setText] = useState('');
  const q = text.trim();
  const found = useQuery({
    queryKey: ['people', q],
    queryFn: ({ signal }) => api.people(q, signal),
    enabled: q.length > 0,
    staleTime: 10_000,
  });
  return (
    <>
      <div>
        <label htmlFor={`${id}-find`} className="mb-1 block text-sm font-medium">
          Find a person who has signed in
        </label>
        <input
          id={`${id}-find`}
          type="search"
          className="field"
          maxLength={200}
          autoComplete="off"
          spellCheck={false}
          placeholder="Name, address or identifier"
          value={text}
          onChange={(e) => setText(e.target.value)}
        />
      </div>
      {q && found.data && (
        <fieldset className="space-y-2">
          <legend className="mb-1 text-sm font-medium">Choose a person</legend>
          {found.data.people.length === 0 && <p className="text-sm text-muted">Nobody matches. People must sign in once before they can be found.</p>}
          {found.data.people.map((p) => (
            <label key={p.principal} className="flex items-start gap-3 rounded-sm border border-line p-2">
              <input type="radio" name={`${id}-person`} className="mt-1" checked={picked?.principal === p.principal} onChange={() => onPick(p)} />
              <PersonName person={p} />
            </label>
          ))}
          {found.data.more && <p className="text-sm text-muted">More people match. Type more of the name.</p>}
        </fieldset>
      )}
      <ErrorText error={found.error} />
    </>
  );
}
