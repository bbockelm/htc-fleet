import type { Contact, ListedKey, Outcome, State } from '@/lib/api';
import { MachineFactsList } from './MachineFactsList';

export const outcomes: Record<Outcome, { text: string; tone: State['tone'] }> = {
  ready: { text: 'Joins now', tone: 'good' },
  asked: { text: 'Joins at its next request', tone: 'good' },
  expected: { text: 'Joins when it asks', tone: 'good' },
  look: { text: 'Needs review', tone: 'bad' },
  member: { text: 'Already in the fleet', tone: 'idle' },
  revoked: { text: 'Revoked', tone: 'idle' },
};

// ListedMachine is what a list says about a machine.
export function ListedMachine({ entry: k }: { entry: ListedKey }) {
  const name = k.label || k.hostname;
  return (
    <>
      {name && <p className="text-base font-semibold text-strong wrap-anywhere md:text-sm">{name}</p>}
      {k.hostname && k.hostname !== name && <p className="break-all">{k.hostname}</p>}
      {k.serial && <p>Serial number {k.serial}</p>}
      <p className="font-mono text-xs break-all text-muted" title="Key thumbprint">
        {k.thumbprint}
      </p>
    </>
  );
}

// Said is what a machine says about itself, from where.
export function Said({ contact: c }: { contact: Contact }) {
  return (
    <>
      <p className="break-all">{c.machine.hostname || 'no host name'}</p>
      {c.machine.serial && <p>Serial number {c.machine.serial}</p>}
      <p className="text-muted">from {c.last_from}</p>
      <details className="mt-1">
        <summary className="min-h-8 cursor-pointer text-muted">Details</summary>
        <MachineFactsList machine={c.machine} more={[['First request from', c.first_from], ['Requests', String(c.requests)]]} />
      </details>
    </>
  );
}
