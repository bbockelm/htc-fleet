import { Notice } from './ui';

// ConfigNotes lists what is wrong in a commit that does not refuse it, such
// as a release that cannot be sent to machines.
export function ConfigNotes({ notes }: { notes: string[] }) {
  return (
    <Notice tone="busy" title="Warnings about the configuration">
      <ul className="mt-2 list-disc space-y-1 pl-5">
        {notes.map((n) => (
          <li key={n} className="break-words">
            {n}
          </li>
        ))}
      </ul>
    </Notice>
  );
}
