import type { ZygotePackage } from './api';

// releaseKeys is where the package puts the keys that sign its updates.
export const releaseKeys = '/usr/share/htc-zygote/release-keys';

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

// packageSteps are the commands that install a package of htc-zygote and
// connect the machine to the service.
export function packageSteps(service: string, pkg: ZygotePackage): Step[] {
  const file = quote(pkg.name);
  const install = pkg.format === 'deb' ? `sudo apt install ./${file}` : `sudo dnf install ./${file}`;
  return [
    {
      what: 'Download the package, and check that it arrived intact:',
      command: `curl -fLO ${quote(pkg.url)}\necho ${quote(`${pkg.sha256}  ${pkg.name}`)} | sha256sum -c`,
    },
    { what: 'Install it:', command: install },
    {
      what: 'Connect it to this service and start it:',
      command: `sudo htc-zygote install -service ${quote(service)} -release-keys ${releaseKeys}`,
    },
    { what: "Show the machine's code:", command: 'sudo htc-zygote enroll' },
  ];
}
