import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api, type Agent, type Machine } from '@/lib/api';
import { AgentUpdates } from './AgentUpdates';

const agent: Agent = { version: 'v1.2.2', current: false, offered: 'v1.2.3', updates: 'on', text: 'Queued for the update to v1.2.3.' };
const machine = (more: Partial<Machine>) => ({ id: 'h-mac', agent, may_update_now: false, ...more }) as unknown as Machine;
const show = (m: Machine) =>
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <AgentUpdates machine={m} />
    </QueryClientProvider>,
  );

describe('AgentUpdates', () => {
  afterEach(() => vi.restoreAllMocks());

  it('offers the update now', async () => {
    const now = vi.spyOn(api, 'updateNow').mockResolvedValue(undefined);
    show(machine({ may_update_now: true }));
    expect(screen.getByText('Queued for the update to v1.2.3.')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Update now' }));
    await waitFor(() => expect(now).toHaveBeenCalledWith('h-mac'));
  });

  it('shows the text alone when the update cannot be offered now', () => {
    show(machine({ agent: { ...agent, text: 'Offered the update to v1.2.3.' } }));
    expect(screen.getByText('Offered the update to v1.2.3.')).toBeInTheDocument();
    expect(screen.queryByRole('button')).not.toBeInTheDocument();
  });

  it('shows the refusal from the service', async () => {
    vi.spyOn(api, 'updateNow').mockRejectedValue(new Error('The update is stopped.'));
    show(machine({ may_update_now: true }));
    fireEvent.click(screen.getByRole('button', { name: 'Update now' }));
    expect(await screen.findByText('The update is stopped.')).toBeInTheDocument();
  });
});
