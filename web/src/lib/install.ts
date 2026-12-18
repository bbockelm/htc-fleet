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
  long?: boolean; // too long to show whole
}

// quote makes a word safe for a POSIX shell.
export function quote(word: string): string {
  return /^[A-Za-z0-9_@%+=:,./-]+$/.test(word) ? word : `'${word.replaceAll("'", `'\\''`)}'`;
}

// packageSteps are the commands that install a package of htc-zygote and
// connect the machine to the service, which trusts releases signed by keys.
export function packageSteps(service: string, keys: string[], pkg: ZygotePackage): Step[] {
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
      command: `printf '%s\\n' ${keys.map(quote).join(' ')} | sudo ${packagedProgram} install -service ${quote(service)} -release-keys -`,
      long: true,
    },
    { what: "Show the machine's code:", command: 'sudo htc-zygote enroll' },
  ];
}
