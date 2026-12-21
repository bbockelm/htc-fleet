import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api, type PublicBoard, type PublicContributor, type PublicGroup } from '@/lib/api';
import { PublicLeaderboard } from './PublicLeaderboard';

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
  return {
    useSearchParams: () => new URLSearchParams(useSyncExternalStore(subscribe, () => window.location.search)),
    usePathname: () => window.location.pathname,
  };
});

const show = (ui: React.ReactNode) => render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>{ui}</QueryClientProvider>);
beforeEach(() => act(() => window.history.replaceState(null, '', '/public/leaderboard')));
afterEach(() => vi.restoreAllMocks());

const lent = { machines: 1, products: ['DGX Spark'], gpus: true, offered_hours: 70, jobs: 3 };
const totals = { machines: 9, gpu_hours: 52.5, core_hours: 730, hours: 180, offered_hours: 210, jobs: 12345 };
const people: PublicBoard<PublicContributor> = {
  unit: 'people',
  period: '7d',
  by: 'gpu',
  totals,
  entries: [
    { rank: 1, name: 'Chen Lab GPU crew', gpu_hours: 40, core_hours: 400, hours: 90, ...lent },
    { rank: 2, gpu_hours: 10, core_hours: 300, hours: 80, ...lent, machines: 3, products: ['Workstation'] },
    { rank: 3, gpu_hours: 2.5, core_hours: 30, hours: 10, ...lent },
  ],
};
const rows = () => screen.getAllByRole('row').slice(1);
const names = () => rows().map((r) => within(r).getAllByRole('cell')[1].textContent?.replace(/^Contributor/, ''));

describe('PublicLeaderboard', () => {
  it('shows the fleet without a session, and nobody who did not choose to be named', async () => {
    const session = vi.spyOn(api, 'session');
    const peopleBoard = vi.spyOn(api, 'peopleBoard');
    const board = vi.spyOn(api, 'publicPeople').mockResolvedValue(people);
    show(<PublicLeaderboard />);
    await screen.findByText('Chen Lab GPU crew');
    expect(board).toHaveBeenCalledWith('7d', 'gpu');
    expect(session).not.toHaveBeenCalled();
    expect(peopleBoard).not.toHaveBeenCalled();
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Leaderboard');
    expect(screen.getByText('Computers lent to research computing through CHTC’s pool, ranked by the computing they gave to research.')).toBeVisible();
    expect(names()).toEqual(['Chen Lab GPU crew', 'A contributor', 'A contributor']);
    // The fleet's totals for the period.
    const tiles = screen.getAllByRole('term').map((t) => `${t.textContent}: ${t.nextElementSibling?.textContent}`);
    expect(tiles).toEqual([
      'Machines lending: 9now',
      'GPU-hours: 53in the last 7 days',
      'CPU core-hours: 730in the last 7 days',
      `Jobs finished: ${(12345).toLocaleString()}in the last 7 days`,
    ]);
    expect(screen.queryByRole('link')).toBeNull();
    expect(screen.queryByText(/You/)).toBeNull();
  });
  it('sorts and filters', async () => {
    vi.spyOn(api, 'publicPeople').mockResolvedValue(people);
    show(<PublicLeaderboard />);
    await screen.findByText('Chen Lab GPU crew');
    const head = screen.getByRole('columnheader', { name: /CPU core-hours/ });
    expect(head).toHaveAttribute('aria-sort', 'none');
    fireEvent.click(within(head).getByRole('button'));
    expect(head).toHaveAttribute('aria-sort', 'descending');
    expect(rows().map((r) => within(r).getAllByRole('cell')[0].textContent)).toEqual(['1', '2', '3']);
    fireEvent.click(within(head).getByRole('button'));
    expect(rows().map((r) => within(r).getAllByRole('cell')[0].textContent)).toEqual(['3', '2', '1']);
    fireEvent.change(screen.getByLabelText('Find'), { target: { value: 'contributor' } });
    await waitFor(() => expect(rows()).toHaveLength(2));
    fireEvent.change(screen.getByLabelText('Find'), { target: { value: '' } });
    await waitFor(() => expect(rows()).toHaveLength(3));
    fireEvent.change(screen.getByLabelText('Machines'), { target: { value: 'Workstation' } });
    await waitFor(() => expect(rows()).toHaveLength(1));
    expect(within(rows()[0]).getAllByRole('cell')[0]).toHaveTextContent('2');
  });
  it('ranks teams by their names and institutions, and institutions', async () => {
    const teams: PublicBoard<PublicGroup> = {
      ...people,
      unit: 'teams',
      entries: [
        { rank: 1, title: 'Chen Lab', institution: 'UW–Madison', gpu_hours: 20, core_hours: 50, hours: 60, ...lent },
        { rank: 2, title: 'Souza group', gpu_hours: 10, core_hours: 50, hours: 60, ...lent },
      ],
    };
    const groups = vi.spyOn(api, 'publicGroups').mockImplementation(async (unit) =>
      unit === 'teams' ? teams : { ...teams, unit: 'institutions', entries: [{ rank: 1, title: 'UW–Madison', teams: 2, gpu_hours: 30, core_hours: 100, hours: 120, ...lent }] },
    );
    vi.spyOn(api, 'publicPeople').mockResolvedValue(people);
    show(<PublicLeaderboard />);
    await screen.findByText('Chen Lab GPU crew');
    fireEvent.click(screen.getByRole('button', { name: 'Teams' }));
    await waitFor(() => expect(groups).toHaveBeenLastCalledWith('teams', '7d', 'gpu'));
    await screen.findByText('Souza group');
    expect(rows().map((r) => within(r).getAllByRole('cell')[2].textContent?.replace(/^Institution/, ''))).toEqual(['UW–Madison', '—']);
    expect(screen.queryByRole('link')).toBeNull();
    fireEvent.change(screen.getByLabelText('Period'), { target: { value: 'all' } });
    await waitFor(() => expect(groups).toHaveBeenLastCalledWith('teams', 'all', 'gpu'));
    expect(await screen.findAllByText('all time')).toHaveLength(3);
    fireEvent.click(screen.getByRole('button', { name: 'Institutions' }));
    await waitFor(() => expect(groups).toHaveBeenLastCalledWith('institutions', 'all', 'gpu'));
    expect(await screen.findByRole('columnheader', { name: /Teams/ })).toBeInTheDocument();
  });
});
