import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { Component, type ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Machine } from '@/lib/api';
import { shortImage } from '@/lib/format';
import linux from '@/testdata/machines/linux.json';
import mac from '@/testdata/machines/mac.json';
import wsl from '@/testdata/machines/wsl.json';
import { MachinePage } from './MachinePage';

// What the service answers, by path, for a machine of each kind, from
// TestMachinePages in internal/fleetd/server.
const pages: Record<string, Record<string, unknown>> = { linux, mac, wsl };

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
  return {
    useParams: () => ({ id: '_' }),
    usePathname: () => window.location.pathname,
    useSearchParams: () => new URLSearchParams(useSyncExternalStore(subscribe, () => window.location.search)),
    useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  };
});

// Caught keeps what the page threw, which would otherwise only be logged.
class Caught extends Component<{ children: ReactNode; onError: (e: Error) => void }, { failed: boolean }> {
  state = { failed: false };
  static getDerivedStateFromError() {
    return { failed: true };
  }
  componentDidCatch(e: Error) {
    this.props.onError(e);
  }
  render() {
    return this.state.failed ? null : this.props.children;
  }
}

let asked: string[] = [];
let unknown: string[] = [];

beforeEach(() => {
  asked = [];
  unknown = [];
});
afterEach(() => vi.unstubAllGlobals());

// serve answers the page's requests from what the service answered for the machine.
function serve(answers: Record<string, unknown>) {
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const { pathname } = new URL(input, 'https://fleet.example.org');
    const path = pathname.replace(/^\/web\/v1/, '');
    asked.push(`${init?.method ?? 'GET'} ${path}`);
    if ((init?.method ?? 'GET') === 'GET' && path in answers) return Response.json(answers[path]);
    unknown.push(`${init?.method ?? 'GET'} ${input}`);
    return Response.json({ error: 'not_found', message: 'Not in the test.' }, { status: 404 });
  });
}

describe.each(Object.keys(pages))('the page of a %s machine, as the service gives it', (kind) => {
  it('shows every section without an error', async () => {
    const answers = pages[kind];
    const m = answers[`/machines/${kind}`] as Machine;
    serve(answers);
    act(() => window.history.replaceState(null, '', `/machines/${kind}`));
    const errors: Error[] = [];
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <Caught onError={(e) => errors.push(e)}>
          <MachinePage />
        </Caught>
      </QueryClientProvider>,
    );
    await waitFor(() => expect(errors.length > 0 || screen.queryByRole('heading', { level: 1, name: m.label }) !== null).toBe(true));
    expect(errors.map(String)).toEqual([]);

    // Every section open, as a person may open them.
    for (const b of screen.getAllByRole('button', { expanded: false })) fireEvent.click(b);
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(errors.map(String)).toEqual([]);
    expect(unknown).toEqual([]);
    expect(asked).toContain(`GET /machines/${kind}`);

    expect(screen.getByText(m.state.text)).toBeInTheDocument();
    const release = within(screen.getByRole('region', { name: 'Release and components' }));
    for (const c of m.components) {
      const item = within(release.getByText(c.name, { selector: 'span' }).closest('li')!);
      expect(item.getByText(c.state)).toBeInTheDocument();
      expect(item.getByText(c.image ? shortImage(c.image) : c.program!)).toBeInTheDocument();
      if (c.error) expect(item.getByText(c.error)).toBeInTheDocument();
    }
    if (m.distress.length > 0) {
      const reports = within(screen.getByRole('region', { name: 'Reports from Windows' }));
      for (const d of m.distress) expect(reports.getByText(d.problem)).toBeInTheDocument();
    }
    const software = within(screen.getByRole('region', { name: 'Software running' }));
    for (const c of m.rendered) {
      const facts = within(software.getByText(c.name, { selector: 'summary' }).closest('details')!);
      expect(facts.getByText(c.program || c.image, { selector: 'code' })).toBeInTheDocument();
    }
  });
});
