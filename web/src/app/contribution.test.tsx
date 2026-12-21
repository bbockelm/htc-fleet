import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api, type ActivityMachine, type FleetActivity, type MachineSummary } from '@/lib/api';
import Fleet from './fleet/page';
import MyMachines from './page';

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
beforeEach(() => act(() => window.history.replaceState(null, '', '/')));
afterEach(() => vi.restoreAllMocks());

const t0 = Date.parse('2026-12-12T00:00:00Z');
const at = (h: number) => new Date(t0 + h * 3600e3).toISOString();
const person = (name: string) => ({ name, principal: '', email: '' }) as unknown as MachineSummary['owner_person'];
const summary = (id: string, label: string): MachineSummary =>
  ({ id, label, owner: 'olive', owner_person: person('Olive'), state: { key: 'running', tone: 'good', text: '' }, product: 'DGX Spark', agent: {} }) as unknown as MachineSummary;
const zero = { states: {}, cpu_core_s: 0, gpu_s: 0, jobs_done: 0, jobs_cut: 0 };
const machine = (id: string, label: string, more: Partial<ActivityMachine> = {}): ActivityMachine => ({
  id,
  label,
  owner: 'olive',
  owner_person: person('Olive'),
  product: 'DGX Spark',
  gpus: true,
  now: { state: 'working' },
  totals: { states: { working: 20 * 3600, ready: 100 * 3600 }, cpu_core_s: 80 * 3600, gpu_s: 20 * 3600, jobs_done: 12, jobs_cut: 1 },
  days: Array.from({ length: 7 }, (_, i) => ({ start: at(24 * i), states: { ready: 86400 }, cpu_core_s: 0, gpu_s: 0, jobs_done: 0, jobs_cut: 0 })),
  ...more,
});

