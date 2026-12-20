import type { Machine } from '@/lib/api';
import { Notice } from './ui';

/** Problems the machine reported in its last status. */
export function HostProblems({ machine: m }: { machine: Pick<Machine, 'docker_problem' | 'send_problem' | 'isolation_problem' | 'install_problem'> }) {
  if (!m.docker_problem && !m.send_problem && !m.isolation_problem && !m.install_problem) return null;
  return (
    <Notice tone="bad" title="Reported by the machine">
      {m.docker_problem && <p className="break-words">Docker: {m.docker_problem}</p>}
      {m.send_problem && <p className="break-words">Sending audit trail and logs: {m.send_problem}</p>}
      {m.isolation_problem && <p className="break-words">Isolating the release&apos;s networks: {m.isolation_problem}</p>}
      {m.install_problem && <p className="break-words">Installation: {m.install_problem}</p>}
    </Notice>
  );
}
