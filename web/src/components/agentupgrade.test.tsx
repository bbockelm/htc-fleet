import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api, type Agent, type Machine, type MachineFacts, type MacPackage, type Session, type ZygotePackage } from '@/lib/api';
import { upgradeOf } from '@/lib/install';
import { AgentUpgrade } from './AgentUpgrade';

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
// The service serves the Mac package and the MSI itself.
const releases = `${service}/download/packages`;
const mac = (name: string, signed: boolean, version = 'v1.2.3'): MacPackage => ({ name, version, sha256: sum('e'), url: `${releases}/${name}`, signed });
const signedMac = mac('htc-mac-v1.2.3.pkg', true);
const script = `curl -fsSL ${service}/install.sh | sh`;
const session: Session = { signed_in: true, staff: false, may_enroll: true, provider: 'idp', version: 'v1.2.3', service, release_keys: ['ml-dsa-87:AAAA'] };

const behind = (updates: Agent['updates']): Agent => ({ version: 'v1.2.2', current: false, offered: 'v1.2.3', updates, text: '' });
const aMac: MachineFacts = { hostname: 'm', arch: 'arm64', platform: 'darwin/arm64', os: 'macOS 26.1', cpus: 10, memory_mb: 16384, zygote_version: 'v1.2.2' };
const linux = (arch: string, platform = `linux/${arch}`): MachineFacts => ({ ...aMac, arch, platform, os: 'Ubuntu 24.04 LTS' });

const commands = (steps: { command: string }[]) => steps.map((s) => s.command);

describe('upgradeOf', () => {
  it('installs the Mac package of the offered version, and nothing more', () => {
    const up = upgradeOf(behind('package'), aMac, { ...session, mac: signedMac });
    expect(up?.version).toBe('v1.2.3');
    expect(up?.unsigned).toBe(false);
    expect(up?.ways).toHaveLength(1);
    expect(commands(up!.ways[0].steps)).toEqual([
      `curl -fLO ${releases}/htc-mac-v1.2.3.pkg\necho '${sum('e')}  htc-mac-v1.2.3.pkg' | shasum -a 256 -c`,
      'sudo installer -pkg htc-mac-v1.2.3.pkg -target /',
    ]);
  });

  it('shows the steps for a Mac whose own settings keep it from updating itself', () => {
    const up = upgradeOf(behind('off'), aMac, { ...session, mac: signedMac });
    expect(up?.ways).toHaveLength(1);
  });

  it('says that there is no Mac package of the offered version', () => {
    expect(upgradeOf(behind('package'), aMac, session)).toEqual({ version: 'v1.2.3', ways: [] });
    expect(upgradeOf(behind('package'), aMac, { ...session, mac: mac('htc-mac-v1.2.4.pkg', true, 'v1.2.4') })).toEqual({ version: 'v1.2.3', ways: [] });
    expect(upgradeOf(behind('package'), { ...aMac, arch: 'amd64', platform: 'darwin/amd64' }, { ...session, mac: signedMac })).toEqual({
      version: 'v1.2.3',
      ways: [],
    });
  });

  it('marks an unsigned Mac package', () => {
    const up = upgradeOf(behind('package'), aMac, { ...session, mac: mac('htc-mac-v1.2.3-arm64-unsigned.pkg', false) });
    expect(up?.unsigned).toBe(true);
  });

  it('offers both package managers, for the machine’s processor', () => {
    const up = upgradeOf(behind('package'), linux('arm64'), { ...session, packages, mac: signedMac });
    expect(up?.ways.map((w) => w.label)).toEqual(['With apt (Debian or Ubuntu):', 'With dnf (RHEL, Fedora or Rocky):']);
    expect(commands(up!.ways[0].steps)).toEqual([
      `curl -fLO ${service}/download/packages/htc-zygote_1.2.3-1_arm64.deb\necho '${sum('b')}  htc-zygote_1.2.3-1_arm64.deb' | sha256sum -c`,
      'sudo apt install ./htc-zygote_1.2.3-1_arm64.deb',
    ]);
    expect(commands(up!.ways[1].steps)[1]).toBe('sudo dnf install ./htc-zygote-1.2.3-1.aarch64.rpm');
  });

  it('takes a machine without a platform to run Linux', () => {
    const up = upgradeOf(behind('package'), linux('amd64', ''), { ...session, packages: packages.filter((p) => p.format === 'rpm') });
    expect(up?.ways.map((w) => w.label)).toEqual(['With dnf (RHEL, Fedora or Rocky):']);
    expect(commands(up!.ways[0].steps)[1]).toBe('sudo dnf install ./htc-zygote-1.2.3-1.x86_64.rpm');
  });

  it('installs from the repository, when it holds the packages', () => {
    const repository = { deb: `${service}/repo/htc-fleet.sources`, rpm: `${service}/repo/htc-fleet.repo` };
    const up = upgradeOf(behind('package'), linux('amd64'), { ...session, packages, repository });
    expect(commands(up!.ways[0].steps)).toEqual([
      `sudo curl -fsSLo /etc/apt/sources.list.d/htc-fleet.sources ${service}/repo/htc-fleet.sources`,
      'sudo apt update && sudo apt install htc-zygote=1.2.3-1',
    ]);
    expect(commands(up!.ways[1].steps)).toEqual([`sudo curl -fsSLo /etc/yum.repos.d/htc-fleet.repo ${service}/repo/htc-fleet.repo`, 'sudo dnf install htc-zygote-1.2.3-1']);
  });

  it('shows the steps for a Linux machine whose package does not update itself', () => {
    const repository = { deb: `${service}/repo/htc-fleet.sources`, rpm: `${service}/repo/htc-fleet.repo` };
    const all = { ...session, packages, repository };
    expect(upgradeOf({ ...behind('package'), package: true }, linux('amd64'), all)?.ways).toHaveLength(2);
    // Its own settings keep it from updating itself.
    expect(upgradeOf({ ...behind('off'), package: true }, linux('amd64'), all)?.ways).toHaveLength(2);
    // It updates itself.
    expect(upgradeOf({ ...behind('package-on'), package: true }, linux('amd64'), all)).toBeNull();
    expect(upgradeOf({ ...behind('package-local'), package: true }, linux('amd64'), all)).toBeNull();
  });

  it('says that there is no package for the machine’s processor', () => {
    const amd64 = packages.filter((p) => p.arch === 'amd64');
    expect(upgradeOf(behind('package'), linux('arm64'), { ...session, packages: amd64 })).toEqual({ version: 'v1.2.3', ways: [] });
  });

  it('says nothing of machines that update themselves, are current, or are Windows PCs', () => {
    const all = { ...session, packages, mac: signedMac, install: script, arches: ['amd64', 'arm64'] };
    expect(upgradeOf(behind('on'), linux('arm64'), all)).toBeNull();
    expect(upgradeOf(behind('off'), linux('arm64'), all)).toBeNull();
    expect(upgradeOf(behind('package-on'), aMac, all)).toBeNull();
    expect(upgradeOf(behind(''), linux('arm64'), all)).toBeNull();
    expect(upgradeOf({ ...behind('package'), current: true, offered: undefined }, aMac, all)).toBeNull();
    expect(upgradeOf({ ...behind('package'), current: null, offered: undefined }, linux('arm64'), all)).toBeNull();
    expect(upgradeOf(behind('package'), { ...linux('amd64'), host: 'wsl' }, all)).toBeNull();
    expect(upgradeOf(behind('off'), { ...linux('amd64'), host: 'wsl' }, all)).toBeNull();
  });
});

