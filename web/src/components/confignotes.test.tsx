import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { ConfigNotes } from './ConfigNotes';
import { stateName } from './ui';

describe('ConfigNotes', () => {
  it('lists each warning', () => {
    render(<ConfigNotes notes={['releases/a.json: release a 1 cannot be sent to machines: the endorsement of key k expired on 2027-01-01', 'the endorsement of key j expires on 2027-02-01, in 10 days']} />);
    expect(screen.getByText('Warnings about the configuration')).toBeInTheDocument();
    const items = screen.getAllByRole('listitem').map((li) => li.textContent);
    expect(items).toHaveLength(2);
    expect(items[0]).toContain('cannot be sent to machines');
  });

  it('names the state of a machine that was told to stop', () => {
    expect(stateName('stopped')).toBe('Stopped');
  });

  it('names the state of a machine that its pool lacks', () => {
    expect(stateName('not-in-pool')).toBe('Not in pool');
  });
});
