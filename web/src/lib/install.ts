import type { Agent, MacPackage, MachineFacts, Session, WindowsPackage, WindowsSetup, ZygotePackage } from './api';

// packagedProgram is where the package puts htc-zygote. The installer's
// program may come first in root's PATH.
export const packagedProgram = '/usr/sbin/htc-zygote';

// macProgram is where the Mac package puts htc-zygote.
export const macProgram = '/opt/htc-zygote/htc-zygote';

// archNames are what people call each architecture.
export const archNames: Record<string, string> = { amd64: 'x86_64 (Intel or AMD)', arm64: 'ARM (aarch64)' };

// A step is one thing to do on the machine, and the commands that do it.
export interface Step {
  what: string;
  command: string;
}

// quote makes a word safe for a POSIX shell.
export function quote(word: string): string {
  return /^[A-Za-z0-9_@%+=:,./-]+$/.test(word) ? word : `'${word.replaceAll("'", `'\\''`)}'`;
}

// connectSteps connect the package's program to the service, with the release
// keys that the service trusts, and show the machine's code.
function connectSteps(service: string, program = packagedProgram, enroll = 'htc-zygote'): Step[] {
  return [
    {
      what: 'Connect it to this service and start it:',
      command: `curl -fsS ${quote(`${service}/release-keys`)} | sudo ${program} install -service ${quote(service)} -release-keys -`,
    },
    { what: "Show the machine's code:", command: `sudo ${enroll} enroll` },
  ];
}

// repositoryInstall adds the service's repository, from the file at repoFile,
// and installs the version of htc-zygote that the service has. Over an older
// version it is an upgrade, and a running htc-zygote starts the new program.
export function repositoryInstall(repoFile: string, pkg: ZygotePackage): Step[] {
  const add =
    pkg.format === 'deb'
      ? `sudo curl -fsSLo /etc/apt/sources.list.d/htc-fleet.sources ${quote(repoFile)}`
      : `sudo curl -fsSLo /etc/yum.repos.d/htc-fleet.repo ${quote(repoFile)}`;
  const install =
    pkg.format === 'deb' ? `sudo apt update && sudo apt install ${quote(`htc-zygote=${pkg.version}`)}` : `sudo dnf install ${quote(`htc-zygote-${pkg.version}`)}`;
  return [
    { what: "Add this service's repository:", command: add },
    { what: 'Install htc-zygote:', command: install },
  ];
}

// repositorySteps add the service's repository, install htc-zygote and
// connect it.
export function repositorySteps(service: string, repoFile: string, pkg: ZygotePackage): Step[] {
  return [...repositoryInstall(repoFile, pkg), ...connectSteps(service)];
}

// packageInstall downloads a package of htc-zygote and installs it. Over an
// older version it is an upgrade, and a running htc-zygote starts the new
// program.
export function packageInstall(pkg: ZygotePackage): Step[] {
  const file = quote(pkg.name);
  const install = pkg.format === 'deb' ? `sudo apt install ./${file}` : `sudo dnf install ./${file}`;
  return [
    {
      what: 'Download the package, and check that it arrived intact:',
      command: `curl -fLO ${quote(pkg.url)}\necho ${quote(`${pkg.sha256}  ${pkg.name}`)} | sha256sum -c`,
    },
    { what: 'Install it:', command: install },
  ];
}

// packageSteps download a package of htc-zygote, install it and connect it.
export function packageSteps(service: string, pkg: ZygotePackage): Step[] {
  return [...packageInstall(pkg), ...connectSteps(service)];
}

// macInstall downloads the Mac package and installs it. Over an older version
// it is an upgrade, and a running htc-zygote starts the new program.
export function macInstall(mac: MacPackage): Step[] {
  return [
    {
      what: 'Download the package, and check that it arrived intact:',
      command: `curl -fLO ${quote(mac.url)}\necho ${quote(`${mac.sha256}  ${mac.name}`)} | shasum -a 256 -c`,
    },
    { what: 'Install it:', command: `sudo installer -pkg ${quote(mac.name)} -target /` },
  ];
}

// macConnectLink opens the HTC Fleet app on a Mac, which asks the person
// whether to connect the Mac to the service.
export function macConnectLink(service: string): string {
  return `htc-fleet://connect?service=${encodeURIComponent(service)}`;
}

