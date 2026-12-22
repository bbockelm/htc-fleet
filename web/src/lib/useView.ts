'use client';

import { useSearchParams } from 'next/navigation';
import { useCallback, useMemo, useState } from 'react';
import type { View } from './table';

// useView keeps how a table is sorted and filtered in the page's address, so
// that it can be shared and survives a reload. A page with several tables
// gives each a prefix.
export function useView(prefix = ''): View {
  const params = useSearchParams();
  const name = useCallback((key: string) => (prefix ? `${prefix}-${key}` : key), [prefix]);
  return useMemo(
    () => ({
      get: (key) => params.get(name(key)) ?? '',
      set: (changes) => {
        // The address as it is now, in case another table changed it just before.
        const next = new URLSearchParams(window.location.search);
        for (const [key, value] of Object.entries({ page: '', ...changes })) {
          if (value) next.set(name(key), value);
          else next.delete(name(key));
        }
        const query = next.toString();
        window.history.replaceState(null, '', window.location.pathname + (query && '?' + query) + window.location.hash);
      },
    }),
    [params, name],
  );
}

// useLocalView keeps how a table is sorted and filtered in the page itself,
// for a table on a page whose address is not its own.
export function useLocalView(): View {
  const [state, setState] = useState<Record<string, string>>({});
  return useMemo(
    () => ({
      get: (key) => state[key] ?? '',
      set: (changes) => setState((old) => ({ ...old, page: '', ...changes })),
    }),
    [state],
  );
}
