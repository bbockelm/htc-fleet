import type { MachineFacts } from '@/lib/api';
import { memory } from '@/lib/format';
import { Facts } from './ui';

export function MachineFactsList({ machine: m, more = [] }: { machine: MachineFacts; more?: [string, React.ReactNode][] }) {
  return (
    <Facts
      rows={[
        ['Host name', m.hostname],
        ['Model', m.product],
        ['Windows', m.host === 'wsl' && `build ${m.windows_build || 'unknown'}, with ${m.os || 'Linux'} in WSL`],
        ['System', m.host !== 'wsl' && m.os],
        ['Processor', [m.cpus > 0 && `${m.cpus} CPUs`, m.arch].filter(Boolean).join(', ')],
        ['Memory', m.memory_mb > 0 && memory(m.memory_mb)],
        ['GPU', m.gpu],
        ...more,
      ].map(([k, v]) => [k, v || ''] as [string, React.ReactNode])}
    />
  );
}
