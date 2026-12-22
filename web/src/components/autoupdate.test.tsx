import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api, type Agent, type Machine } from '@/lib/api';
import { AutoUpdate } from './AutoUpdate';

const agent: Agent = { version: 'v1.2.2', current: false, offered: 'v1.2.3', updates: 'package', text: '' };
const machine = (more: Partial<Machine>) => ({ id: 'h-mac', agent, ...more }) as unknown as Machine;
const show = (m: Machine) =>
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <AutoUpdate machine={m} />
    </QueryClientProvider>,
  );

describe('AutoUpdate', () => {
  afterEach(() => vi.restoreAllMocks());

  it('turns automatic updates on for a Mac', async () => {
    const set = vi.spyOn(api, 'setAutoUpdate').mockResolvedValue(undefined);
    show(machine({ auto_update: { on: false, blocked: false, local: false } }));
    const box = screen.getByRole('checkbox', { name: 'Update automatically' });
    expect(box).not.toBeChecked();
    expect(screen.getByText('Off. Install each new version by hand.')).toBeInTheDocument();
    fireEvent.click(box);
    await waitFor(() => expect(set).toHaveBeenCalledWith('h-mac', true));
  });

  it('turns them off, and shows the last update', async () => {
    const set = vi.spyOn(api, 'setAutoUpdate').mockResolvedValue(undefined);
    show(
      machine({
        auto_update: { on: true, blocked: false, local: false },
        agent: { ...agent, updates: 'package-on', last: { version: 'v1.2.2', time: '2026-12-20T10:00:00Z' } },
      }),
    );
    expect(screen.getByText('The machine installs each new version itself.')).toBeInTheDocument();
    expect(screen.getByText(/Last updated itself to v1\.2\.2 on/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('checkbox', { name: 'Update automatically' }));
    await waitFor(() => expect(set).toHaveBeenCalledWith('h-mac', false));
  });

  it('turns them on for a Linux machine whose htc-zygote is a package', async () => {
    const set = vi.spyOn(api, 'setAutoUpdate').mockResolvedValue(undefined);
    show(machine({ id: 'h-pc', auto_update: { on: false, blocked: false, local: false }, agent: { ...agent, package: true } }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'Update automatically' }));
    await waitFor(() => expect(set).toHaveBeenCalledWith('h-pc', true));
  });

  it('says when the machine’s own settings forbid it', () => {
    show(machine({ auto_update: { on: true, blocked: true, local: false } }));
    expect(screen.getByRole('checkbox', { name: 'Update automatically' })).toBeChecked();
    expect(screen.getByText('This machine’s own settings keep it from updating itself, whatever is chosen here.')).toBeInTheDocument();
  });

  it('says when the machine’s own settings turn it on', () => {
    show(machine({ auto_update: { on: false, blocked: false, local: true } }));
    expect(screen.getByText('This machine’s own settings have it install each new version itself, whatever is chosen here.')).toBeInTheDocument();
  });

  it('shows the refusal from the service', async () => {
    vi.spyOn(api, 'setAutoUpdate').mockRejectedValue(new Error('This machine cannot be set to update itself here.'));
    show(machine({ auto_update: { on: false, blocked: false, local: false } }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'Update automatically' }));
    expect(await screen.findByText(/This machine cannot be set to update itself here/)).toBeInTheDocument();
  });

  it('is not there for other machines', () => {
    const { container } = show(machine({}));
    expect(container).toBeEmptyDOMElement();
  });
});
