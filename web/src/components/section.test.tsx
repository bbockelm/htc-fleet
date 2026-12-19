import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { Section } from './ui';

describe('Section', () => {
  it('opens and closes, and renders nothing while closed', () => {
    render(
      <Section title="Logs" hint="ep, guard" open={false}>
        <p>lines</p>
      </Section>,
    );
    const button = screen.getByRole('button', { name: /Logs/ });
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByText('lines')).toBeNull();
    expect(screen.getByRole('region', { name: 'Logs' })).toHaveTextContent('ep, guard');
    fireEvent.click(button);
    expect(button).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByText('lines')).toBeVisible();
  });
});
