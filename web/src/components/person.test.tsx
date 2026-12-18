import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { MachineSummary } from '@/lib/api';
import { MachineList } from './MachineList';
import { PersonName } from './Person';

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

beforeEach(() => act(() => window.history.replaceState(null, '', '/fleet')));

const olive = (n: number, email: string) => ({
  principal: `https://cilogon.org,http://cilogon.org/serverA/users/${n}`,
  name: 'Olive',
  email,
  eppn: 'olive@example.edu',
});

describe('PersonName', () => {
  it('shows the labels and the end of the principal, and copies all of it', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } });
    render(<PersonName person={olive(12345, 'olive@example.org')} />);
    expect(screen.getByText('Olive')).toBeVisible();
    expect(screen.getByText('olive@example.org · olive@example.edu')).toBeVisible();
    const id = screen.getByRole('button', { name: 'id 12345' });
    expect(id).toHaveAccessibleDescription(`${olive(12345, '').principal} (click to copy)`);
    fireEvent.click(id);
    await waitFor(() => expect(id).toHaveTextContent('copied'));
    expect(writeText).toHaveBeenCalledWith(olive(12345, '').principal);
  });
  it('shows only the end of the principal when the names are gone', () => {
    const { container } = render(<PersonName person={{ principal: olive(12345, '').principal }} />);
    expect(screen.getByRole('button', { name: 'id 12345' })).toBeVisible();
    expect(container).toHaveTextContent(/^id 12345$/);
  });
  it('shows only a name when that is all there is', () => {
    render(<PersonName person={{ name: 'Stan' }} />);
    expect(screen.getByText('Stan')).toBeVisible();
    expect(screen.queryByRole('button')).toBeNull();
  });
});

describe('MachineList', () => {
  const machine = (i: number, owner: ReturnType<typeof olive>): MachineSummary => ({
    id: `h-${i}`, label: `lab ${i}`, owner: owner.name, owner_person: owner, state: { key: 'running', tone: 'good', text: '' }, hostname: '', product: '',
    arch: 'amd64', profile: 'default', release: '', running: '', paused: false, agent: { version: 'v1', current: true, updates: 'on', text: '' },
    seen_at: null, created_at: '',
  });
  it('tells owners with one name apart', () => {
    render(<MachineList machines={[machine(1, olive(1, 'a@example.org')), machine(2, olive(2, 'b@example.org')), machine(3, olive(1, 'a@example.org'))]} owners />);
    const owner = screen.getByLabelText('Owner');
    const choices = within(owner).getAllByRole('option').slice(1);
    expect(choices.map((o) => o.textContent)).toEqual(['Olive (a@example.org, olive@example.edu, identifier 1)', 'Olive (b@example.org, olive@example.edu, identifier 2)']);
    fireEvent.change(owner, { target: { value: olive(2, '').principal } });
    expect(screen.getByRole('status')).toHaveTextContent('1 of 3');
    expect(screen.getAllByRole('row')[1]).toHaveTextContent('lab 2');
  });
});
