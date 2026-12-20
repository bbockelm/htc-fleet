import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { api, type MacPackage, type Session, type WindowsPackage, type ZygotePackage } from '@/lib/api';
import { macSteps, packageSteps, quote, repositorySteps } from '@/lib/install';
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
const keys = ['ml-dsa-87:AAAA+/b=', 'ml-dsa-87:BBBB'];
const base: Session = { signed_in: true, name: 'Olive', staff: false, may_enroll: true, provider: 'idp', version: 'v1', service, release_keys: keys };
const script = `curl -fsSL ${service}/install.sh | sh`;
const releases = 'https://github.com/o/r/releases/download/v1.2.3';
const mac = (name: string, signed: boolean): MacPackage => ({ name, version: 'v1.2.3', sha256: sum('e'), url: `${releases}/${name}`, signed });
const signedMac = mac('htc-mac-v1.2.3.pkg', true);
const unsignedMac = mac('htc-mac-v1.2.3-arm64-unsigned.pkg', false);

// show renders the page and waits until it has the session: before, it says
// what it says without one.
async function show(session: Session) {
  vi.spyOn(api, 'session').mockResolvedValue(session);
  const client = new QueryClient();
  render(
    <QueryClientProvider client={client}>
      <AddMachine />
    </QueryClientProvider>,
  );
  await waitFor(() => expect(client.getQueryState(['session'])?.status).toBe('success'));
}

const commands = () => screen.queryAllByRole('listitem').map((li) => li.querySelector('pre')?.textContent);

