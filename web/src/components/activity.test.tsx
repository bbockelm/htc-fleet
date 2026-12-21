import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { bytes, changed, markText, nowState, nth, ticks } from '@/lib/activity';
import { api, type Machine, type MachineActivity as Activity } from '@/lib/api';
import { MachineActivity } from './MachineActivity';

vi.mock('next/navigation', async () => {
  const { useSyncExternalStore } = await import('react');
  const changes = new Set<() => void>();
  const replace = window.history.replaceState.bind(window.history);
  window.history.replaceState = (...args) => {
    replace(...args);
    changes.forEach((f) => f());
  };
  const subscribe = (f: () => void) => {
    changes.add(f);
    return () => changes.delete(f);
  };
  return { useSearchParams: () => new URLSearchParams(useSyncExternalStore(subscribe, () => window.location.search)) };
});

const show = (ui: React.ReactNode) => render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>{ui}</QueryClientProvider>);
beforeEach(() => act(() => window.history.replaceState(null, '', '/machines/h-1')));
afterEach(() => vi.restoreAllMocks());

const machine = (more: Partial<Machine> = {}) =>
  ({ id: 'h-1', label: 'Lab Spark', staff: false, state: { key: 'running', tone: 'good', text: '' }, machine: { cpus: 20, gpu: 'GB10' }, ...more }) as Machine;

const t0 = Date.parse('2026-12-18T12:00:00Z');
const at = (h: number) => new Date(t0 + h * 3600e3).toISOString();
const activity: Activity = {
  from: at(0),
  to: at(24),
  gpus: true,
  now: { state: 'working', since: at(20) },
  spans: [
    { start: at(0), end: at(2), state: 'off' },
    { start: at(2), end: at(20), state: 'ready' },
    { start: at(20), end: at(24), state: 'working', why: 'a job has 4 cores and the GPU' },
  ],
  hours: Array.from({ length: 24 }, (_, i) => ({ start: at(i), states: i >= 20 ? { working: 3600 } : { ready: 3600 }, cpu_core_s: i >= 20 ? 14400 : 0, gpu_s: i >= 20 ? 3600 : 0, jobs_done: 0, jobs_cut: 0 })),
  markers: [{ at: at(19), kind: 'drain', name: 'ep', reason: 'release chtc-spark 1.4' }, { at: at(19.5), kind: 'update', name: 'chtc-spark 1.4' }],
  totals: { states: { working: 4 * 3600, ready: 18 * 3600, off: 2 * 3600 }, cpu_core_s: 4 * 14400, gpu_s: 4 * 3600, jobs_done: 3, jobs_cut: 1 },
  change: { working: 0.25 },
};

