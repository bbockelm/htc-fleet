import { Badge } from '@/components/ui';
import type { ComponentStatus, RenderedComponent } from '@/lib/api';
import { count, shortImage } from '@/lib/format';

// ComponentStatuses lists how each component of the release runs: a container
// with its image, or a process with its program.
export function ComponentStatuses({ components }: { components: ComponentStatus[] }) {
  if (components.length === 0) return null;
  return (
    <ul className="mt-4 divide-y divide-line border-t border-line text-sm">
      {components.map((c) => (
        <li key={c.name} className="py-2">
          <span className="mr-2 font-medium">{c.name}</span>
          <Badge tone={c.state === 'running' ? 'good' : c.state === 'failed' ? 'bad' : 'idle'}>{c.state}</Badge>
          <span className="ml-2 break-all text-muted">{c.image ? shortImage(c.image) : (c.program ?? '')}</span>
          {c.error && <p className="break-words text-bad">{c.error}</p>}
        </li>
      ))}
    </ul>
  );
}

// running counts what a release runs, as containers and programs.
export function running(components: Pick<RenderedComponent, 'program'>[]): string {
  const programs = components.filter((c) => c.program).length;
  const containers = components.length - programs;
  return [containers > 0 && count(containers, 'container'), programs > 0 && count(programs, 'program')].filter(Boolean).join(', ');
}
