'use client';

import { useRouter } from 'next/navigation';
import { useState, useSyncExternalStore } from 'react';
import { CopyLine, Steps } from '@/components/CopyLine';
import { Card, Notice, Page, SignedElsewhere, StaffOnly } from '@/components/ui';
import type { MacPackage, Session, WindowsPackage, ZygotePackage } from '@/lib/api';
import { useSession } from '@/lib/hooks';
import { archNames, macConnectLink, macSteps, ownPlatform, packageSteps, quote, repositorySteps, windowsMSI, windowsSilent } from '@/lib/install';

const arches: Record<string, string> = { amd64: 'Intel or AMD', arm64: 'ARM' };

type Method = 'script' | 'deb' | 'rpm' | 'mac' | 'windows';

const methods: { id: Method; label: string; about: string; fromRepository?: string }[] = [
  { id: 'script', label: 'One-line installer', about: 'Installs htc-zygote in one step. It updates itself when this service has a newer version.' },
  {
    id: 'deb',
    label: 'Debian or Ubuntu (.deb)',
    about: 'For machines that you look after with apt. To upgrade, install a newer package from this page.',
    fromRepository: "For machines that you look after with apt. Upgrades come with the system's own updates.",
  },
  {
    id: 'rpm',
    label: 'RHEL, Fedora or Rocky (.rpm)',
    about: 'For machines that you look after with dnf. To upgrade, install a newer package from this page.',
    fromRepository: "For machines that you look after with dnf. Upgrades come with the system's own updates.",
  },
  { id: 'mac', label: 'macOS (.pkg)', about: 'For Macs with Apple silicon. To upgrade, install a newer package from this page.' },
  { id: 'windows', label: 'Windows 11', about: 'For Windows PCs, which run jobs while nobody uses them. To upgrade, run the same command again.' },
];

const windowsSetupAbout = 'For Windows PCs, which run jobs while nobody uses them. To upgrade, run a newer setup program from this page.';

// The visitor's system does not change while the page is open, and the
// exported page knows none.
const noChange = () => () => {};
const serverPlatform = () => null;

const unavailable = <p>Install the htc-zygote package on the machine and start it with this service&rsquo;s address.</p>;

// Choice is a row of radio buttons that look like buttons.
function Choice<T extends string>({
  legend,
  name,
  options,
  value,
  onChange,
}: {
  legend: string;
  name: string;
  options: { id: T; label: string }[];
  value: T;
  onChange: (v: T) => void;
}) {
  return (
    <fieldset>
      <legend className="mb-1 text-sm font-medium">{legend}</legend>
      <div className="flex flex-wrap gap-2">
        {options.map((o) => (
          <label
            key={o.id}
            className="btn cursor-pointer has-checked:border-brand-600 has-checked:bg-brand-600 has-checked:text-white has-focus-visible:outline-2 has-focus-visible:outline-brand-500"
          >
            <input type="radio" name={name} className="sr-only" checked={value === o.id} onChange={() => onChange(o.id)} />
            {o.label}
          </label>
        ))}
      </div>
    </fieldset>
  );
}

function Script({ session }: { session: Session }) {
  return (
    <div className="space-y-3">
      <p>Run this on the machine:</p>
      <CopyLine text={session.install ?? ''} />
      <p className="text-sm text-muted">
        Requires Linux with systemd and Docker 25 or later, on a 64-bit {(session.arches ?? []).map((a) => arches[a] ?? a).join(', or ')} processor.
      </p>
    </div>
  );
}

function Package({ service, packages, repoFile }: { service: string; packages: ZygotePackage[]; repoFile?: string }) {
  const [arch, setArch] = useState(packages[0].arch);
  const pkg = packages.find((p) => p.arch === arch) ?? packages[0];
  if (repoFile) {
    const arches = packages.map((p) => archNames[p.arch] ?? p.arch).join(' or ');
    return (
      <div className="space-y-3">
        <p className="text-sm text-muted">
          htc-zygote {pkg.version}, for {arches}. Requires systemd and Docker 25 or later.
        </p>
        <Steps steps={repositorySteps(service, repoFile, pkg)} />
      </div>
    );
  }
  return (
    <div className="space-y-3">
      {packages.length > 1 && (
        <Choice
          legend="Processor"
          name="arch"
          options={packages.map((p) => ({ id: p.arch, label: archNames[p.arch] ?? p.arch }))}
          value={pkg.arch}
          onChange={setArch}
        />
      )}
      <p className="text-sm text-muted">
        htc-zygote {pkg.version}, for {archNames[pkg.arch] ?? pkg.arch}. Requires systemd and Docker 25 or later.
      </p>
      <Steps steps={packageSteps(service, pkg)} />
    </div>
  );
}

