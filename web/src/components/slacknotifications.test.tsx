import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api, ApiError } from '@/lib/api';
import { SlackNotifications } from './SlackNotifications';

const show = (ui: React.ReactNode) => render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>{ui}</QueryClientProvider>);
const on = { on: true, sent_at: null, failed_at: null };
afterEach(() => vi.restoreAllMocks());

describe('SlackNotifications', () => {
  it('says when they are off', () => {
    show(<SlackNotifications n={{ on: false, sent_at: null, failed_at: null }} />);
    expect(screen.getByText(/^Off\./)).toBeInTheDocument();
    expect(screen.queryByText('Last sent')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Send a test message' })).toBeNull();
  });

  it('shows the last delivery and the last failure', () => {
    const { container } = show(
      <SlackNotifications n={{ on: true, sent_at: '2026-12-01T10:00:00Z', failed_at: '2026-12-01T11:00:00Z', problem: 'the webhook answered 404 no_service' }} />,
    );
    expect(screen.getByText('Last sent')).toBeInTheDocument();
    expect(container.textContent).toContain('the webhook answered 404 no_service');
    expect(container.querySelector('.text-bad')).not.toBeNull();
  });

  it('shows a failure that a later delivery followed as past', () => {
    const { container } = show(<SlackNotifications n={{ on: true, sent_at: '2026-12-01T12:00:00Z', failed_at: '2026-12-01T11:00:00Z', problem: 'x' }} />);
    expect(container.querySelector('.text-bad')).toBeNull();
    expect(screen.getByText('Last failure')).toBeInTheDocument();
  });

  it('sends a test message and says that it was sent', async () => {
    const send = vi.spyOn(api, 'testNotification').mockResolvedValue({ sent: true });
    show(<SlackNotifications n={on} />);
    fireEvent.click(screen.getByRole('button', { name: 'Send a test message' }));
    expect(await screen.findByText(/^Sent\./)).toBeInTheDocument();
    expect(send).toHaveBeenCalledTimes(1);
  });

  it('says why a test message was not sent', async () => {
    vi.spyOn(api, 'testNotification').mockResolvedValue({ sent: false, problem: 'Slack refused the message: 404 no_service.' });
    show(<SlackNotifications n={on} />);
    fireEvent.click(screen.getByRole('button', { name: 'Send a test message' }));
    expect(await screen.findByText('Not sent. Slack refused the message: 404 no_service.')).toHaveClass('text-bad');
  });

  it('says when it is too soon for another', async () => {
    vi.spyOn(api, 'testNotification').mockRejectedValue(new ApiError(429, 'too_soon', 'A test message was sent a moment ago. Try again in a few seconds.'));
    show(<SlackNotifications n={on} />);
    fireEvent.click(screen.getByRole('button', { name: 'Send a test message' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('A test message was sent a moment ago.');
  });
});
