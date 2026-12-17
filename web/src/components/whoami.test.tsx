import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Me } from '@/lib/api';
import { WhoAmI } from './WhoAmI';

// As Next does it: the parameters follow the address when a script changes it.
vi.mock('next/navigation', async () => {
  const { useSyncExternalStore } = await import('react');
  const changed = new Set<() => void>();
  const replace = window.history.replaceState.bind(window.history);
  window.history.replaceState = (...args) => {
    replace(...args);
    changed.forEach((f) => f());
  };
  const subscribe = (f: () => void) => {
    changed.add(f);
    return () => changed.delete(f);
  };
  return { useSearchParams: () => new URLSearchParams(useSyncExternalStore(subscribe, () => window.location.search)) };
});

beforeEach(() => act(() => window.history.replaceState(null, '', '/info')));

const olive: Me = {
  principal: 'https://cilogon.org,http://cilogon.org/serverA/users/1',
  name: 'Olive Owner',
  provider: 'cilogon.org',
  issuer: 'https://cilogon.org',
  identity_claim: 'sub',
  groups_claim: 'groups',
  staff: false,
  may_enroll: true,
  staff_groups: ['CHTC-Staff'],
  enroll_groups: ['members'],
  matched_staff: [],
  matched_enroll: ['members'],
  recorded: true,
  groups: [
    { name: 'lab', staff: false, enroll: false },
    { name: 'members', staff: false, enroll: true },
    { name: 'odd', staff: false, enroll: false, altered: true },
  ],
  claims: ['email', 'groups', 'name', 'sub'],
  signed_in_at: '2026-05-01T08:00:00Z',
  idle_ends_at: '2026-05-01T09:00:00Z',
  ends_at: '2026-05-01T16:00:00Z',
  version: 'v1.2.3',
};

const rows = () =>
  within(screen.getByRole('table', { name: 'Groups the identity provider sent' }))
    .getAllByRole('row')
    .slice(1)
    .map((r) => r.querySelector('td .font-mono')?.textContent);

describe('WhoAmI', () => {
  it('says who and why, and puts the groups that count first', () => {
    render(<WhoAmI me={olive} />);
    expect(screen.getByText(olive.principal)).toBeVisible();
    expect(screen.getByText('cilogon.org')).toHaveAttribute('title', 'https://cilogon.org');
    expect(screen.getByText(/^No\. Staff are the members of “CHTC-Staff”/)).toBeVisible();
    expect(screen.getByText('Yes, as a member of “members”.')).toBeVisible();
    expect(rows()).toEqual(['members', 'lab', 'odd']);
    expect(screen.getByText('Shown changed')).toBeVisible();
    expect(within(screen.getByRole('list', { name: 'Claims' })).getAllByRole('listitem').map((l) => l.firstChild?.textContent)).toEqual(olive.claims);
    expect(screen.queryByText(/sent no “groups” claim/)).toBeNull();
    expect(screen.getByText('v1.2.3')).toBeVisible();
  });
  it('filters and sorts the groups', () => {
    render(<WhoAmI me={olive} />);
    fireEvent.change(screen.getByLabelText('Counts for'), { target: { value: 'Nothing' } });
    expect(rows()).toEqual(['lab', 'odd']);
    expect(window.location.search).toBe('?counts=Nothing');
    fireEvent.click(screen.getByRole('button', { name: 'Group' }));
    fireEvent.click(screen.getByRole('button', { name: 'Group' }));
    expect(rows()).toEqual(['odd', 'lab']);
  });
  it('says when the groups come under another name', () => {
    const otto: Me = { ...olive, may_enroll: false, matched_enroll: [], groups: [], claims: ['isMemberOf', 'name', 'sub'] };
    render(<WhoAmI me={otto} />);
    expect(screen.getByText('The identity provider sent no “groups” claim.')).toBeVisible();
    expect(screen.getByText(/^No\. The members of “members” may/)).toBeVisible();
    expect(screen.getByText(/It sent no groups in the claim/)).toBeVisible();
    expect(screen.queryByRole('table')).toBeNull();
  });
  it('names the staff groups that count', () => {
    render(<WhoAmI me={{ ...olive, staff: true, matched_staff: ['CHTC-Staff'], groups: [{ name: 'CHTC-Staff', staff: true, enroll: false }] }} />);
    expect(screen.getByText('Yes, as a member of “CHTC-Staff”.')).toBeVisible();
    expect(screen.getByText('Yes, as staff.')).toBeVisible();
    expect(within(screen.getByRole('table')).getByText('Staff')).toBeVisible();
  });
  it('names who granted the right to add machines', () => {
    render(
      <WhoAmI
        me={{
          ...olive,
          matched_enroll: [],
          groups: [],
          grant: { by: { name: 'Stan Staff' }, created_at: '2026-05-01T08:00:00Z', expires_at: null },
        }}
      />,
    );
    expect(screen.getByText(/^Yes, granted by Stan Staff on /)).toBeVisible();
  });
  it('says when the session is older than the record', () => {
    render(<WhoAmI me={{ ...olive, recorded: false, groups: [], claims: [] }} />);
    expect(screen.getAllByText(/began before the service kept this/)).toHaveLength(2);
    expect(screen.queryByText(/sent no “groups” claim/)).toBeNull();
  });
});