describe('My machines', () => {
  it('shows what the machines did, with no GPU for one without', async () => {
    vi.spyOn(api, 'myMachines').mockResolvedValue([summary('h-1', 'Lab Spark'), summary('h-2', 'Desk box')]);
    vi.spyOn(api, 'myActivity').mockResolvedValue({ from: at(0), to: at(168), machines: [machine('h-1', 'Lab Spark'), machine('h-2', 'Desk box', { gpus: false, product: 'Workstation' })] });
    vi.spyOn(api, 'peopleBoard').mockResolvedValue({ period: '7d', by: 'gpu', entries: [{ rank: 3, you: true, machines: 2, products: [], gpus: 1, gpu_hours: 40, core_hours: 160, hours: 40, offered_hours: 240, jobs: 7 }] } as never);
    show(<MyMachines />);
    const table = await screen.findByRole('table', { name: 'Machines' });
    const row = within(table).getByText('Desk box').closest('tr')!;
    expect(within(row).getByText('no GPU')).toBeInTheDocument();
    expect(screen.getByRole('region', { name: 'What your machines did' })).toHaveTextContent('40');
    expect(within(table).getAllByRole('img', { name: /Lab Spark|Desk box/ }).length).toBe(2);
  });
  it('charts how the machines spent each hour', async () => {
    vi.spyOn(api, 'myMachines').mockResolvedValue([summary('h-1', 'Lab Spark'), summary('h-2', 'Desk box')]);
    vi.spyOn(api, 'peopleBoard').mockResolvedValue({ period: '7d', by: 'gpu', entries: [] } as never);
    const buckets = Array.from({ length: 168 }, (_, i) => ({ start: at(i), states: { working: 3600, ready: 3600 }, cpu_core_s: 7200, gpu_s: 0, jobs_done: 0, jobs_cut: 0 }));
    vi.spyOn(api, 'myActivity').mockResolvedValue({
      from: at(0),
      to: at(168),
      machines: [machine('h-1', 'Lab Spark'), machine('h-2', 'Desk box')],
      buckets,
      markers: [{ at: at(100), kind: 'update', name: 'chtc-spark 1.4', hosts: 1 }],
    });
    show(<MyMachines />);
    const bars = await screen.findByRole('slider', { name: 'How your 2 machines spent each hour of the last 7 days' });
    expect(bars.getAttribute('aria-valuetext')).toMatch(/Running jobs 1 hours, 50%; Ready for jobs 1 hours, 50%/);
    const legend = screen.getByRole('list', { name: 'States: choose which to show' });
    fireEvent.click(within(legend).getByRole('button', { name: 'Ready for jobs' }));
    expect(bars.getAttribute('aria-valuetext')).not.toMatch(/Ready for jobs/);
  });
  it('has no hourly chart before the machines report', async () => {
    vi.spyOn(api, 'myMachines').mockResolvedValue([summary('h-1', 'Lab Spark')]);
    vi.spyOn(api, 'myActivity').mockResolvedValue({ from: at(0), to: at(168), machines: [machine('h-1', 'Lab Spark', { totals: zero, days: [] })], buckets: [], markers: [] });
    show(<MyMachines />);
    expect(await screen.findByText(/Nothing yet\. Once your machines report/)).toBeInTheDocument();
    expect(screen.queryByRole('slider')).toBeNull();
  });
  it('says nothing has come yet, and switches to the software list', async () => {
    vi.spyOn(api, 'myMachines').mockResolvedValue([summary('h-1', 'Lab Spark')]);
    vi.spyOn(api, 'myActivity').mockResolvedValue({ from: at(0), to: at(168), machines: [machine('h-1', 'Lab Spark', { totals: zero, days: [] })] });
    show(<MyMachines />);
    expect(await screen.findByText(/Nothing yet\. Once your machines report/)).toBeInTheDocument();
    expect(screen.getByText('No reports yet')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Software' }));
    expect(window.location.search).toBe('?view=software');
  });
});

describe('Fleet', () => {
  const fleet = (): FleetActivity => ({
    from: at(0),
    to: at(168),
    machines: [machine('h-1', 'Lab Spark'), machine('h-2', 'Desk box', { gpus: false, owner: 'pat', owner_person: person('Pat') })],
    buckets: Array.from({ length: 168 }, (_, i) => ({ start: at(i), states: { working: 3600, ready: 3600 }, cpu_core_s: 0, gpu_s: 0, jobs_done: 0, jobs_cut: 0 })),
    markers: [{ at: at(100), kind: 'update', name: 'chtc-spark 1.4', hosts: 2 }],
  });
  beforeEach(() => {
    vi.spyOn(api, 'fleet').mockResolvedValue([summary('h-1', 'Lab Spark'), summary('h-2', 'Desk box')]);
    vi.spyOn(api, 'updates').mockResolvedValue({ offer: false, only_profiles: [], spread: '', stop_after: 0, stopped_at: null } as never);
  });
  it('charts the selected machines and changes the selection', async () => {
    vi.spyOn(api, 'fleetActivity').mockResolvedValue(fleet());
    const one = { ...fleet(), machines: [], buckets: fleet().buckets.map((b) => ({ ...b, states: { working: 3600 } })) };
    const some = vi.spyOn(api, 'selectedActivity').mockResolvedValue(one);
    show(<Fleet />);
    expect(await screen.findByText('2 of 2 machines selected')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('checkbox', { name: 'Show Desk box in the chart' }));
    expect(screen.getByText('1 of 2 machines selected')).toBeInTheDocument();
    await waitFor(() => expect(some).toHaveBeenCalledWith(['h-1'], expect.anything()));
    fireEvent.click(screen.getByRole('button', { name: 'Select none' }));
    expect(screen.getByText('No machines selected. Choose some in the table below.')).toBeInTheDocument();
    expect(screen.getByText('Machines selected').parentElement).toHaveTextContent('0');
    fireEvent.click(screen.getByRole('button', { name: 'Select all' }));
    expect(screen.getByText('2 of 2 machines selected')).toBeInTheDocument();
    expect(screen.getByRole('slider', { name: /How the 2 selected machines spent each hour/ })).toBeInTheDocument();
  });
  it('shows no GPU when none of the selection has one', async () => {
    vi.spyOn(api, 'fleetActivity').mockResolvedValue({ ...fleet(), machines: [machine('h-2', 'Desk box', { gpus: false })] });
    show(<Fleet />);
    await screen.findByText('1 of 1 machine selected');
    expect(screen.getByText('none of these has a GPU')).toBeInTheDocument();
  });
});
