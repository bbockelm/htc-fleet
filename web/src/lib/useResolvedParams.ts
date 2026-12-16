'use client';

import { useParams, usePathname } from 'next/navigation';

/**
 * The parameters of a dynamic route. In the static export there is one page
 * per route, made for the placeholder `_`, and a direct load of a deep link
 * sees the placeholder from useParams. The real value is in the address.
 */
export function useResolvedParams<T extends Record<string, string>>(pattern: string): T {
  const params = useParams();
  const path = (usePathname() ?? '').split('/').filter(Boolean);
  const resolved: Record<string, string> = {};
  pattern
    .split('/')
    .filter(Boolean)
    .forEach((part, i) => {
      const name = part.match(/^\[(.+)\]$/)?.[1];
      if (!name) return;
      const given = params?.[name];
      resolved[name] = typeof given === 'string' && given !== '_' ? given : (path[i] ?? '');
    });
  return resolved as T;
}
