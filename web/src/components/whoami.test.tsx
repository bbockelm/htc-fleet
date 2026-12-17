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
  matched_staff: [],
  matched_enroll: ['members'],
  recorded: true,
  groups: [
    { name: 'lab', staff: false, enroll: false },
    { name: 'members', staff: false, enroll: true },
    { name: 'odd', staff: false, enroll: false, altered: true },
  ],
  claims: ['email', 'groups', 'name', 'sub'],
  id_token: 'read',
  id_token_claims: ['aud', 'exp', 'iss', 'sub'],
  groups_from: 'userinfo',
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
    expect(screen.getByText('No, you are not staff.')).toBeVisible();
    expect(screen.queryByText(/Staff groups:/)).toBeNull();
    expect(screen.getByText('Yes, as a member of “members”.')).toBeVisible();
    expect(rows()).toEqual(['members', 'lab', 'odd']);
    expect(screen.getByText('Shown changed')).toBeVisible();
    const claims = (name: string) => within(screen.getByRole('list', { name })).getAllByRole('listitem').map((l) => l.firstChild?.textContent);
    expect(claims('Claims in the userinfo response')).toEqual(olive.claims);
    expect(claims('Claims in the ID token')).toEqual(olive.id_token_claims);
    expect(screen.getByText(/^They came in the userinfo response\./)).toBeVisible();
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
    const otto: Me = { ...olive, may_enroll: false, matched_enroll: [], groups: [], claims: ['isMemberOf', 'name', 'sub'], groups_from: '', id_token: 'absent' };
    render(<WhoAmI me={otto} />);
    expect(screen.getByText('The identity provider sent no “groups” claim.')).toBeVisible();
    expect(screen.getByText('No. Staff approve the machines you add.')).toBeVisible();
    expect(screen.queryByText(/“members”/)).toBeNull();
    expect(screen.getByText('It sent no claim “groups”.')).toBeVisible();
    expect(screen.getByText('The identity provider sent no ID token.')).toBeVisible();
    expect(screen.queryByRole('table')).toBeNull();
  });
  it('says that the groups came in the ID token', () => {
    render(<WhoAmI me={{ ...olive, claims: ['name', 'sub'], id_token_claims: ['aud', 'groups', 'sub'], groups_from: 'id_token' }} />);
    expect(screen.getByText(/^They came in the ID token, because the userinfo response had none\./)).toBeVisible();
    expect(screen.queryByText(/sent no “groups” claim/)).toBeNull();
    expect(within(screen.getByRole('list', { name: 'Claims in the ID token' })).getAllByRole('listitem').map((l) => l.firstChild?.textContent)).toEqual([
      'aud',
      'groups',
      'sub',
    ]);
  });
  it('says when the ID token was not read', () => {
    render(<WhoAmI me={{ ...olive, id_token: 'refused', id_token_claims: [] }} />);
    expect(screen.getByText(/^The ID token was not for this service/)).toBeVisible();
  });
  it('names the staff groups that count', () => {
    render(
      <WhoAmI
        me={{
          ...olive,
          staff: true,
          matched_staff: ['CHTC-Staff'],
          staff_groups: ['CHTC-Staff'],
          enroll_groups: ['members'],
          groups: [{ name: 'CHTC-Staff', staff: true, enroll: false }],
        }}
      />,
    );
    expect(screen.getByText('Yes, as a member of “CHTC-Staff”.')).toBeVisible();
    expect(screen.getByText(/Staff groups: “CHTC-Staff”\. Groups that may add machines: “members”\./)).toBeVisible();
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
    render(<WhoAmI me={{ ...olive, recorded: false, groups: [], claims: [], id_token: '', id_token_claims: [], groups_from: '' }} />);
    expect(screen.getAllByText(/began before the service kept this/)).toHaveLength(2);
    expect(screen.queryByText(/sent no “groups” claim/)).toBeNull();
  });
});
