import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { useEffect } from 'react';
import { Section } from './ui';

describe('Section', () => {
  it('opens and closes, and renders nothing until first opened', () => {
    const made = vi.fn();
    function Lines() {
      useEffect(made, []);
      return <p>lines</p>;
    }
    render(
      <Section title="Logs" hint="ep, guard" open={false}>
        <Lines />
      </Section>,
    );
    const button = screen.getByRole('button', { name: /Logs/ });
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByText('lines')).toBeNull();
    expect(made).not.toHaveBeenCalled();
    expect(screen.getByRole('region', { name: 'Logs' })).toHaveTextContent('ep, guard');
    fireEvent.click(button);
    expect(button).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByText('lines')).toBeVisible();
    expect(made).toHaveBeenCalledTimes(1);
  });

  it('keeps what was typed when it is closed and opened again', () => {
    render(
      <Section title="Machine details">
        <label>
          Name <input />
        </label>
      </Section>,
    );
    const button = screen.getByRole('button', { name: /Machine details/ });
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'lab-7' } });
    fireEvent.click(button);
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(screen.getByLabelText('Name')).not.toBeVisible();
    fireEvent.click(button);
    expect(screen.getByLabelText('Name')).toHaveValue('lab-7');
  });
});
