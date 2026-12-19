import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api, type AuditPage, type LogPage, type Machine, type MachineSummary } from '@/lib/api';
import { AuditLog } from './AuditLog';
import { addLines, LogViewer } from './LogViewer';
import { MachineList } from './MachineList';
import { WindowsReports } from './WindowsReports';
import { Section } from './ui';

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

const at = (address: string) => act(() => window.history.replaceState(null, '', address));
const show = (ui: React.ReactNode) => render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>{ui}</QueryClientProvider>);
beforeEach(() => at('/'));
afterEach(() => vi.restoreAllMocks());

const machine = (i: number, more: Partial<MachineSummary> = {}): MachineSummary => ({
  id: `h-${i}`, label: `lab ${i}`, owner: i % 2 ? 'Olive' : 'Otto', owner_person: { name: i % 2 ? 'Olive' : 'Otto' }, state: { key: 'running', tone: 'good', text: '' }, hostname: '', product: '', arch: 'amd64',
  profile: 'default', release: '', running: `sample 1.${i}`, paused: false, agent: { version: `v1.${i}.0`, current: i === 11, updates: 'on', text: '' },
  seen_at: new Date(Date.UTC(2026, 4, 1) - i * 3600_000).toISOString(), created_at: '', ...more,
});
const twelve = Array.from({ length: 12 }, (_, i) => machine(i));
const names = () => screen.getAllByRole('row').slice(1).map((r) => within(r).getByRole('link').textContent);

describe('MachineList', () => {
  it('sorts by value, keeps that in the address, and says so', () => {
    show(<MachineList machines={twelve} owners />);
    expect(names()).toEqual(twelve.map((m) => m.label));
    const head = screen.getByRole('columnheader', { name: 'Release' });
    expect(head).toHaveAttribute('aria-sort', 'none');
    fireEvent.click(within(head).getByRole('button'));
    expect(head).toHaveAttribute('aria-sort', 'ascending');
    expect(names().slice(-2)).toEqual(['lab 10', 'lab 11']);
    fireEvent.click(within(head).getByRole('button'));
    expect(head).toHaveAttribute('aria-sort', 'descending');
    expect(window.location.search).toBe('?sort=-release');
    // The first click on a time puts the newest first.
    fireEvent.click(screen.getByRole('button', { name: 'Last contact' }));
    expect(window.location.search).toBe('?sort=-seen');
    expect(names()[0]).toBe('lab 0');
    expect(screen.getByLabelText('Sort by')).toHaveValue('-seen');
  });
  it('combines filters, counts, and clears them', () => {
    at('/fleet?owner=Olive&other=kept');
    show(<MachineList machines={twelve} owners />);
    expect(screen.getByRole('status')).toHaveTextContent('6 of 12');
    fireEvent.change(screen.getByLabelText('Updates'), { target: { value: 'older' } });
    expect(screen.getByRole('status')).toHaveTextContent('5 of 12');
    expect(window.location.search).toBe('?owner=Olive&other=kept&updates=older');
    fireEvent.change(screen.getByLabelText('Updates'), { target: { value: 'current' } });
    expect(names()).toEqual(['lab 11']);
    fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }));
    expect(screen.getByRole('status')).toHaveTextContent('12 total');
    expect(window.location.search).toBe('?other=kept');
  });
  it('searches once the person pauses, and says when nothing matches', async () => {
    at('/?page=2');
    show(<MachineList machines={twelve} />);
    const find = screen.getByLabelText('Find');
    fireEvent.change(find, { target: { value: 'none such ' } });
    expect(window.location.search).toBe('?page=2');
    expect(await screen.findByText('Nothing matches these filters.')).toBeVisible();
    expect(window.location.search).toBe('?q=none+such');
    expect(find).toHaveValue('none such ');
    fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }));
    expect(find).toHaveValue('');
  });
  it('goes through pages', () => {
    show(<MachineList machines={Array.from({ length: 120 }, (_, i) => machine(i))} />);
    expect(names()).toHaveLength(50);
    fireEvent.click(screen.getByRole('button', { name: 'Next' }));
    expect(names()[0]).toBe('lab 50');
    fireEvent.change(screen.getByLabelText('Sort by'), { target: { value: '-name' } });
    expect(screen.getByText('Page 1 of 3')).toBeVisible();
    expect(names()[0]).toBe('lab 119');
  });
});

