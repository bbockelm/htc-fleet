import type { Machine } from '@/lib/api';
import { Notice } from './ui';

/** What the machine said in its last report keeps it from working as it should. */
export function HostProblems({ machine: m }: { machine: Pick<Machine, 'docker_problem' | 'send_problem'> }) {
  if (!m.docker_problem && !m.send_problem) return null;
  return (
    <Notice tone="bad" title="In its last report">
      {m.docker_problem && <p className="break-words">It could not use Docker: {m.docker_problem}</p>}
      {m.send_problem && <p className="break-words">It could not send its audit trail or logs: {m.send_problem}</p>}
    </Notice>
  );
}
