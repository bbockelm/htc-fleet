'use client';

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useState } from 'react';
import { api } from './api';

export function useSession() {
  return useQuery({ queryKey: ['session'], queryFn: api.session, refetchInterval: 60_000 });
}

// useChange makes a change and then reads everything on the page again.
export function useChange<A, R>(change: (arg: A) => Promise<R>, done?: (result: R) => void) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: change,
    onSuccess: async (result) => {
      await client.invalidateQueries();
      done?.(result);
    },
  });
}

// useNow is the time, kept current to half a minute.
export function useNow(): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 30_000);
    return () => clearInterval(t);
  }, []);
  return now;
}
