import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { SlackNotifications } from './SlackNotifications';

describe('SlackNotifications', () => {
  it('says when they are off', () => {
    render(<SlackNotifications n={{ on: false, sent_at: null, failed_at: null }} />);
    expect(screen.getByText(/^Off\./)).toBeInTheDocument();
    expect(screen.queryByText('Last sent')).toBeNull();
  });

  it('shows the last delivery and the last failure', () => {
    const { container } = render(
      <SlackNotifications n={{ on: true, sent_at: '2026-12-01T10:00:00Z', failed_at: '2026-12-01T11:00:00Z', problem: 'the webhook answered 404 no_service' }} />,
    );
    expect(screen.getByText('Last sent')).toBeInTheDocument();
    expect(container.textContent).toContain('the webhook answered 404 no_service');
    expect(container.querySelector('.text-bad')).not.toBeNull();
  });

  it('shows a failure that a later delivery followed as past', () => {
    const { container } = render(<SlackNotifications n={{ on: true, sent_at: '2026-12-01T12:00:00Z', failed_at: '2026-12-01T11:00:00Z', problem: 'x' }} />);
    expect(container.querySelector('.text-bad')).toBeNull();
    expect(screen.getByText('Last failure')).toBeInTheDocument();
  });
});
