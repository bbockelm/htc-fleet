import type { ZygotePackage } from './api';

// packagedProgram is where the package puts htc-zygote. The installer's
// program may come first in root's PATH.
export const packagedProgram = '/usr/sbin/htc-zygote';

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
function connectSteps(service: string): Step[] {
  return [
    {
      what: 'Connect it to this service and start it:',
      command: `curl -fsS ${quote(`${service}/release-keys`)} | sudo ${packagedProgram} install -service ${quote(service)} -release-keys -`,
    },
    { what: "Show the machine's code:", command: 'sudo htc-zygote enroll' },
  ];
}

// repositorySteps add the service's repository, from the file at repoFile,
// install the version of htc-zygote that the service has, and connect it.
export function repositorySteps(service: string, repoFile: string, pkg: ZygotePackage): Step[] {
  const add =
    pkg.format === 'deb'
      ? `sudo curl -fsSLo /etc/apt/sources.list.d/htc-fleet.sources ${quote(repoFile)}`
      : `sudo curl -fsSLo /etc/yum.repos.d/htc-fleet.repo ${quote(repoFile)}`;
  const install =
    pkg.format === 'deb' ? `sudo apt update && sudo apt install ${quote(`htc-zygote=${pkg.version}`)}` : `sudo dnf install ${quote(`htc-zygote-${pkg.version}`)}`;
  return [{ what: "Add this service's repository:", command: add }, { what: 'Install htc-zygote:', command: install }, ...connectSteps(service)];
}

// packageSteps download a package of htc-zygote, install it and connect it.
export function packageSteps(service: string, pkg: ZygotePackage): Step[] {
  const file = quote(pkg.name);
  const install = pkg.format === 'deb' ? `sudo apt install ./${file}` : `sudo dnf install ./${file}`;
  return [
    {
      what: 'Download the package, and check that it arrived intact:',
      command: `curl -fLO ${quote(pkg.url)}\necho ${quote(`${pkg.sha256}  ${pkg.name}`)} | sha256sum -c`,
    },
    { what: 'Install it:', command: install },
    ...connectSteps(service),
  ];
}