describe('AuditLog', () => {
  const page: AuditPage = {
    entries: [
      { id: 's1', source: 'service', at: '2026-05-01T12:00:00Z', who: 'Olive', event: 'fleet.machine.revoked', action: 'revoked the machine', outcome: 'success', host: 'h-1', label: 'Lab 1' },
      { id: 'm1', source: 'machine', at: '2026-05-01T11:00:00Z', who: 'root', event: 'app.zygote.paused', outcome: 'success', host: 'h-1', label: 'Lab 1', stream: 's', seq: 4, problem: '2 records are missing before this one', record: '<b>raw</b>' },
    ],
    total: 2, all: 340, most: 100_000, page: 1, size: 50, events: [{ name: 'fleet.machine.revoked', text: 'revoked the machine' }], machine_events: ['app.zygote.paused'],
  };
  it('asks the service for what the address says', async () => {
    at('/audit?event=app.zygote.paused&from=2026-05-01T00:00:00Z&sort=host');
    const audit = vi.spyOn(api, 'audit').mockResolvedValue(page);
    show(<AuditLog />);
    expect(await screen.findByText('2 of 340')).toBeInTheDocument();
    expect(Object.fromEntries(audit.mock.calls[0][1])).toEqual({ event: 'app.zygote.paused', from: '2026-05-01T00:00:00Z', sort: 'host', order: 'asc' });
    expect(screen.getByRole('link', { name: 'Download as JSON lines' })).toHaveAttribute('href', expect.stringMatching(/^\/web\/v1\/audit\/export\?.*event=app/));
    fireEvent.change(screen.getByLabelText('Result'), { target: { value: '1' } });
    await waitFor(() => expect(audit.mock.lastCall![1].get('failed')).toBe('1'));
  });
  it('marks what a machine says, and where its trail is not whole', async () => {
    vi.spyOn(api, 'audit').mockResolvedValue(page);
    show(<AuditLog machine="h-1" prefix="audit" />);
    const [, service, host] = await screen.findAllByRole('row');
    expect(within(service).queryByText('From the machine')).toBeNull();
    expect(within(host).getByText('From the machine')).toBeInTheDocument();
    expect(within(host).getByText('2 records are missing before this one')).toBeInTheDocument();
    expect(within(host).getByText('<b>raw</b>')).toBeInTheDocument();
    expect(screen.queryByRole('columnheader', { name: 'Machine' })).toBeNull();
  });
  it('stops asking while its section is closed', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'setTimeout', 'clearInterval', 'clearTimeout'] });
    try {
      const audit = vi.spyOn(api, 'audit').mockResolvedValue(page);
      show(
        <Section title="Audit log">
          <AuditLog machine="h-1" prefix="audit" />
        </Section>,
      );
      await act(() => vi.advanceTimersByTimeAsync(0));
      await act(() => vi.advanceTimersByTimeAsync(15_000));
      expect(audit).toHaveBeenCalledTimes(2);
      fireEvent.click(screen.getByRole('button', { name: /Audit log/ }));
      await act(() => vi.advanceTimersByTimeAsync(60_000));
      expect(audit).toHaveBeenCalledTimes(2);
      fireEvent.click(screen.getByRole('button', { name: /Audit log/ }));
      await act(() => vi.advanceTimersByTimeAsync(0));
      expect(audit).toHaveBeenCalledTimes(3);
      await act(() => vi.advanceTimersByTimeAsync(15_000));
      expect(audit).toHaveBeenCalledTimes(4);
    } finally {
      vi.useRealTimers();
    }
  });
  it('tells staff when the journal is behind', async () => {
    vi.spyOn(api, 'audit').mockResolvedValue({ ...page, behind: 3, problem: 'no space left' });
    show(<AuditLog />);
    expect(await screen.findByRole('alert')).toHaveTextContent(/3 entries are not in the journal file yet.*no space left/);
  });
});