function Mac({ service, mac }: { service: string; mac: MacPackage }) {
  return (
    <div className="space-y-3">
      {!mac.signed && (
        <Notice tone="busy" title="Unsigned, for testing">
          <div className="mt-1 space-y-2">
            <p className="flex flex-wrap items-center gap-2">
              Install it only on Macs that you test with. <StaffOnly />
            </p>
            <p>macOS may refuse a copy downloaded in a browser. To install that copy, first run:</p>
            <CopyLine text={`xattr -d com.apple.quarantine ${quote(mac.name)}`} />
          </div>
        </Notice>
      )}
      <p className="text-sm text-muted">htc-zygote {mac.version}, with HTCondor, for Apple silicon. Requires macOS 26 or later.</p>
      <div className="flex flex-wrap items-center gap-2">
        <a className="btn btn-primary" href={mac.url} download>
          Download for Mac
        </a>
        <a className="btn" href={macConnectLink(service)}>
          Add this Mac
        </a>
      </div>
      <ol className="list-decimal space-y-1 pl-5">
        <li>Open the downloaded package, and follow the installer.</li>
        <li>
          Click Add this Mac. The HTC Fleet app opens with this fleet&rsquo;s address: check it, click Connect, and let an administrator approve.
        </li>
        <li>Click Open in Browser, sign in, and check that the page shows the code that the app shows.</li>
      </ol>
      <p className="text-sm text-muted">Is HTC Fleet installed already? Start with Add this Mac.</p>
      <details>
        <summary className="cursor-pointer text-sm font-medium">Use Terminal instead</summary>
        <div className="mt-3">
          <Steps steps={macSteps(service, mac)} />
        </div>
      </details>
    </div>
  );
}

// windowsNeeds is what a Windows PC must have.
const windowsNeeds = 'Requires Windows 11, version 22H2 or later, on a 64-bit Intel or AMD processor.';

// WindowsScript is the line that installs a Windows PC in PowerShell.
function WindowsScript({ windows }: { windows: WindowsPackage }) {
  return (
    <div className="space-y-3">
      <p>Run this on the PC, in PowerShell opened with Run as administrator:</p>
      <CopyLine text={windows.install} />
    </div>
  );
}

function Windows({ service, keys, windows }: { service: string; keys: string[]; windows: WindowsPackage }) {
  const setup = windows.setup;
  return (
    <div className="space-y-3">
      {!windows.signed && (
        <Notice tone="busy" title="Unsigned, for testing">
          <div className="mt-1 space-y-2">
            <p className="flex flex-wrap items-center gap-2">
              Install it only on PCs that you test with. <StaffOnly />
            </p>
            {setup && <p>Windows may warn that it does not know the setup program. To run it, click More info, then Run anyway.</p>}
          </div>
        </Notice>
      )}
      {setup ? (
        <>
          <p className="text-sm text-muted">htc-fleet {windows.version}. {windowsNeeds}</p>
          <div>
            <a className="btn btn-primary" href={setup.url} download>
              Download for Windows
            </a>
          </div>
          <ol className="list-decimal space-y-3 pl-5">
            <li>Open the downloaded setup program, and let it make changes as an administrator.</li>
            <li className="space-y-1">
              <p>When it asks for the fleet&rsquo;s address, paste this one, and click Install:</p>
              <CopyLine text={service} />
            </li>
            <li>
              Setup installs Windows Subsystem for Linux if the PC lacks it. If Windows has to restart, setup carries on after you sign in again.
            </li>
            <li>Click Connect this PC. Your browser opens this fleet: sign in, and check that the page shows the code that the PC shows.</li>
          </ol>
          <p className="text-sm text-muted">Is HTC Fleet installed already? To upgrade, run the setup program and leave the address empty.</p>
          <details>
            <summary className="cursor-pointer text-sm font-medium">Use PowerShell instead</summary>
            <div className="mt-3">
              <WindowsScript windows={windows} />
            </div>
          </details>
          <details>
            <summary className="cursor-pointer text-sm font-medium">For IT</summary>
            <div className="mt-3 space-y-3">
              <p>To install without a window, as with Intune, run the setup program as an administrator with:</p>
              <CopyLine text={windowsSilent(service, setup)} />
              <p className="text-sm text-muted">It exits with 3010 when Windows has to restart to finish.</p>
              {keys.length > 0 && (
                <>
                  <p>
                    Tools that take an MSI can install{' '}
                    <a className="link" href={windows.url} download>
                      {windows.name}
                    </a>{' '}
                    instead, once Windows Subsystem for Linux is installed for every account:
                  </p>
                  <CopyLine text={windowsMSI(service, keys, windows)} scroll />
                </>
              )}
            </div>
          </details>
        </>
      ) : (
        <>
          <WindowsScript windows={windows} />
          <p className="text-sm text-muted">
            htc-fleet {windows.version}. {windowsNeeds} It installs Windows Subsystem for Linux if the PC lacks it, and then Windows may have to restart.
          </p>
        </>
      )}
    </div>
  );
}

