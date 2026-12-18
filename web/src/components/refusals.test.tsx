import { render, screen, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import type { Refusal } from '@/lib/api';
import { Refusals } from './Refusals';

vi.mock('next/navigation', () => ({ useSearchParams: () => new URLSearchParams() }));

const refusal = (more: Partial<Refusal>): Refusal => ({ id: 'h-1', label: 'one', commit: 'a'.repeat(40), reason: 'no', rolled_back: false, reported_at: null, ...more });

describe('Refusals', () => {
  it('names the commit that gave each machine its configuration', () => {
    render(
      <Refusals
        live={'a'.repeat(40)}
        list={[
          refusal({ reason: 'guard: writing to /run/htc-ep is not allowed' }),
          refusal({ id: 'h-2', label: 'two', commit: 'b'.repeat(40), reason: 'exit 1', rolled_back: true }),
          refusal({ id: 'h-3', label: 'three', commit: '' }),
        ]}
      />,
    );
    const rows = screen.getAllByRole('row').slice(1);
    const text = Object.fromEntries(rows.map((r) => [within(r).getByRole('link').textContent, r.textContent]));
    expect(text.one).toContain('this commit');
    expect(text.one).toContain('/run/htc-ep is not allowed');
    expect(text.two).toContain('b'.repeat(12));
    expect(text.two).not.toContain('b'.repeat(13));
    expect(text.two).toContain('Rolled back: exit 1');
    expect(text.three).toContain('unknown');
    expect(screen.getByRole('link', { name: 'one' })).toHaveAttribute('href', '/machines/h-1');
  });
});
