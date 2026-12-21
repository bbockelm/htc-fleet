import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api, type BoardChart, type PeopleBoard } from '@/lib/api';
import { BoardHours, Leaderboard, seriesOf } from './Leaderboard';
import { PublicLeaderboard } from './PublicLeaderboard';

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
beforeEach(() => act(() => window.history.replaceState(null, '', '/leaderboard')));
afterEach(() => vi.restoreAllMocks());

const t0 = Date.parse('2026-12-14T00:00:00Z');
const hours = Array.from({ length: 168 }, (_, i) => new Date(t0 + i * 3600e3).toISOString());
const last = (v: number) => hours.map((_, i) => (i === 167 ? v : 0));
const chart = (by: BoardChart['by'] = 'gpu'): BoardChart => ({
  from: hours[0],
  to: hours[167],
  by,
  unit: 'teams',
  hours,
  series: [
    { kind: 'team', title: 'Chen Lab', total: 3, values: last(3) },
    { kind: 'team', title: 'Biostat ML', total: 1.5, values: last(1.5) },
    { kind: 'other', total: 2, values: last(2) },
    { kind: 'none', total: 0.5, values: last(0.5) },
  ],
});
const people: PeopleBoard = { period: '7d', by: 'gpu', you: { shown: false, name: 'Olive', public: false, hidden: false, machines: 0 }, entries: [] };

describe('seriesOf', () => {
  it('colours the teams in order, and names the rest', () => {
    expect(seriesOf(chart()).map((s) => [s.name, s.tone])).toEqual([
      ['Chen Lab', 0],
      ['Biostat ML', 1],
      ['Other teams', 'other'],
      ['No team', 'none'],
    ]);
  });
  it('names the institutions, and the rest', () => {
    const c = chart();
    c.unit = 'institutions';
    c.series = [{ kind: 'institution', title: 'UW–Madison', total: 3, values: last(3) }, ...c.series.slice(2)];
    expect(seriesOf(c).map((s) => [s.name, s.tone])).toEqual([
      ['UW–Madison', 0],
      ['Other institutions', 'other'],
      ['No institution', 'none'],
    ]);
  });
});

describe('BoardHours', () => {
  it('charts each hour by team, and shows or hides a team', async () => {
    vi.spyOn(api, 'boardHours').mockResolvedValue(chart());
    show(<BoardHours by="gpu" />);
    const bars = await screen.findByRole('slider', { name: 'GPU-hours that jobs used in each hour of the last 7 days, by team' });
    expect(bars).toHaveAttribute('aria-valuetext', expect.stringMatching(/: Chen Lab 3 GPU-hours; Biostat ML 1\.5 GPU-hours; Other teams 2 GPU-hours; No team 0\.5 GPU-hours$/));
    fireEvent.keyDown(bars, { key: 'Home' });
    expect(bars).toHaveAttribute('aria-valuetext', expect.stringMatching(/: nothing$/));
    fireEvent.keyDown(bars, { key: 'End' });
    const legend = screen.getByRole('list', { name: 'Teams: choose which to show' });
    const chen = within(legend).getByRole('button', { name: /Chen Lab/ });
    expect(chen).toHaveTextContent('Chen Lab3 GPU-hours');
    fireEvent.click(chen);
    expect(chen).toHaveAttribute('aria-pressed', 'false');
    expect(bars.getAttribute('aria-valuetext')).not.toMatch(/Chen Lab/);
    fireEvent.click(chen);
    expect(bars.getAttribute('aria-valuetext')).toMatch(/Chen Lab 3 GPU-hours/);
  });
  it('says so when nothing ran', async () => {
    vi.spyOn(api, 'boardHours').mockResolvedValue({ ...chart(), series: [] });
    show(<BoardHours by="cpu" />);
    expect(await screen.findByText('No machine has run jobs in the last 7 days.')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'CPU core-hours by team, hour by hour' })).toBeInTheDocument();
    expect(screen.queryByRole('slider')).toBeNull();
  });
});

describe('the leaderboards', () => {
  it('chart what the board ranks by, by team or by institution', async () => {
    vi.spyOn(api, 'session').mockResolvedValue({ signed_in: true, name: 'Olive', staff: false, may_enroll: true, provider: 'idp', version: 'v1' });
    vi.spyOn(api, 'peopleBoard').mockResolvedValue(people);
    vi.spyOn(api, 'board').mockResolvedValue({ unit: 'institutions', period: '7d', by: 'cpu', entries: [] });
    const hoursOf = vi.spyOn(api, 'boardHours').mockImplementation(async (by, unit) => ({ ...chart(by), unit: unit ?? 'teams' }));
    show(<Leaderboard />);
    expect(await screen.findByRole('slider', { name: /^GPU-hours that jobs used/ })).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText('Rank by'), { target: { value: 'cpu' } });
    expect(await screen.findByRole('slider', { name: /^CPU core-hours that jobs used/ })).toBeInTheDocument();
    expect(hoursOf).toHaveBeenLastCalledWith('cpu', 'teams');
    fireEvent.click(screen.getByRole('button', { name: 'Institutions' }));
    expect(await screen.findByRole('slider', { name: 'CPU core-hours that jobs used in each hour of the last 7 days, by institution' })).toBeInTheDocument();
    expect(hoursOf).toHaveBeenLastCalledWith('cpu', 'institutions');
  });
  it('chart the public one from what anybody may read', async () => {
    act(() => window.history.replaceState(null, '', '/public/leaderboard'));
    vi.spyOn(api, 'publicGroups').mockImplementation(async (unit) => ({
      unit,
      period: '7d',
      by: 'gpu',
      min_machines: 3,
      totals: { machines: 0, gpu_hours: 0, core_hours: 0, hours: 0, offered_hours: 0, jobs: 0 },
      entries: [],
    }));
    const open = vi.spyOn(api, 'publicBoardHours').mockImplementation(async (by, unit) => ({ ...chart(by), unit: unit ?? 'teams' }));
    const signedIn = vi.spyOn(api, 'boardHours');
    show(<PublicLeaderboard />);
    expect(await screen.findByRole('slider', { name: /^GPU-hours that jobs used.*by team$/ })).toBeInTheDocument();
    await waitFor(() => expect(open).toHaveBeenCalledWith('gpu', 'teams'));
    fireEvent.click(screen.getByRole('button', { name: 'Institutions' }));
    expect(await screen.findByRole('slider', { name: /^GPU-hours that jobs used.*by institution$/ })).toBeInTheDocument();
    expect(open).toHaveBeenLastCalledWith('gpu', 'institutions');
    expect(signedIn).not.toHaveBeenCalled();
  });
});