describe('LogViewer', () => {
  const m = { id: 'h-1', sends_logs: true, logs: [{ name: 'worker', bytes: 2000, last: null }, { name: 'zygote', bytes: 10, last: null }] } as unknown as Machine;
  const line = (text: string) => ({ time: '2026-05-01T12:00:00Z', text });
  const answer = (...pages: LogPage[]) => {
    const logs = vi.spyOn(api, 'logs').mockImplementation((_, __, signal) => new Promise((_, reject) => signal?.addEventListener('abort', () => reject(new Error('aborted')))));
    for (const p of pages) logs.mockResolvedValueOnce(p);
    return logs;
  };
  it('shows lines as text, and gaps', async () => {
    answer({ lines: [line('<img src=x>'), { ...line(''), missing: 12 }, { ...line(''), restarted: true }], newer: '1.9' });
    show(<LogViewer machine={m} />);
    expect(await screen.findByText('<img src=x>')).toBeInTheDocument();
    expect(screen.getByText('12 lines are missing here')).toBeInTheDocument();
    expect(screen.getByText(/restarted here/)).toBeInTheDocument();
  });
  it('follows from where it was, and stops', async () => {
    const logs = answer({ lines: [line('one')], newer: '1.5' }, { lines: [line('two')], newer: '1.9' });
    show(<LogViewer machine={m} />);
    await screen.findByText('one');
    fireEvent.click(screen.getByLabelText('Follow'));
    expect(await screen.findByText('two')).toBeInTheDocument();
    await waitFor(() => expect(logs).toHaveBeenCalledTimes(3));
    expect(Object.fromEntries(logs.mock.lastCall![1])).toEqual({ source: 'worker', after: '1.9', wait: '1' });
    fireEvent.click(screen.getByLabelText('Follow'));
    expect(logs.mock.lastCall![2]!.aborted).toBe(true);
  });
  it('stops following while its section is closed, and goes on from where it was', async () => {
    const logs = answer({ lines: [line('one')], newer: '1.5' });
    show(
      <Section title="Logs">
        <LogViewer machine={m} />
      </Section>,
    );
    await screen.findByText('one');
    fireEvent.click(screen.getByLabelText('Follow'));
    await waitFor(() => expect(logs).toHaveBeenCalledTimes(2));
    fireEvent.click(screen.getByRole('button', { name: /^Logs/ }));
    expect(logs.mock.lastCall![2]!.aborted).toBe(true);
    expect(logs).toHaveBeenCalledTimes(2);
    fireEvent.click(screen.getByRole('button', { name: /^Logs/ }));
    expect(screen.getByLabelText('Follow')).toBeChecked();
    await waitFor(() => expect(logs).toHaveBeenCalledTimes(3));
    expect(Object.fromEntries(logs.mock.lastCall![1])).toEqual({ source: 'worker', after: '1.5', wait: '1' });
    expect(screen.getByText('one')).toBeVisible();
  });
  it('goes back, and changes the source', async () => {
    const logs = answer({ lines: [line('two')], older: '1.5', newer: '1.9' }, { lines: [line('one')], newer: '1.9' }, { lines: [], newer: '' });
    show(<LogViewer machine={m} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Show older lines' }));
    await screen.findByText('one');
    expect(logs.mock.lastCall![1].get('before')).toBe('1.5');
    expect(screen.queryByRole('button', { name: 'Show older lines' })).toBeNull();
    fireEvent.change(screen.getByLabelText('Log'), { target: { value: 'zygote' } });
    expect(await screen.findByText('The log is empty.')).toBeInTheDocument();
    expect(window.location.search).toBe('?log-source=zygote');
    expect(screen.getByRole('link', { name: 'Download' })).toHaveAttribute('href', '/web/v1/machines/h-1/logs/download?source=zygote');
  });
  it('says that the owner turned the logs off', () => {
    show(<LogViewer machine={{ ...m, sends_logs: false, logs: [] }} />);
    expect(screen.getByText(/owner turned off log sending/)).toBeInTheDocument();
    expect(screen.queryByText(/sent no logs yet/)).toBeNull();
  });
  it('holds a limited number of lines, and knows where they start', () => {
    let s = addLines({ parts: [], newer: '', next: 0, loaded: false }, { kind: 'first', after: '', page: { lines: [line('first')], newer: '1.1' } });
    for (let i = 1; i <= 12; i++) s = addLines(s, { kind: 'newer', after: `1.${i}`, page: { lines: Array(500).fill(line('x')), newer: `1.${i + 1}` } });
    expect(s.parts).toHaveLength(10);
    expect(s.parts[0].before).toBe('1.3');
  });
});

describe('WindowsReports', () => {
  const reports: Machine['distress'] = Array.from({ length: 12 }, (_, i) => ({
    at: new Date(Date.UTC(2026, 11, 1, 6) + i * 3 * 3600_000).toISOString(),
    made_at: '',
    problem: i === 11 ? 'The distribution does not start' : `problem ${i}`,
    log: i === 11 ? ['wsl: error 1', 'wsl: error 2'] : [],
  }));
  const problems = () => screen.getAllByRole('row').slice(1).map((r) => within(r).getAllByRole('cell')[1].lastChild?.textContent);

  it('puts the newest first, and shows its log', () => {
    show(<WindowsReports reports={reports} />);
    expect(problems()[0]).toBe('The distribution does not start');
    const row = screen.getAllByRole('row')[1];
    expect(within(row).getByText('2 lines')).toBeInTheDocument();
    expect(within(row).getByText(/wsl: error 1\s+wsl: error 2/)).toBeInTheDocument();
  });
  it('filters by day and finds words in the log', async () => {
    show(<WindowsReports reports={reports} />);
    fireEvent.change(screen.getByLabelText('Day'), { target: { value: '2026-12-01' } });
    expect(screen.getByRole('status')).toHaveTextContent('6 of 12');
    expect(window.location.search).toBe('?windows-day=2026-12-01');
    fireEvent.change(screen.getByLabelText('Day'), { target: { value: '' } });
    fireEvent.change(screen.getByLabelText('Find'), { target: { value: 'error 2' } });
    await waitFor(() => expect(problems()).toEqual(['The distribution does not start']));
  });
});