// macSteps download the Mac package, install it and connect it.
export function macSteps(service: string, mac: MacPackage): Step[] {
  return [...macInstall(mac), ...connectSteps(service, macProgram, macProgram)];
}

// windowsSilent is the command line that installs the setup program without
// a window, for IT's tools, which run it as an administrator. It exits with
// 3010 when Windows must restart to finish.
export function windowsSilent(service: string, setup: WindowsSetup): string {
  return `${setup.name} SERVICE=${service} /quiet /norestart`;
}

// windowsMSI is the command line that installs the MSI alone, with this
// service's address and the release keys that it trusts. It needs WSL
// installed for every account first.
export function windowsMSI(service: string, keys: string[], windows: WindowsPackage): string {
  return `msiexec /i ${windows.name} /qn FLEETD_URL=${service} FLEET_RELEASE_KEYS="${keys.join(',')}"`;
}

// Upgrade is how a person brings a machine's htc-zygote to the version that
// the service has. Each way is for one package manager; there are none if the
// service has no package for the machine.
export interface Upgrade {
  version: string;
  ways: { label?: string; steps: Step[] }[];
  unsigned?: boolean; // the Mac package, which only staff are offered
}

// managers name the package managers by format. A machine does not say which
// it has.
const managers = { deb: 'With apt (Debian or Ubuntu):', rpm: 'With dnf (RHEL, Fedora or Rocky):' } as const;

// upgradeOf says how to upgrade the htc-zygote of a machine that a package
// keeps from updating itself. It is null if the machine runs the version that
// the service has, is not updated by a package, updates itself, or is a
// Windows PC. A Mac is only ever updated by a package.
export function upgradeOf(agent: Agent, machine: MachineFacts, session: Session): Upgrade | null {
  const version = agent.offered;
  const mac = machine.platform?.startsWith('darwin/') ?? false;
  const byHand = agent.updates === 'package' || ((mac || agent.package) && agent.updates === 'off');
  if (!version || machine.host || !byHand) return null;
  if (mac) {
    const pkg = session.mac;
    if (!pkg || pkg.version !== version || machine.arch !== 'arm64') return { version, ways: [] };
    return { version, ways: [{ steps: macInstall(pkg) }], unsigned: !pkg.signed };
  }
  const ways = (['deb', 'rpm'] as const).flatMap((format) => {
    const pkg = session.packages?.find((p) => p.format === format && p.arch === machine.arch);
    if (!pkg) return [];
    const repoFile = session.repository?.[format];
    return [{ label: managers[format], steps: repoFile ? repositoryInstall(repoFile, pkg) : packageInstall(pkg) }];
  });
  return { version, ways };
}

// ownPlatform is the visitor's own system, where an installation method is
// made for it: 'mac', 'windows', or null for anything else. iPads and iPhones
// that call themselves Macs are not Macs.
export function ownPlatform(): 'mac' | 'windows' | null {
  if (typeof navigator === 'undefined') return null;
  const hint = (navigator as Navigator & { userAgentData?: { platform?: string } }).userAgentData?.platform;
  if (hint) return /^macos$/i.test(hint) ? 'mac' : /^windows$/i.test(hint) ? 'windows' : null;
  const ua = navigator.userAgent ?? '';
  const platform = navigator.platform ?? '';
  if (/iPhone|iPad|iPod/.test(ua) || /iPhone|iPad|iPod/.test(platform)) return null;
  if (/Windows/.test(ua) || /^Win/.test(platform)) return 'windows';
  if (/Macintosh|Mac OS X/.test(ua) || /^Mac/.test(platform)) return navigator.maxTouchPoints > 1 ? null : 'mac';
  return null;
}
