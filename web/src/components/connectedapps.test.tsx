import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api, type ConnectedApp, type Session } from '@/lib/api';
import { ConnectedApps } from './ConnectedApps';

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

const session = (staff: boolean, apps = true): Session => ({ signed_in: true, name: 'Olive', staff, may_enroll: true, provider: 'idp', version: 'v1', apps });
const olive = { principal: 'https://idp.example.org,olive', name: 'Olive' };
const otto = { principal: 'https://idp.example.org,otto', name: 'Otto' };
const app = (id: string, name: string, person = olive, staff = false): ConnectedApp => ({
  id,
  app: name,
  client_id: 'https://claude.ai/oauth/claude-code-client-metadata',
  client_host: 'claude.ai',
  person,
  approved_at: '2026-12-01T08:00:00Z',
  used_at: '2026-12-20T08:00:00Z',
  ends_at: '2027-01-03T08:00:00Z',
  staff,
});

function show(staff: boolean, apps: (everyone: boolean) => ConnectedApp[], on = true) {
  vi.spyOn(api, 'session').mockResolvedValue(session(staff, on));
  const list = vi.spyOn(api, 'connectedApps').mockImplementation(async (everyone) => apps(everyone));
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ConnectedApps />
    </QueryClientProvider>,
  );
  return list;
}

beforeEach(() => act(() => window.history.replaceState(null, '', '/apps')));
afterEach(() => vi.restoreAllMocks());

describe('ConnectedApps', () => {
  it("lists the person's apps, and says which see every machine", async () => {
    const list = show(false, () => [app('a', 'Claude Code'), app('b', 'Claude', olive, true)]);
    expect(await screen.findByText('Claude Code')).toBeInTheDocument();
    expect(screen.getByText('Sees every machine')).toBeInTheDocument();
    expect(screen.queryByRole('columnheader', { name: /Person/ })).toBeNull();
    expect(screen.queryByLabelText("Show everyone's apps")).toBeNull();
    expect(list).toHaveBeenCalledWith(false);
  });

  it('removes an app after asking', async () => {
    // jsdom has no modal dialogs.
    HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) {
      this.setAttribute('open', '');
    };
    const revoke = vi.spyOn(api, 'revokeApp').mockResolvedValue({});
    show(false, () => [app('a', 'Claude Code')]);
    fireEvent.click(await screen.findByRole('button', { name: 'Remove' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Remove Claude Code?')).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(revoke).toHaveBeenCalledWith('a'));
  });

  it("lets staff see everyone's apps, with whose they are", async () => {
    const list = show(true, (everyone) => (everyone ? [app('a', 'Claude Code'), app('c', 'Claude', otto)] : [app('a', 'Claude Code')]));
    fireEvent.click(await screen.findByLabelText("Show everyone's apps"));
    expect(await screen.findByRole('columnheader', { name: /Person/ })).toBeInTheDocument();
    expect(await screen.findByText('Otto')).toBeInTheDocument();
    expect(list).toHaveBeenCalledWith(true);
  });

  it('says when there are none', async () => {
    show(false, () => []);
    expect(await screen.findByText('You have not connected an app.')).toBeInTheDocument();
  });

  it('says so when the fleet has no apps, without asking for them', async () => {
    const list = show(true, () => [], false);
    expect(await screen.findByText(/This fleet has no connected apps/)).toBeInTheDocument();
    expect(screen.queryByLabelText("Show everyone's apps")).toBeNull();
    expect(list).not.toHaveBeenCalled();
  });
});