describe('MachineActivity', () => {
  it('shows the timeline, what the machine did and what happened', async () => {
    vi.spyOn(api, 'machineActivity').mockResolvedValue(activity);
    show(<MachineActivity machine={machine()} />);
    const lane = await screen.findByRole('slider', { name: /Status of Lab Spark/ });
    // The latest stretch first; the arrow keys go through stretches and marks.
    expect(lane).toHaveAttribute('aria-valuetext', expect.stringMatching(/^Running jobs: .* to now, 4 h\. A job has 4 cores and the GPU$/));
    fireEvent.keyDown(lane, { key: 'ArrowLeft' });
    expect(lane).toHaveAttribute('aria-valuetext', expect.stringMatching(/^Software updated, .*: chtc-spark 1.4 works$/));
    fireEvent.keyDown(lane, { key: 'Home' });
    expect(lane.getAttribute('aria-valuetext')).toMatch(/^Off or out of touch:/);
    expect(screen.getByText('+25% on the 7 days before')).toBeInTheDocument();
    expect(screen.getAllByText('GPU-hours').length).toBeGreaterThan(0);
    expect(screen.getByText('Staff can see this timeline too, including when you were using the machine.')).toBeInTheDocument();
    const events = screen.getByRole('table', { name: 'What happened' });
    expect(within(events).getByText('No new jobs; running ones may finish: release chtc-spark 1.4')).toBeInTheDocument();
  });
  it('leaves out GPU-hours for a machine without a GPU', async () => {
    vi.spyOn(api, 'machineActivity').mockResolvedValue({ ...activity, gpus: false });
    show(<MachineActivity machine={machine({ staff: true, machine: { cpus: 8 } as Machine['machine'] })} />);
    await screen.findByText('8 cores; no GPU, so jobs here use processor cores only');
    expect(screen.queryAllByText('GPU-hours')).toEqual([]);
    expect(screen.getByText(/Its owner sees the same timeline/)).toBeInTheDocument();
    expect(screen.getAllByText('In use by its owner').length).toBeGreaterThan(0);
  });
  it('says so when the machine has sent nothing yet', async () => {
    vi.spyOn(api, 'machineActivity').mockResolvedValue({ ...activity, spans: [{ start: at(0), end: at(24), state: 'off' }], markers: [] });
    show(<MachineActivity machine={machine()} />);
    expect(await screen.findByText(/No status yet/)).toBeInTheDocument();
    expect(screen.queryByRole('slider')).toBeNull();
    expect(screen.queryByText('What this machine has done')).toBeNull();
  });
  it('lists the jobs that ran, to sort and filter', async () => {
    const jobs: Activity['jobs'] = [
      { ap: 'ap2.example.org', id: '7.0', end: at(23), ended: 'cut' },
      { ap: 'ap1.example.org', id: '12.3', project: 'BioLab', start: at(20), end: at(22), ended: 'done' },
      { id: '9.0', project: 'Climate', end: at(21), ended: 'done' },
      { ap: 'ap1.example.org', id: '2.0', project: 'BioLab', start: at(1), end: at(2), ended: 'cut' },
    ];
    vi.spyOn(api, 'machineActivity').mockResolvedValue({ ...activity, markers: [], jobs });
    show(<MachineActivity machine={machine({ staff: true })} />);
    const table = await screen.findByRole('table', { name: 'Jobs that ran here' });
    expect(screen.queryByRole('table', { name: 'What happened' })).toBeNull();
    expect(screen.getByText('Its owner sees the same timeline and the same jobs.')).toBeInTheDocument();
    const ids = () => within(table).getAllByRole('row').slice(1).map((r) => within(r).getAllByRole('cell')[3].lastChild?.textContent);
    // The newest first; what is not known is empty.
    expect(ids()).toEqual(['7.0', '12.3', '9.0', '2.0']);
    const cut = within(table).getAllByRole('row')[1];
    expect(within(cut).getByText('Stopped early')).toBeInTheDocument();
    expect(within(cut).getAllByRole('cell')[4].lastChild?.textContent).toBe('');
    fireEvent.click(within(table).getByRole('button', { name: /Job ID/ }));
    expect(ids()).toEqual(['2.0', '7.0', '9.0', '12.3']);
    fireEvent.change(screen.getByLabelText('How it ended'), { target: { value: 'done' } });
    expect(ids()).toEqual(['9.0', '12.3']);
    fireEvent.change(screen.getByLabelText('Find'), { target: { value: 'biolab' } });
    await waitFor(() => expect(ids()).toEqual(['12.3']));
  });
  it('shows no jobs where the service sends none', async () => {
    vi.spyOn(api, 'machineActivity').mockResolvedValue({ ...activity, jobs: undefined });
    show(<MachineActivity machine={machine()} />);
    await screen.findByRole('table', { name: 'What happened' });
    expect(screen.queryByRole('table', { name: 'Jobs that ran here' })).toBeNull();
  });
  it('switches the period', async () => {
    const get = vi.spyOn(api, 'machineActivity').mockResolvedValue(activity);
    show(<MachineActivity machine={machine()} />);
    fireEvent.click(await screen.findByRole('button', { name: '24 h' }));
    expect(window.location.search).toBe('?status-period=24h');
    expect(get).toHaveBeenLastCalledWith('h-1', '24h');
  });
});

describe('activity words', () => {
  it('reads', () => {
    expect(nth(1)).toBe('1st');
    expect(nth(12)).toBe('12th');
    expect(nth(23)).toBe('23rd');
    expect(bytes(1.5e9)).toBe('1.5 GB');
    expect(bytes(0)).toBe('0');
    expect(changed(-0.124, 'day')).toBe('−12% on the day before');
    expect(changed(undefined, 'day')).toBe('');
    expect(ticks(2000)).toEqual([0, 500, 1000, 1500, 2000]);
    expect(ticks(3)).toEqual([0, 1, 2, 3]);
    expect(markText({ at: '', kind: 'drain', hosts: 3 })).toBe('3 machines stopped taking jobs; running ones may finish');
    expect(markText({ at: '', kind: 'rollback', name: 'sample 1.1', reason: 'it failed', hosts: 1 })).toBe('sample 1.1 did not work on 1 machine: it failed');
  });
  it('lets the service state speak when the machine sends nothing', () => {
    const running = { key: 'running', tone: 'good' as const, text: '' };
    expect(nowState(undefined, running, true)).toBeNull();
    expect(nowState({ state: 'off' }, running, true)).toBeNull();
    expect(nowState({ state: 'owner' }, running, true)?.name).toBe('In use by you');
    expect(nowState({ state: 'working' }, { ...running, key: 'failed', tone: 'bad' }, true)).toBeNull();
  });
});
