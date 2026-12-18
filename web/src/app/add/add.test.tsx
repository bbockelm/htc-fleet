import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { api, type Session, type ZygotePackage } from '@/lib/api';
import { packageSteps, quote } from '@/lib/install';
import AddMachine from './page';

vi.mock('next/navigation', () => ({ useRouter: () => ({ push: vi.fn() }) }));

const service = 'https://fleet.example.org';
const sum = (c: string) => c.repeat(64);
const pkg = (format: 'deb' | 'rpm', arch: string, name: string, c: string): ZygotePackage => ({
  name,
  format,
  arch,
  version: '1.2.3-1',
  sha256: sum(c),
  url: `${service}/download/packages/${name}`,
});
const packages = [
  pkg('deb', 'amd64', 'htc-zygote_1.2.3-1_amd64.deb', 'a'),
  pkg('deb', 'arm64', 'htc-zygote_1.2.3-1_arm64.deb', 'b'),
  pkg('rpm', 'amd64', 'htc-zygote-1.2.3-1.x86_64.rpm', 'c'),
  pkg('rpm', 'arm64', 'htc-zygote-1.2.3-1.aarch64.rpm', 'd'),
];
const base: Session = { signed_in: true, name: 'Olive', staff: false, may_enroll: true, provider: 'idp', version: 'v1', service };
const script = `curl -fsSL ${service}/install.sh | sh`;

function show(session: Session) {
  vi.spyOn(api, 'session').mockResolvedValue(session);
  render(
    <QueryClientProvider client={new QueryClient()}>
      <AddMachine />
    </QueryClientProvider>,
  );
}

const commands = () => screen.queryAllByRole('listitem').map((li) => li.querySelector('pre')?.textContent);

describe('the Add a machine page', () => {
  it('offers the installer first, and the packages beside it', async () => {
    show({ ...base, install: script, arches: ['amd64', 'arm64'], packages });
    expect(await screen.findByText(script)).toBeInTheDocument();
    expect(screen.getByRole('radio', { name: 'One-line installer' })).toBeChecked();
    expect(screen.getByText(/64-bit Intel or AMD, or ARM processor/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('radio', { name: 'Debian or Ubuntu (.deb)' }));
    expect(screen.queryByText(script)).not.toBeInTheDocument();
    expect(screen.getByRole('radio', { name: 'x86_64 (Intel or AMD)' })).toBeChecked();
    expect(commands()).toEqual([
      `curl -fLO ${service}/download/packages/htc-zygote_1.2.3-1_amd64.deb\necho '${sum('a')}  htc-zygote_1.2.3-1_amd64.deb' | sha256sum -c`,
      'sudo apt install ./htc-zygote_1.2.3-1_amd64.deb',
      `sudo htc-zygote install -service ${service} -release-keys /usr/share/htc-zygote/release-keys`,
      'sudo htc-zygote enroll',
    ]);

    fireEvent.click(screen.getByRole('radio', { name: 'ARM (aarch64)' }));
    expect(commands()[1]).toBe('sudo apt install ./htc-zygote_1.2.3-1_arm64.deb');
    expect(commands()[0]).toContain(sum('b'));

    fireEvent.click(screen.getByRole('radio', { name: 'RHEL, Fedora or Rocky (.rpm)' }));
    expect(screen.getByRole('radio', { name: 'x86_64 (Intel or AMD)' })).toBeChecked();
    expect(commands()[0]).toContain(`${service}/download/packages/htc-zygote-1.2.3-1.x86_64.rpm`);
    expect(commands()[1]).toBe('sudo dnf install ./htc-zygote-1.2.3-1.x86_64.rpm');
    expect(screen.getByText(/htc-zygote 1.2.3-1, for x86_64/)).toBeInTheDocument();
  });

  it('offers only what the service has', async () => {
    show({ ...base, packages: [packages[2]] });
    expect(await screen.findByText('sudo dnf install ./htc-zygote-1.2.3-1.x86_64.rpm')).toBeInTheDocument();
    // One way and one processor leave nothing to choose.
    expect(screen.queryAllByRole('radio')).toEqual([]);
    expect(screen.queryByText(/apt install/)).not.toBeInTheDocument();
  });

  it('says what to do without an installer or packages', async () => {
    show(base);
    expect(await screen.findByText(/Install the htc-zygote package on the machine/)).toBeInTheDocument();
    expect(screen.queryAllByRole('radio')).toEqual([]);
  });
});

describe('packageSteps', () => {
  it('quotes what a shell would read otherwise', () => {
    expect(quote('https://a.example.org/x')).toBe('https://a.example.org/x');
    expect(quote("it's $HOME")).toBe(`'it'\\''s $HOME'`);
    const steps = packageSteps("https://a.example.org/$(x)", { ...packages[0], url: 'https://a.example.org/a b.deb' });
    expect(steps[0].command).toContain("curl -fLO 'https://a.example.org/a b.deb'");
    expect(steps[2].command).toContain("-service 'https://a.example.org/$(x)'");
  });
});
