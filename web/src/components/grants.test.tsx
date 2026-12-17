import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api, type Grant } from '@/lib/api';
import { fromLocal } from '@/lib/format';
import { GrantForm, GrantList } from './Grants';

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

const show = (ui: React.ReactNode) => render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>{ui}</QueryClientProvider>);
beforeEach(() => act(() => window.history.replaceState(null, '', '/grants')));
afterEach(() => vi.restoreAllMocks());

const person = (n: number, name: string) => ({ principal: `https://cilogon.org,http://cilogon.org/serverA/users/${n}`, name, email: `${name.toLowerCase()}${n}@example.org` });
const stan = person(9, 'Stan');
const grants: Grant[] = [
  { person: person(1, 'Olive'), by: stan, created_at: '2026-05-01T08:00:00Z', expires_at: null, live: true },
  { person: person(2, 'Olive'), by: stan, created_at: '2026-04-01T08:00:00Z', expires_at: '2026-04-02T08:00:00Z', live: false },
  { person: person(3, 'Otto'), by: person(8, 'Sue'), created_at: '2026-03-01T08:00:00Z', expires_at: '2099-01-01T00:00:00Z', live: true },
];
const ids = () => screen.getAllByRole('row').slice(1).map((r) => within(r).getAllByRole('button')[0].textContent);

describe('GrantList', () => {
  it('lists the newest first, and filters by state and by who granted', () => {
    show(<GrantList grants={grants} />);
    expect(ids()).toEqual(['id 1', 'id 2', 'id 3']);
    fireEvent.change(screen.getByLabelText('State'), { target: { value: 'In force' } });
    expect(ids()).toEqual(['id 1', 'id 3']);
    fireEvent.change(screen.getByLabelText('Granted by'), { target: { value: person(8, '').principal } });
    expect(ids()).toEqual(['id 3']);
    expect(within(screen.getByLabelText('Granted by')).getByRole('option', { name: /^Sue \(sue8@example\.org, identifier 8\)$/ })).toBeInTheDocument();
  });
  it('withdraws a grant after asking', async () => {
    // jsdom has no modal dialogs.
    HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) {
      this.setAttribute('open', '');
    };
    const withdraw = vi.spyOn(api, 'withdrawGrant').mockResolvedValue({});
    show(<GrantList grants={grants.slice(0, 1)} />);
    fireEvent.click(screen.getByRole('button', { name: 'Withdraw' }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Withdraw' }));
    await waitFor(() => expect(withdraw).toHaveBeenCalledWith(person(1, '').principal));
  });
});

describe('GrantForm', () => {
  it('grants to the person picked, by principal, until a time', async () => {
    const people = vi.spyOn(api, 'people').mockResolvedValue({ people: [{ ...person(1, 'Olive'), last_at: '' }, { ...person(2, 'Olive'), last_at: '' }], more: false });
    const grant = vi.spyOn(api, 'grant').mockResolvedValue({});
    show(<GrantForm />);
    expect(screen.getByRole('button', { name: 'Choose a person first' })).toBeDisabled();
    fireEvent.change(screen.getByLabelText('Find a person who has signed in'), { target: { value: 'olive' } });
    const choices = await screen.findAllByRole('radio');
    expect(people).toHaveBeenLastCalledWith('olive', expect.anything());
    expect(choices).toHaveLength(2);
    fireEvent.click(choices[1]);
    fireEvent.change(screen.getByLabelText('Until (optional)'), { target: { value: '2027-01-31T17:00' } });
    fireEvent.click(screen.getByRole('button', { name: 'Let Olive (olive2@example.org, identifier 2) add machines' }));
    await waitFor(() => expect(grant).toHaveBeenCalledWith(person(2, '').principal, fromLocal('2027-01-31T17:00')));
  });
  it('says when nobody matches', async () => {
    vi.spyOn(api, 'people').mockResolvedValue({ people: [], more: false });
    show(<GrantForm />);
    fireEvent.change(screen.getByLabelText('Find a person who has signed in'), { target: { value: 'nobody' } });
    expect(await screen.findByText(/Nobody who signed in matches/)).toBeVisible();
  });
});
