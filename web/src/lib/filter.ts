import type { MachineSummary } from './api';

// matches reports whether a machine passes the filters.
export function matches(m: MachineSummary, text: string, state: string): boolean {
  if (state === 'older' ? m.agent.current !== false : state === 'update-failing' ? !m.agent.error : state !== '' && m.state.key !== state) return false;
  const all = [m.label, m.hostname, m.owner, m.product, m.profile, m.release, m.running, m.id, m.agent.version].join('\n').toLowerCase();
  return text
    .toLowerCase()
    .split(/\s+/)
    .every((word) => all.includes(word));
}
