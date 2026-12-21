import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api, type BoardChart, type PublicBoard, type PublicGroup } from '@/lib/api';
import { counted, PublicLeaderboard } from './PublicLeaderboard';
import { SignIn } from './SignIn';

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

const lent = { machines: 4, products: ['DGX Spark'], gpus: true, offered_hours: 70, jobs: 3 };
const totals = { machines: 9, gpu_hours: 52.5, core_hours: 730, hours: 180, offered_hours: 210, jobs: 12345 };
const teams: PublicBoard<PublicGroup> = {
  unit: 'teams',
  period: '7d',
  by: 'gpu',
  min_machines: 3,
  totals,
  entries: [
    { rank: 1, title: 'Chen Lab', institution: 'UW–Madison', gpu_hours: 20, core_hours: 50, hours: 60, ...lent },
    { rank: 2, title: 'Souza group', gpu_hours: 10, core_hours: 300, hours: 60, ...lent, products: ['Workstation'] },
    { rank: null, title: '', other: true, gpu_hours: 22.5, core_hours: 380, hours: 60, ...lent, machines: 2 },
  ],
};
const institutions: PublicBoard<PublicGroup> = {
  ...teams,
  unit: 'institutions',
  entries: [
    { rank: 1, title: 'UW–Madison', teams: 2, gpu_hours: 30, core_hours: 100, hours: 120, ...lent },
    { rank: null, title: '', other: true, gpu_hours: 22.5, core_hours: 630, hours: 60, ...lent },
  ],
};
const empty: BoardChart = { from: '2026-12-14T00:00:00Z', to: '2026-12-21T00:00:00Z', by: 'gpu', unit: 'teams', hours: [], series: [] };
const rows = () => screen.getAllByRole('row').slice(1);
const cell = (r: HTMLElement, i: number) => within(r).getAllByRole('cell')[i].textContent;