describe('the Add a machine page', () => {
  it('offers the installer first, and the packages beside it', async () => {
    await show({ ...base, install: script, arches: ['amd64', 'arm64'], packages });
    expect(await screen.findByText(script)).toBeInTheDocument();
    expect(screen.getByRole('radio', { name: 'One-line installer' })).toBeChecked();
    expect(screen.getByText(/64-bit Intel or AMD, or ARM processor/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('radio', { name: 'Debian or Ubuntu (.deb)' }));
    expect(screen.queryByText(script)).not.toBeInTheDocument();
    expect(screen.getByRole('radio', { name: 'x86_64 (Intel or AMD)' })).toBeChecked();
    expect(commands()).toEqual([
      `curl -fLO ${service}/download/packages/htc-zygote_1.2.3-1_amd64.deb\necho '${sum('a')}  htc-zygote_1.2.3-1_amd64.deb' | sha256sum -c`,
      'sudo apt install ./htc-zygote_1.2.3-1_amd64.deb',
      `curl -fsS ${service}/release-keys | sudo /usr/sbin/htc-zygote install -service ${service} -release-keys -`,
      'sudo htc-zygote enroll',
    ]);
    expect(screen.getByText(/To upgrade, install a newer package from this page/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('radio', { name: 'ARM (aarch64)' }));
    expect(commands()[1]).toBe('sudo apt install ./htc-zygote_1.2.3-1_arm64.deb');
    expect(commands()[0]).toContain(sum('b'));

    fireEvent.click(screen.getByRole('radio', { name: 'RHEL, Fedora or Rocky (.rpm)' }));
    expect(screen.getByRole('radio', { name: 'x86_64 (Intel or AMD)' })).toBeChecked();
    expect(commands()[0]).toContain(`${service}/download/packages/htc-zygote-1.2.3-1.x86_64.rpm`);
    expect(commands()[1]).toBe('sudo dnf install ./htc-zygote-1.2.3-1.x86_64.rpm');
    expect(screen.getByText(/htc-zygote 1.2.3-1, for x86_64/)).toBeInTheDocument();
  });

  it('offers the repository, when it holds the packages', async () => {
    const repository = { deb: `${service}/repo/htc-fleet.sources`, rpm: `${service}/repo/htc-fleet.repo` };
    await show({ ...base, install: script, arches: ['amd64', 'arm64'], packages, repository });
    fireEvent.click(await screen.findByRole('radio', { name: 'Debian or Ubuntu (.deb)' }));
    // apt and dnf choose the architecture.
    expect(screen.queryByRole('radio', { name: 'ARM (aarch64)' })).not.toBeInTheDocument();
    expect(screen.getByText(/htc-zygote 1.2.3-1, for x86_64 \(Intel or AMD\) or ARM \(aarch64\)/)).toBeInTheDocument();
    expect(screen.getByText("For machines that you look after with apt. Upgrades come with the system's own updates.")).toBeInTheDocument();
    const connect = `curl -fsS ${service}/release-keys | sudo /usr/sbin/htc-zygote install -service ${service} -release-keys -`;
    expect(commands()).toEqual([
      `sudo curl -fsSLo /etc/apt/sources.list.d/htc-fleet.sources ${service}/repo/htc-fleet.sources`,
      'sudo apt update && sudo apt install htc-zygote=1.2.3-1',
      connect,
      'sudo htc-zygote enroll',
    ]);

    fireEvent.click(screen.getByRole('radio', { name: 'RHEL, Fedora or Rocky (.rpm)' }));
    expect(screen.getByText("For machines that you look after with dnf. Upgrades come with the system's own updates.")).toBeInTheDocument();
    expect(commands()).toEqual([
      `sudo curl -fsSLo /etc/yum.repos.d/htc-fleet.repo ${service}/repo/htc-fleet.repo`,
      'sudo dnf install htc-zygote-1.2.3-1',
      connect,
      'sudo htc-zygote enroll',
    ]);
  });

  it('offers the download where the repository does not hold the packages', async () => {
    await show({ ...base, packages, repository: { rpm: `${service}/repo/htc-fleet.repo` } });
    fireEvent.click(await screen.findByRole('radio', { name: 'Debian or Ubuntu (.deb)' }));
    expect(commands()[1]).toBe('sudo apt install ./htc-zygote_1.2.3-1_amd64.deb');
    fireEvent.click(screen.getByRole('radio', { name: 'RHEL, Fedora or Rocky (.rpm)' }));
    expect(commands()[1]).toBe('sudo dnf install htc-zygote-1.2.3-1');
  });

  it('offers only what the service has', async () => {
    await show({ ...base, packages: [packages[2]] });
    expect(await screen.findByText('sudo dnf install ./htc-zygote-1.2.3-1.x86_64.rpm')).toBeInTheDocument();
    // One way and one processor leave nothing to choose.
    expect(screen.queryAllByRole('radio')).toEqual([]);
    expect(screen.queryByText(/apt install/)).not.toBeInTheDocument();
  });

  it('offers no package without the keys that the service trusts', async () => {
    await show({ ...base, release_keys: [], packages });
    expect(await screen.findByText(/Install the htc-zygote package on the machine/)).toBeInTheDocument();
    expect(screen.queryByText(/apt install/)).not.toBeInTheDocument();
  });

  it('offers the Mac package', async () => {
    await show({ ...base, install: script, arches: ['amd64'], packages, mac: signedMac });
    fireEvent.click(await screen.findByRole('radio', { name: 'macOS (.pkg)' }));
    expect(screen.getByText(/htc-zygote v1.2.3, with HTCondor, for Apple silicon. Requires macOS 26 or later./)).toBeInTheDocument();
    expect(commands()).toEqual([
      `curl -fLO ${releases}/htc-mac-v1.2.3.pkg\necho '${sum('e')}  htc-mac-v1.2.3.pkg' | shasum -a 256 -c`,
      'sudo installer -pkg htc-mac-v1.2.3.pkg -target /',
      `curl -fsS ${service}/release-keys | sudo /opt/htc-zygote/htc-zygote install -service ${service} -release-keys -`,
      'sudo /opt/htc-zygote/htc-zygote enroll',
    ]);
    expect(screen.queryByText(/unsigned/i)).not.toBeInTheDocument();
    expect(screen.queryByText('Staff only')).not.toBeInTheDocument();
  });

  it('marks an unsigned Mac package as one for testing', async () => {
    await show({ ...base, staff: true, mac: unsignedMac });
    // The only way to install leaves nothing to choose.
    expect(await screen.findByText('Unsigned, for testing')).toBeInTheDocument();
    expect(screen.queryAllByRole('radio')).toEqual([]);
    expect(screen.getByText('Staff only')).toBeInTheDocument();
    expect(screen.getByText('xattr -d com.apple.quarantine htc-mac-v1.2.3-arm64-unsigned.pkg')).toBeInTheDocument();
    expect(commands()[1]).toBe('sudo installer -pkg htc-mac-v1.2.3-arm64-unsigned.pkg -target /');
  });

  it('names an unsigned Mac package so among the others', async () => {
    await show({ ...base, staff: true, install: script, arches: ['amd64'], mac: unsignedMac });
    expect(await screen.findByRole('radio', { name: 'macOS (.pkg, unsigned)' })).not.toBeChecked();
    expect(screen.queryByText('Unsigned, for testing')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('radio', { name: 'macOS (.pkg, unsigned)' }));
    expect(screen.getByText('Unsigned, for testing')).toBeInTheDocument();
  });

  it('offers no Mac package without the keys that the service trusts', async () => {
    await show({ ...base, release_keys: [], install: script, mac: signedMac });
    expect(await screen.findByText(script)).toBeInTheDocument();
    expect(screen.queryByRole('radio', { name: /macOS/ })).not.toBeInTheDocument();
  });

  const windows = (signed: boolean): WindowsPackage => {
    const name = `htc-fleet-wsl-v1.2.3-x64${signed ? '' : '-unsigned'}.msi`;
    return { install: `irm ${service}/install.ps1 | iex`, name, version: 'v1.2.3', sha256: sum('f'), url: `${releases}/${name}`, signed };
  };

  it('offers Windows PCs one command', async () => {
    await show({ ...base, install: script, arches: ['amd64'], windows: windows(true) });
    fireEvent.click(await screen.findByRole('radio', { name: 'Windows 11' }));
    expect(screen.getByText(`irm ${service}/install.ps1 | iex`)).toBeInTheDocument();
    expect(screen.getByText(/Requires Windows 11, version 22H2 or later/)).toBeInTheDocument();
    expect(screen.queryByText(script)).not.toBeInTheDocument();
    expect(screen.queryByText(/unsigned/i)).not.toBeInTheDocument();
    expect(screen.queryByText('Staff only')).not.toBeInTheDocument();
  });

  it('marks an unsigned Windows installation as one for testing', async () => {
    await show({ ...base, staff: true, install: script, arches: ['amd64'], windows: windows(false) });
    fireEvent.click(await screen.findByRole('radio', { name: 'Windows 11 (unsigned)' }));
    expect(screen.getByText('Unsigned, for testing')).toBeInTheDocument();
    expect(screen.getByText('Staff only')).toBeInTheDocument();
  });

  it('says what to do without an installer or packages', async () => {
    await show(base);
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
    expect(steps[2].command).toBe(
      `curl -fsS 'https://a.example.org/$(x)/release-keys' | sudo /usr/sbin/htc-zygote install -service 'https://a.example.org/$(x)' -release-keys -`,
    );
    const repo = repositorySteps("https://a.example.org/$(x)", "https://a.example.org/$(x)/repo/htc-fleet.sources", { ...packages[0], version: "1.2.3-1'x" });
    expect(repo[0].command).toBe(`sudo curl -fsSLo /etc/apt/sources.list.d/htc-fleet.sources 'https://a.example.org/$(x)/repo/htc-fleet.sources'`);
    expect(repo[1].command).toBe(`sudo apt update && sudo apt install 'htc-zygote=1.2.3-1'\\''x'`);
    const m = macSteps("https://a.example.org/$(x)", { ...signedMac, name: 'a b.pkg', url: 'https://a.example.org/a b.pkg' });
    expect(m[0].command).toBe(`curl -fLO 'https://a.example.org/a b.pkg'\necho '${sum('e')}  a b.pkg' | shasum -a 256 -c`);
    expect(m[1].command).toBe(`sudo installer -pkg 'a b.pkg' -target /`);
    expect(m[3].command).toBe('sudo /opt/htc-zygote/htc-zygote enroll');
  });
});
