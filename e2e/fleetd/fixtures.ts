import { test as base, expect, type Page } from '@playwright/test';
import { execFileSync, spawn, type ChildProcess } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import readline from 'node:readline';
import { fleetd, release, testhost } from './paths';

// What the demo writes to its ready file.
interface Ready {
  url: string;
  issuer: string;
  dir: string;
  repository: string;
  signing_key_file: string;
}

interface Event {
  event: string;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  data: any;
}

// Host is a running testhost, and what it has said.
export class Host {
  readonly events: Event[] = [];
  constructor(readonly proc: ChildProcess) {
    readline.createInterface({ input: proc.stdout! }).on('line', (l) => this.events.push(JSON.parse(l)));
  }
  // said waits for an event for which cond is true.
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  async said(event: string, cond: (data: any) => boolean = () => true): Promise<any> {
    const find = () => this.events.findLast((e) => e.event === event && cond(e.data));
    await expect.poll(() => find() !== undefined, { message: `the host to say ${event}`, timeout: 30_000 }).toBe(true);
    return find()!.data;
  }
}

export class Demo {
  private readonly hosts: ChildProcess[] = [];
  constructor(
    readonly ready: Ready,
    readonly log: string,
  ) {}

  get url(): string {
    return this.ready.url;
  }

  host(name: string, ...args: string[]): Host {
    const proc = spawn(testhost, ['-url', this.url, '-name', name, ...args], { stdio: ['ignore', 'pipe', 'inherit'] });
    this.hosts.push(proc);
    return new Host(proc);
  }

  // commit changes files of the configuration repository: a string is
  // written as it is, anything else as JSON, and null removes the file.
  commit(files: Record<string, unknown>) {
    const dir = this.ready.repository;
    for (const [name, v] of Object.entries(files)) {
      const p = path.join(dir, name);
      if (v === null) fs.rmSync(p);
      else fs.writeFileSync(p, typeof v === 'string' ? v : JSON.stringify(v, null, 2) + '\n');
    }
    const git = (...args: string[]) =>
      execFileSync('git', ['-C', dir, '-c', 'user.name=test', '-c', 'user.email=test@example.org', '-c', 'commit.gpgsign=false', ...args]);
    git('add', '-A');
    git('commit', '-q', '-m', 'Change');
  }

  async stopHosts() {
    await Promise.all(this.hosts.map(stop));
  }
}

async function stop(proc: ChildProcess) {
  if (proc.exitCode !== null || proc.signalCode !== null) return;
  const done = new Promise((r) => proc.once('exit', r));
  proc.kill('SIGTERM');
  const kill = setTimeout(() => proc.kill('SIGKILL'), 20_000);
  await done;
  clearTimeout(kill);
}

// The version of htc-zygote that the demo offers.
export const zygoteVersion = 'v1.2.0';

// The packages of htc-zygote that the demo offers.
export const zygotePackages = ['htc-zygote_1.2.0-1_amd64.deb', 'htc-zygote_1.2.0-1_arm64.deb', 'htc-zygote-1.2.0-1.x86_64.rpm', 'htc-zygote-1.2.0-1.aarch64.rpm'];