describe('PublicLeaderboard', () => {
  it('shows the fleet and its teams without a session, and no person', async () => {
    const session = vi.spyOn(api, 'session');
    const peopleBoard = vi.spyOn(api, 'peopleBoard');
    const board = vi.spyOn(api, 'publicGroups').mockResolvedValue(teams);
    vi.spyOn(api, 'publicBoardHours').mockResolvedValue(empty);
    show(<PublicLeaderboard />);
    await screen.findByText('Souza group');
    expect(board).toHaveBeenCalledWith('teams', '7d', 'gpu');
    expect(session).not.toHaveBeenCalled();
    expect(peopleBoard).not.toHaveBeenCalled();
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Leaderboard');
    expect(screen.getByRole('group', { name: 'Show' }).textContent).toBe('TeamsInstitutions');
    expect(rows().map((r) => cell(r, 1)?.replace(/^Team/, ''))).toEqual(['Chen Lab', 'Souza group', 'Other teams']);
    expect(rows().map((r) => cell(r, 0)?.replace(/^Rank/, ''))).toEqual(['1', '2', '—']);
    // The fleet's totals for the period, and what is counted.
    const tiles = screen.getAllByRole('term').map((t) => `${t.textContent}: ${t.nextElementSibling?.textContent}`);
    expect(tiles).toEqual([
      'Machines lending: 9now',
      'GPU-hours: 53in the last 7 days',
      'CPU core-hours: 730in the last 7 days',
      `Jobs finished: ${(12345).toLocaleString()}in the last 7 days`,
    ]);
    expect(screen.getByText(counted(3))).toBeVisible();
    expect(counted(3)).toMatch(/fewer than 3 machines/);
    expect(counted(1)).not.toMatch(/Other/);
    expect(screen.queryByRole('link')).toBeNull();
    expect(screen.queryByText(/contributor|You/)).toBeNull();
  });
  it('sorts and filters', async () => {
    vi.spyOn(api, 'publicGroups').mockResolvedValue(teams);
    vi.spyOn(api, 'publicBoardHours').mockResolvedValue(empty);
    show(<PublicLeaderboard />);
    await screen.findByText('Souza group');
    const head = screen.getByRole('columnheader', { name: /CPU core-hours/ });
    expect(head).toHaveAttribute('aria-sort', 'none');
    fireEvent.click(within(head).getByRole('button'));
    expect(head).toHaveAttribute('aria-sort', 'descending');
    expect(rows().map((r) => cell(r, 1)?.replace(/^Team/, ''))).toEqual(['Other teams', 'Souza group', 'Chen Lab']);
    fireEvent.change(screen.getByLabelText('Find'), { target: { value: 'other' } });
    await waitFor(() => expect(rows()).toHaveLength(1));
    fireEvent.change(screen.getByLabelText('Find'), { target: { value: '' } });
    await waitFor(() => expect(rows()).toHaveLength(3));
    fireEvent.change(screen.getByLabelText('Machines'), { target: { value: 'Workstation' } });
    await waitFor(() => expect(rows()).toHaveLength(1));
    expect(cell(rows()[0], 0)).toContain('2');
    fireEvent.change(screen.getByLabelText('Machines'), { target: { value: '' } });
    fireEvent.change(screen.getByLabelText('Institution'), { target: { value: 'UW–Madison' } });
    await waitFor(() => expect(rows()).toHaveLength(1));
  });
  it('switches to institutions and periods', async () => {
    const groups = vi.spyOn(api, 'publicGroups').mockImplementation(async (unit) => (unit === 'teams' ? teams : institutions));
    vi.spyOn(api, 'publicBoardHours').mockResolvedValue(empty);
    show(<PublicLeaderboard />);
    await screen.findByText('Souza group');
    fireEvent.change(screen.getByLabelText('Period'), { target: { value: 'all' } });
    await waitFor(() => expect(groups).toHaveBeenLastCalledWith('teams', 'all', 'gpu'));
    fireEvent.click(screen.getByRole('button', { name: 'Institutions' }));
    await waitFor(() => expect(groups).toHaveBeenLastCalledWith('institutions', 'all', 'gpu'));
    expect(await screen.findByRole('columnheader', { name: /Teams/ })).toBeInTheDocument();
    expect(rows().map((r) => cell(r, 1)?.replace(/^Institution/, ''))).toEqual(['UW–Madison', 'Other institutions']);
    expect(rows().map((r) => cell(r, 2)?.replace(/^Teams/, ''))).toEqual(['2', '—']);
  });
});

describe('the landing page', () => {
  const session = { signed_in: false, staff: false, may_enroll: false, provider: 'idp', version: 'v1' };
  it('shows what the fleet gave, if the public leaderboard is on', async () => {
    act(() => window.history.replaceState(null, '', '/machines/x'));
    const groups = vi.spyOn(api, 'publicGroups').mockImplementation(async (unit) => (unit === 'teams' ? teams : institutions));
    vi.spyOn(api, 'publicBoardHours').mockResolvedValue(empty);
    show(<SignIn session={{ ...session, public_board: true }} returnTo="/machines/x" />);
    expect(await screen.findByRole('heading', { name: 'What the fleet gave to research' })).toBeInTheDocument();
    await screen.findByText('Souza group');
    expect(screen.getByRole('link', { name: 'The leaderboard, to share' })).toHaveAttribute('href', '/public/leaderboard');
    fireEvent.click(screen.getByRole('button', { name: 'Institutions' }));
    await waitFor(() => expect(groups).toHaveBeenLastCalledWith('institutions', '7d', 'gpu'));
    expect(await screen.findByText('Other institutions')).toBeInTheDocument();
    // The choices stay out of the address, which is where signing in returns.
    expect(window.location.search).toBe('');
  });
  it('shows nothing of it otherwise', () => {
    const groups = vi.spyOn(api, 'publicGroups');
    show(<SignIn session={session} returnTo="/" />);
    expect(screen.queryByRole('heading', { name: 'What the fleet gave to research' })).toBeNull();
    expect(groups).not.toHaveBeenCalled();
  });
});
