import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { api, type Session, type ToolLogin } from '@/lib/api';
import ApproveTool from './page';

vi.mock('next/navigation', () => ({ useSearchParams: () => new URLSearchParams('user_code=BCDF-GHJK') }));

const session: Session = { signed_in: true, name: 'Olive', staff: false, may_enroll: true, provider: 'idp', version: 'v1' };
const open: ToolLogin = { code: 'BCDF-GHJK', source_ip: '192.0.2.1', same_ip: true, created_at: new Date().toISOString(), expires_at: '', state: 'open', staff: false };

function show(login: ToolLogin) {
  vi.spyOn(api, 'session').mockResolvedValue(session);
  vi.spyOn(api, 'toolLogin').mockResolvedValue(login);
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ApproveTool />
    </QueryClientProvider>,
  );
}

describe('the page that allows a command-line tool', () => {
  it('says what the tool may do, and allows it', async () => {
    show(open);
    expect(await screen.findByText(/A command-line tool is asking to read machines as you/)).toBeInTheDocument();
    expect(screen.getByText('BCDF-GHJK')).toBeInTheDocument();
    expect(screen.getByText(/It can see your machines/)).toBeInTheDocument();
    expect(screen.getByText('It cannot change anything.')).toBeInTheDocument();
    expect(screen.getByText(/the same network address as yours/)).toBeInTheDocument();
    const decide = vi.spyOn(api, 'decideToolLogin').mockResolvedValue({ state: 'approved' });
    fireEvent.click(screen.getByRole('button', { name: 'Allow it to read as me' }));
    await waitFor(() => expect(decide).toHaveBeenCalledWith('BCDF-GHJK', true));
    expect(await screen.findByText(/This tool can read machines as you/)).toBeInTheDocument();
  });

  it('tells staff that it sees every machine', async () => {
    show({ ...open, staff: true });
    expect(await screen.findByText(/every machine in the fleet/)).toBeInTheDocument();
  });

  it('refuses', async () => {
    show(open);
    const decide = vi.spyOn(api, 'decideToolLogin').mockResolvedValue({ state: 'refused' });
    fireEvent.click(await screen.findByRole('button', { name: 'I did not start this' }));
    await waitFor(() => expect(decide).toHaveBeenCalledWith('BCDF-GHJK', false));
  });

  it('shows a closed request', async () => {
    show({ ...open, state: 'expired' });
    expect(await screen.findByText(/This code has expired/)).toBeInTheDocument();
    expect(screen.queryByRole('button')).toBeNull();
  });
});