function Install({ session }: { session: Session }) {
  const packages = (format: Method) => (session.packages ?? []).filter((p) => p.format === format);
  const keys = session.release_keys ?? [];
  const connects = !!session.service && keys.length > 0;
  const offered = methods
    .filter((m) => {
      if (m.id === 'script') return !!session.install;
      if (m.id === 'windows') return !!session.windows;
      return connects && (m.id === 'mac' ? !!session.mac : packages(m.id).length > 0);
    })
    .map((m) => {
      if (m.id === 'mac' && !session.mac?.signed) return { ...m, label: 'macOS (.pkg, unsigned)' };
      if (m.id === 'windows') {
        const about = session.windows?.setup ? windowsSetupAbout : m.about;
        return { ...m, about, label: session.windows?.signed ? m.label : 'Windows 11 (unsigned)' };
      }
      return m;
    });
  // Start on the visitor's own system, when it is offered, until they choose;
  // never on an unsigned Mac package. Hydration renders with serverPlatform,
  // so it matches the exported page.
  const platform = useSyncExternalStore(noChange, ownPlatform, serverPlatform);
  const own = platform === 'mac' && !session.mac?.signed ? null : platform;
  const [picked, setPicked] = useState<Method | null>(null);
  const want = picked ?? own ?? 'script';
  const method = offered.find((m) => m.id === want) ?? offered.find((m) => m.id === 'script') ?? offered[0];
  if (!method) return unavailable;
  const repoFile = method.id === 'deb' || method.id === 'rpm' ? session.repository?.[method.id] : undefined;
  return (
    <div className="space-y-4">
      {offered.length > 1 && <Choice legend="How to install it" name="method" options={offered} value={method.id} onChange={setPicked} />}
      <p className="text-sm text-muted">{repoFile ? method.fromRepository : method.about}</p>
      {method.id === 'script' ? (
        <Script session={session} />
      ) : method.id === 'mac' && session.mac ? (
        <Mac service={session.service ?? ''} mac={session.mac} />
      ) : method.id === 'windows' && session.windows ? (
        <Windows service={session.service ?? ''} keys={keys} windows={session.windows} />
      ) : (
        <Package key={method.id} service={session.service ?? ''} packages={packages(method.id)} repoFile={repoFile} />
      )}
    </div>
  );
}

export default function AddMachine() {
  const session = useSession().data;
  const router = useRouter();
  const [code, setCode] = useState('');
  return (
    <Page title="Add a machine">
      <Card title="1. Install htc-zygote">{session ? <Install session={session} /> : unavailable}</Card>
      <Card title="2. Enter the machine's code">
        <form
          className="space-y-3"
          onSubmit={(e) => {
            e.preventDefault();
            router.push('/authorize?user_code=' + encodeURIComponent(code.trim()));
          }}
        >
          <p>The machine shows a link and a code. Open the link, or enter the code here.</p>
          <label htmlFor="code" className="block font-medium text-strong">
            Code
          </label>
          <div className="flex flex-wrap gap-2">
            <input
              id="code"
              value={code}
              onChange={(e) => setCode(e.target.value)}
              required
              placeholder="BCDF-GHJK"
              autoComplete="off"
              autoCapitalize="characters"
              spellCheck={false}
              className="field max-w-52 font-mono uppercase"
            />
            <button type="submit" className="btn btn-primary">
              Continue
            </button>
          </div>
        </form>
      </Card>
      {session && !session.may_enroll && <p className="text-sm">Machines you add need staff approval.</p>}
      <SignedElsewhere />
    </Page>
  );
}