describe('AgentUpgrade', () => {
  afterEach(() => vi.restoreAllMocks());

  async function show(s: Session, agent: Agent, facts: MachineFacts) {
    vi.spyOn(api, 'session').mockResolvedValue(s);
    const client = new QueryClient();
    const { container } = render(
      <QueryClientProvider client={client}>
        <AgentUpgrade machine={{ agent, machine: facts } as unknown as Machine} />
      </QueryClientProvider>,
    );
    await waitFor(() => expect(client.getQueryState(['session'])?.status).toBe('success'));
    return container;
  }
  const shown = () => screen.queryAllByRole('listitem').map((li) => li.querySelector('pre')?.textContent);

  it('shows the steps for a Mac', async () => {
    await show({ ...session, mac: signedMac }, behind('package'), aMac);
    expect(await screen.findByText('To update htc-zygote to v1.2.3:')).toBeInTheDocument();
    expect(shown()).toEqual([
      `curl -fLO ${releases}/htc-mac-v1.2.3.pkg\necho '${sum('e')}  htc-mac-v1.2.3.pkg' | shasum -a 256 -c`,
      'sudo installer -pkg htc-mac-v1.2.3.pkg -target /',
    ]);
    expect(screen.queryByText(/enroll/)).toBeNull();
    expect(screen.queryByText('Unsigned, for testing')).toBeNull();
  });

  it('marks an unsigned package as for testing', async () => {
    await show({ ...session, staff: true, mac: mac('htc-mac-v1.2.3-arm64-unsigned.pkg', false) }, behind('package'), aMac);
    expect(await screen.findByText('Unsigned, for testing')).toBeInTheDocument();
    expect(screen.getByText('Staff only')).toBeInTheDocument();
  });

  it('labels each package manager', async () => {
    await show({ ...session, packages }, behind('package'), linux('amd64'));
    expect(await screen.findByText('With apt (Debian or Ubuntu):')).toBeInTheDocument();
    expect(screen.getByText('With dnf (RHEL, Fedora or Rocky):')).toBeInTheDocument();
    expect(shown()).toHaveLength(4);
  });

  it('says plainly when there is no package', async () => {
    await show(session, behind('package'), aMac);
    expect(await screen.findByText('This service has no package of htc-zygote v1.2.3 for this machine yet.')).toBeInTheDocument();
    expect(shown()).toEqual([]);
  });

  it('shows nothing for a machine whose owner turned updates off', async () => {
    const container = await show({ ...session, packages, install: script, arches: ['amd64'] }, behind('off'), linux('amd64'));
    expect(container).toBeEmptyDOMElement();
  });

  it('shows nothing for a current machine', async () => {
    const container = await show({ ...session, mac: signedMac }, { version: 'v1.2.3', current: true, updates: 'package', text: '' }, aMac);
    expect(container).toBeEmptyDOMElement();
  });
});
