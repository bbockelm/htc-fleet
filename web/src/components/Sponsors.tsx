'use client';

import { useState } from 'react';
import { api, type Machine, type Sponsor, type SponsorOption } from '@/lib/api';
import { useChange } from '@/lib/hooks';
import { ConfirmDialog } from './ConfirmDialog';
import { ErrorText, Section } from './ui';

// sponsorKey names a sponsor in a form; '' is staff.
export const sponsorKey = (s: { kind: string; id: string } | null) => (s ? `${s.kind}/${s.id}` : '');

export function sponsorOf(options: SponsorOption[], key: string): SponsorOption | null {
  return options.find((o) => sponsorKey(o) === key) ?? null;
}

// sponsorName is a sponsor as a sentence names it.
export const sponsorName = (s: Sponsor) => (s.kind === 'team' ? `the team ${s.title}` : `the institution ${s.title}`);

// SponsorPicker chooses who approves a machine: staff, or a team or
// institution of the owner's.
export function SponsorPicker({ id, options, value, onChange }: { id: string; options: SponsorOption[]; value: string; onChange: (key: string) => void }) {
  return (
    <fieldset className="space-y-2">
      <legend className="mb-1 font-medium text-strong">Who approves it</legend>
      <label className="flex items-start gap-3 rounded-sm border border-line p-2">
        <input type="radio" name={`${id}-sponsor`} className="mt-1" checked={value === ''} onChange={() => onChange('')} />
        <span>Staff</span>
      </label>
      {options.map((o) => (
        <label key={sponsorKey(o)} className="flex items-start gap-3 rounded-sm border border-line p-2">
          <input type="radio" name={`${id}-sponsor`} className="mt-1" checked={value === sponsorKey(o)} onChange={() => onChange(sponsorKey(o))} />
          <span>
            <span className="block text-strong">{o.title}</span>
            <span className="block text-sm text-muted">
              {o.kind === 'team' ? (o.institution ? `Team in ${o.institution.title}` : 'Team') : 'Institution'}
              {o.approves && ' · you approve for it'}
            </span>
          </span>
        </label>
      ))}
      <p className="text-sm text-muted">A machine that a team or institution approves stays in that team. Only staff can move it out.</p>
    </fieldset>
  );
}

// MachineSponsors shows who vouches for a machine. While it waits, its owner
// may ask another; once it has joined, staff and its owner may unenroll it.
export function MachineSponsors({ machine: m, own }: { machine: Machine; own: boolean }) {
  const awaiting = m.state.key === 'awaiting';
  if (m.state.key === 'revoked') return null;
  if (awaiting && !own && !m.asked) return null;
  if (!awaiting && m.sponsors.length === 0 && !own && !m.staff) return null;
  return (
    <Section title="Approval" hint={awaiting ? (m.asked ? m.asked.title : 'staff') : m.sponsors.map((s) => s.title).join(', ') || undefined}>
      {awaiting ? <Ask machine={m} own={own} /> : <Approved machine={m} />}
    </Section>
  );
}

function Ask({ machine: m, own }: { machine: Machine; own: boolean }) {
  const [key, setKey] = useState(sponsorKey(m.asked));
  const ask = useChange(() => api.askSponsor(m.id, sponsorOf(m.sponsor_options, key)));
  return (
    <div className="space-y-3">
      <p className="text-sm">{m.asked ? `Waiting for ${sponsorName(m.asked)} to approve it.` : 'Waiting for staff to approve it.'}</p>
      {own && m.sponsor_options.length > 0 && (
        <form
          className="space-y-3"
          onSubmit={(e) => {
            e.preventDefault();
            ask.mutate(undefined);
          }}
        >
          <SponsorPicker id={`ask-${m.id}`} options={m.sponsor_options} value={key} onChange={setKey} />
          <ErrorText error={ask.error} />
          <button type="submit" className="btn" disabled={ask.isPending || key === sponsorKey(m.asked)}>
            {sponsorOf(m.sponsor_options, key)?.approves ? 'Approve' : 'Ask'}
          </button>
        </form>
      )}
    </div>
  );
}

function Approved({ machine: m }: { machine: Machine }) {
  const [asking, setAsking] = useState(false);
  const unenroll = useChange(() => api.unenroll(m.id), () => setAsking(false));
  return (
    <div className="space-y-3">
      {m.sponsors.length > 0 ? (
        <p className="text-sm">Approved for {m.sponsors.map(sponsorName).join(' and ')}.</p>
      ) : (
        <p className="text-sm">Approved by staff.</p>
      )}
      <p className="text-sm text-muted">Unenrolling stops the machine and sends it back to wait for approval. It keeps its key.</p>
      <button type="button" className="btn" onClick={() => setAsking(true)}>
        Unenroll
      </button>
      {asking && (
        <ConfirmDialog
          title={`Unenroll ${m.label}?`}
          confirmLabel="Unenroll the machine"
          pending={unenroll.isPending}
          error={unenroll.error}
          onConfirm={() => unenroll.mutate(undefined)}
          onClose={() => setAsking(false)}
        >
          <p>The machine stops running jobs at once. It joins again once staff, or a team or institution of its owner&apos;s, approve it.</p>
        </ConfirmDialog>
      )}
    </div>
  );
}
