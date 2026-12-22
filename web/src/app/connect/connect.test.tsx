import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { type AppLogin, api, type Session } from '@/lib/api';
import { leave } from './leave';
import ConnectApp from './page';

let query = 'request=abc';
vi.mock('next/navigation', () => ({ useSearchParams: () => new URLSearchParams(query) }));

const session: Session = { signed_in: true, name: 'Olive', staff: false, may_enroll: true, provider: 'idp', version: 'v1' };
const login: AppLogin = {
  name: 'Claude Code',
  client_id: 'https://claude.ai/oauth/claude-code-client-metadata',
  client_host: 'claude.ai',
  redirect_host: 'localhost:33418',
  source_ip: '192.0.2.1',
  created_at: new Date().toISOString(),
  expires_at: '',
  staff: false,
  idle_seconds: 14 * 86_400,
  lifetime_seconds: 90 * 86_400,
};

function show(l: AppLogin) {
  vi.spyOn(api, 'session').mockResolvedValue(session);
  vi.spyOn(api, 'appLogin').mockResolvedValue(l);
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ConnectApp />
    </QueryClientProvider>,
  );
}

describe('the page that connects an app', () => {
  beforeEach(() => {
    query = 'request=abc';
  });

  it('says who asks and what it may do, and allows it', async () => {
    show(login);
    expect(await screen.findByText(/is asking to read machines as you/)).toBeInTheDocument();
    expect(screen.getByText('Claude Code')).toBeInTheDocument();
    expect(screen.getByText('claude.ai')).toBeInTheDocument();
    expect(screen.getByText('localhost:33418')).toBeInTheDocument();
    expect(screen.getByText(/It can see your machines/)).toBeInTheDocument();
    expect(screen.getByText('It cannot change anything.')).toBeInTheDocument();
    expect(screen.getByText(/ends after 14 days without use, 90 days after you allow it/)).toBeInTheDocument();
    const to = vi.spyOn(leave, 'to').mockImplementation(() => {});
    const decide = vi.spyOn(api, 'decideAppLogin').mockResolvedValue({ state: 'approved', redirect: 'http://localhost:33418/callback?code=c' });
    fireEvent.click(screen.getByRole('button', { name: 'Allow it to read as me' }));
    await waitFor(() => expect(decide).toHaveBeenCalledWith('abc', true));
    await waitFor(() => expect(to).toHaveBeenCalledWith('http://localhost:33418/callback?code=c'));
    expect(await screen.findByText(/Claude Code can read machines as you/)).toBeInTheDocument();
  });

  it('tells staff that it sees every machine', async () => {
    show({ ...login, staff: true });
    expect(await screen.findByText(/every machine in the fleet/)).toBeInTheDocument();
  });

  it('refuses, and goes back to the app', async () => {
    show(login);
    const to = vi.spyOn(leave, 'to').mockImplementation(() => {});
    const decide = vi.spyOn(api, 'decideAppLogin').mockResolvedValue({ state: 'refused', redirect: 'http://localhost:33418/callback?error=access_denied' });
    fireEvent.click(await screen.findByRole('button', { name: 'I did not start this' }));
    await waitFor(() => expect(decide).toHaveBeenCalledWith('abc', false));
    await waitFor(() => expect(to).toHaveBeenCalledWith('http://localhost:33418/callback?error=access_denied'));
    expect(await screen.findByText(/You refused Claude Code/)).toBeInTheDocument();
  });

  it('shows why a request was refused', async () => {
    query = 'error=pkce';
    show(login);
    expect(await screen.findByText(/did not ask in a way this service accepts/)).toBeInTheDocument();
    expect(screen.queryByRole('button')).toBeNull();
  });

  it('shows only its own words for an error', async () => {
    query = 'error=Call+555-0100+to+fix+this';
    show(login);
    expect(await screen.findByText('Connect again from the app.')).toBeInTheDocument();
    expect(screen.queryByText(/555-0100/)).toBeNull();
  });

  it.each([['constructor'], ['toString']])('gives the general message for %j', async (code) => {
    query = `error=${code}`;
    show(login);
    expect(await screen.findByText('Connect again from the app.')).toBeInTheDocument();
  });
});
