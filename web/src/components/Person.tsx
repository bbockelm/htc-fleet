'use client';

import { useState } from 'react';
import type { Person } from '@/lib/api';
import { personText, shortPrincipal } from '@/lib/format';

// PersonName shows somebody by name, with their address and
// eduPersonPrincipalName, and the end of the principal that identifies them.
// That copies the whole principal, which it shows on hover. Somebody whose
// names are no longer kept is shown by that alone.
export function PersonName({ person, fallback = '' }: { person?: Person; fallback?: string }) {
  if (!person) return <>{fallback}</>;
  const labels = [person.email, person.eppn !== person.email ? person.eppn : ''].filter(Boolean);
  const name = person.name || fallback || (person.principal ? '' : 'somebody');
  return (
    <span className="inline-flex max-w-full flex-col">
      {name && <span className="wrap-anywhere">{name}</span>}
      {labels.length > 0 && <span className="text-xs break-all text-muted">{labels.join(' · ')}</span>}
      {person.principal && <Principal principal={person.principal} />}
    </span>
  );
}

function Principal({ principal }: { principal: string }) {
  const [copied, setCopied] = useState(false);
  return (
    <button
      type="button"
      title={`${principal} (click to copy)`}
      className="self-start font-mono text-xs break-all text-muted underline decoration-dotted hover:text-strong"
      onClick={async () => {
        try {
          await navigator.clipboard.writeText(principal);
          setCopied(true);
          setTimeout(() => setCopied(false), 2000);
        } catch {
          // The title still shows it.
        }
      }}
    >
      {copied ? 'copied' : `id ${shortPrincipal(principal)}`}
    </button>
  );
}

// personKey is what tells people apart in a filter: the principal, if it is
// shown.
export const personKey = (p: Person | undefined, fallback: string) => p?.principal || p?.name || fallback;

// personNames names the keys of personKey, for the choices of a filter.
export function personNames<T>(rows: T[], get: (row: T) => [Person | undefined, string]): (key: string) => string {
  const names = new Map<string, string>();
  for (const r of rows) {
    const [p, fallback] = get(r);
    names.set(personKey(p, fallback), p ? personText(p, fallback) : fallback);
  }
  return (key) => names.get(key) ?? key;
}

// personWords are what a search finds somebody by.
export const personWords = (p: Person | undefined) => [p?.name, p?.email, p?.eppn, p?.principal];
