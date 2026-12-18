import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api, type Machine, type ProfileChange } from '@/lib/api';
import { ProfileForm } from './ProfileForm';

afterEach(() => vi.restoreAllMocks());

const machine = { id: 'h-1', profile: 'default', profiles: ['default', 'binding'], profile_description: '' } as unknown as Machine;
const change: ProfileChange = { profile: 'binding', description: '', from: 'r 1', to: 'r 2', values: [], problems: [], waiting: [], unused: [] };

describe('ProfileForm', () => {
  it('says when the machine would keep its configuration', async () => {
    const held = 'its allow settings in /etc/htc-zygote/config.json refuse r 2: main: writing to /run/htc-ep is not allowed';
    vi.spyOn(api, 'previewProfile').mockResolvedValue({ ...change, held });
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <ProfileForm machine={machine} />
      </QueryClientProvider>,
    );
    fireEvent.change(screen.getByLabelText('Profile'), { target: { value: 'binding' } });
    const notice = await screen.findByRole('alert');
    expect(notice).toHaveTextContent('It would keep its current configuration:');
    expect(notice).toHaveTextContent(held);
    expect(screen.getByRole('button', { name: 'Change the profile' })).toBeEnabled();
  });

  it('says nothing of it otherwise', async () => {
    vi.spyOn(api, 'previewProfile').mockResolvedValue(change);
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <ProfileForm machine={machine} />
      </QueryClientProvider>,
    );
    fireEvent.change(screen.getByLabelText('Profile'), { target: { value: 'binding' } });
    await screen.findByText('It would switch from r 1 to r 2.');
    expect(screen.queryByRole('alert')).toBeNull();
  });
});
