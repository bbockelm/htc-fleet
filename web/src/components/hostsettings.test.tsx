import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { HostSettings } from './HostSettings';

describe('HostSettings', () => {
  it('says where each setting comes from', () => {
    render(
      <HostSettings
        settings={{
          origins: [
            { name: 'allow', from: 'from /etc/htc-zygote/config.json (replaces the built-in policy)' },
            { name: 'service', from: 'from htc-zygote install' },
          ],
          allow: { images: ['ghcr.io/x/'], binds: [{ path: '/run/htc-ep', writable: true }] },
        }}
      />,
    );
    expect(screen.getByText('allow').nextElementSibling).toHaveTextContent('from /etc/htc-zygote/config.json (replaces the built-in policy)');
    expect(screen.getByText('service').nextElementSibling).toHaveTextContent('from htc-zygote install');
    expect(screen.getByText('What it allows').parentElement).toHaveTextContent('/run/htc-ep');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('names what its allow lacks', () => {
    render(<HostSettings settings={{ origins: [], allow: null, allow_lacks: 'binds: /var/lib/htc-ep (writable)' }} />);
    expect(screen.getByRole('alert')).toHaveTextContent('binds: /var/lib/htc-ep (writable)');
    expect(screen.queryByText('What it allows')).toBeNull();
  });

  it('says when the policy was too large to report', () => {
    render(<HostSettings settings={{ origins: [], allow: null, allow_left_out: true }} />);
    expect(screen.getByText('Its allow policy is too large to report.')).toBeInTheDocument();
    expect(screen.queryByText('What it allows')).toBeNull();
  });
});