export const test = base.extend<{ clean: void; demoLog: void }, { machines: number; demo: Demo }>({
  // How many pretend machines the demo starts with.
  machines: [0, { scope: 'worker', option: true }],
  demo: [
    async ({ machines }, use, info) => {
      const dir = fs.mkdtempSync(path.join(os.tmpdir(), `fleetd-e2e-${info.project.name}-`));
      const log = path.join(dir, 'demo.log');
      const state = path.join(dir, 'demo');
      const zygote = path.join(dir, 'zygote');
      const readyFile = path.join(dir, 'ready.json');
      fs.mkdirSync(state, { mode: 0o700 });
      fs.mkdirSync(zygote);
      const key = path.join(state, 'release-signing-key.pem');
      execFileSync(release, ['keygen', key]);
      for (const arch of ['amd64', 'arm64']) fs.writeFileSync(path.join(zygote, `htc-zygote-linux-${arch}`), `a build for ${arch}\n`);
      fs.writeFileSync(
        path.join(zygote, 'update.json'),
        execFileSync(release, ['sign-update', '-key', key, '-version', zygoteVersion, '-epoch', '1', zygote]),
      );
      fs.mkdirSync(path.join(zygote, 'packages'));
      for (const name of zygotePackages) fs.writeFileSync(path.join(zygote, 'packages', name), `the package ${name}\n`);
      const out = fs.openSync(log, 'a');
      const proc = spawn(
        fleetd,
        ['demo', '-dir', state, '-listen', '127.0.0.1:0', '-idp-listen', '127.0.0.1:0', '-ready-file', readyFile, '-zygote-dir', zygote, '-machines', String(machines)],
        { stdio: ['ignore', out, out] },
      );
      let demo: Demo | undefined;
      try {
        await expect
          .poll(() => fs.existsSync(readyFile) || proc.exitCode !== null, { message: 'the demo to start', timeout: 60_000 })
          .toBe(true);
        if (proc.exitCode !== null) throw new Error('the demo did not start:\n' + fs.readFileSync(log, 'utf8'));
        demo = new Demo(JSON.parse(fs.readFileSync(readyFile, 'utf8')), log);
        await use(demo);
      } finally {
        await demo?.stopHosts();
        await stop(proc);
        fs.closeSync(out);
        if (!process.env.E2E_KEEP) fs.rmSync(dir, { recursive: true, force: true });
      }
    },
    { scope: 'worker', timeout: 120_000 },
  ],
  // clean fails a test whose pages broke the content security policy, threw,
  // or asked for a file that is not there.
  clean: [
    async ({ context }, use) => {
      const wrong: string[] = [];
      context.on('console', (m) => {
        // The answer of the API to a request that a test expects to fail.
        if (m.type() === 'error' && !/Failed to load resource/.test(m.text())) wrong.push(m.text());
      });
      context.on('weberror', (e) => wrong.push(String(e.error())));
      context.on('response', (r) => {
        const { pathname } = new URL(r.url());
        if (r.status() >= 400 && !pathname.startsWith('/web/v1/')) wrong.push(`${r.status()} ${r.url()}`);
      });
      await use();
      expect(wrong, 'what went wrong in the browser').toEqual([]);
    },
    { auto: true },
  ],
  demoLog: [
    async ({ demo }, use, info) => {
      await use();
      if (info.status !== info.expectedStatus) await info.attach('demo.log', { path: demo.log, contentType: 'text/plain' });
    },
    { auto: true },
  ],
});

export { expect };

// signIn signs who in, starting from a page that asks for it, and ends on
// that page.
export async function signIn(page: Page, demo: Demo, who: string, at = '/') {
  await page.goto(demo.url + at);
  await page.getByRole('link', { name: 'Sign in' }).click();
  await expect(page.getByRole('heading', { name: 'Demo identity provider' })).toBeVisible();
  await page.getByRole('button', { name: new RegExp(`^${who}`) }).click();
  await expect(page).toHaveURL(demo.url + at);
  await expect(page.getByRole('button', { name: 'Sign out', includeHidden: true })).toBeAttached();
}

// authorize lets the person who is signed in claim a host.
export async function authorize(page: Page, host: Host, button = 'Authorize') {
  const { verification_uri_complete } = await host.said('enrolled');
  await page.goto(verification_uri_complete);
  await page.getByRole('button', { name: button, exact: true }).click();
}

// signOut waits for the page that follows, so that it does not replace the
// next one a test goes to.
export async function signOut(page: Page) {
  await page.getByRole('button', { name: 'Sign out' }).click();
  await expect(page).toHaveURL(/\/$/);
  await expect(page.getByRole('link', { name: 'Sign in' })).toBeVisible();
}
