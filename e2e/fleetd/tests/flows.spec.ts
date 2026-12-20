import AxeBuilder from '@axe-core/playwright';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { authorize, expect, signIn, signOut, test, zygoteVersion, type Host } from '../fixtures';
import { release } from '../paths';

// The tests share one demo, and each builds on those before it.
test.describe.configure({ mode: 'serial' });

let lab: Host;
let labURL = '';

test('a visitor signs in and comes back to the page they asked for', async ({ page, demo }) => {
  await signIn(page, demo, 'olive', '/add');
  await expect(page.getByRole('heading', { name: 'Add a machine' })).toBeVisible();
  await expect(page.getByRole('navigation')).toContainText('Olive Owner');
  await expect(page.getByRole('link', { name: 'Fleet', exact: true })).toHaveCount(0);
  // The cookie outlasts the browser: it ends with the session, two days on.
  const cookie = (await page.context().cookies()).find((c) => c.name.endsWith('fleet_session'));
  expect(cookie?.expires ?? -1).toBeGreaterThan(Date.now() / 1000 + 47 * 3600);

  await signOut(page);
  expect((await page.context().cookies()).filter((c) => c.name.endsWith('fleet_session'))).toEqual([]);
  await page.goBack();
  await expect(page.getByRole('link', { name: 'Sign in' })).toBeVisible();
});

test('a sign-in can be cancelled', async ({ page, demo }) => {
  await page.goto(demo.url);
  await page.getByRole('link', { name: 'Sign in' }).click();
  await page.getByRole('button', { name: 'Cancel' }).click();
  await expect(page.getByText('You cancelled the sign-in.')).toBeVisible();
  await page.getByRole('link', { name: 'Sign in' }).click();
  await expect(page.getByRole('heading', { name: 'Demo identity provider' })).toBeVisible();
});

test('an owner authorizes a machine with the code it shows', async ({ page, demo }) => {
  lab = demo.host('lab-4');
  const { user_code } = await lab.said('enrolled');
  await signIn(page, demo, 'olive');
  await expect(page.getByText('You have no machines yet.')).toBeVisible();
  await page.getByRole('main').getByRole('link', { name: 'Add a machine' }).click();
  await page.getByRole('textbox', { name: 'Code' }).fill(user_code.toLowerCase());
  await page.getByRole('button', { name: 'Continue' }).click();

  await expect(page.getByText(user_code, { exact: true })).toBeVisible();
  await expect(page.getByText('Test Machine')).toBeVisible();
  await page.getByRole('textbox', { name: 'Name' }).fill('Lab 4 <b>window</b>');
  await page.getByRole('button', { name: 'Authorize', exact: true }).click();
  await expect(page.getByText('The machine is authorized.')).toBeVisible();
  await lab.said('applied');

  await page.getByRole('link', { name: 'See the machine' }).click();
  await expect(page.getByRole('heading', { level: 1, name: 'Lab 4 <b>window</b>' })).toBeVisible();
  await expect(page.getByText('Running', { exact: true }).first()).toBeVisible();
  labURL = page.url();
});

test('a link to a machine works from outside, and after a reload', async ({ page, demo }) => {
  await signIn(page, demo, 'olive', new URL(labURL).pathname);
  const title = page.getByRole('heading', { level: 1, name: /^Lab 4/ });
  await expect(title).toBeVisible();
  await page.reload();
  await expect(title).toBeVisible();
  await page.getByRole('link', { name: 'My machines' }).click();
  await page.getByRole('link', { name: /^Lab 4/ }).click();
  await expect(page).toHaveURL(labURL);
  await expect(title).toBeVisible();

  await page.goto(demo.url + '/machines/no-such-machine');
  await expect(page.getByRole('main').getByRole('alert')).toBeVisible();
});

test('an owner changes a value, and the machine gets it', async ({ page, demo }) => {
  await signIn(page, demo, 'olive', new URL(labURL).pathname);
  const workers = page.getByLabel('workers', { exact: true });
  await workers.fill('400');
  await expect(workers).toHaveAccessibleDescription(/16/);
  await expect(page.getByRole('button', { name: 'Save' })).toBeDisabled();
  // A text must fit the release.
  await page.getByLabel('greeting', { exact: true }).fill('no <tags>');
  await expect(page.getByLabel('greeting', { exact: true })).toHaveAccessibleDescription(/does not fit/);
  await page.getByLabel('greeting', { exact: true }).fill('hello');

  await workers.fill('4');
  await page.getByLabel('greeting', { exact: true }).fill('good day');
  await page.getByRole('button', { name: 'Save' }).click();
  await expect(page.getByText('Set for this machine by Olive Owner (olive@example.org, identifier olive).').first()).toBeVisible();
  await lab.said('applied', (d) => d.values.workers === '4' && d.values.greeting === 'good day');

  // Staff did not leave this one to owners.
  await page.getByText('Only staff can change these (1)').click();
  await expect(page.getByLabel('log_level')).toHaveText('info');
  await expect(page.locator('select#setting-log_level')).toHaveCount(0);
});

test('a machine of an outsider waits for staff', async ({ page, demo, browser }) => {
  const host = demo.host('garage');
  await signIn(page, demo, 'otto');
  await authorize(page, host, 'Ask staff to approve');
  await expect(page.getByText('This machine needs staff approval.')).toBeVisible();
  await page.getByRole('link', { name: 'See the machine' }).click();
  await expect(page.getByText('Awaiting approval')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Withdraw' })).toBeVisible();
  // It has its credentials, and is told that it waits.
  const waiting = await host.said('awaiting');
  expect(waiting.owner).toBe('Otto Outsider');
  expect(host.events.some((e) => e.event === 'joined')).toBe(false);

  const context = await browser.newContext();
  const staff = await context.newPage();
  await signIn(staff, demo, 'stan');
  await staff.getByRole('link', { name: /Approvals/ }).click();
  const row = staff.getByRole('row', { name: /garage/ });
  await expect(row).toContainText('Otto Outsider');
  await expect(row).toContainText('otto@example.org');
  await expect(row.getByRole('button', { name: 'id otto' })).toHaveAttribute('title', `${demo.ready.issuer},otto (click to copy)`);
  await row.getByRole('button', { name: 'Approve' }).click();
  await expect(staff.getByText('No machines are waiting for approval.')).toBeVisible();
  await context.close();

  await host.said('active');
  await host.said('applied');
  await expect(page.getByText('Running', { exact: true }).first()).toBeVisible();
});

test('staff see the effect of another profile before they choose it', async ({ page, demo }) => {
  await signIn(page, demo, 'stan', new URL(labURL).pathname);
  await page.getByLabel('greeting', { exact: true }).fill('good evening');
  await page.getByRole('button', { name: 'Save' }).click();
  await lab.said('applied', (d) => d.values.greeting === 'good evening');

  await page.getByRole('combobox', { name: 'Profile' }).selectOption('next');
  await expect(page.getByText('It would switch from sample 1.0 to sample 1.1.')).toBeVisible();
  const bad = page.getByRole('main').getByRole('alert').filter({ hasText: 'do not fit' });
  await expect(bad).toContainText('greeting');
  await page.getByRole('button', { name: 'Remove them and change the profile' }).click();

  // The new release has a variable without a default.
  const site = page.getByLabel('site', { exact: true });
  await expect(page.getByText('Needs attention')).toBeVisible();
  await site.fill('building-4');
  await page.getByRole('button', { name: 'Save' }).click();
  await lab.said('applied', (d) => d.values.site === 'building-4');
  await expect(page.getByText('sample 1.1').first()).toBeVisible();

  await page.getByRole('button', { name: 'Suspend' }).click();
  await lab.said('applied', (d) => d.suspended);
  await page.getByRole('button', { name: 'Resume' }).click();
  await lab.said('applied', (d) => !d.suspended);
});

// knobs is a release whose settings are HTCondor's knobs, as chtc-spark's are.
const knobs = {
  format: 2,
  name: 'knobs',
  version: '1.0',
  epoch: 1,
  variables: {
    CONDOR_HOST: { type: 'string', description: "The pool's central manager", default: 'cm.example.org', pattern: '[A-Za-z0-9.:-]+' },
    START: { type: 'expr', description: 'When a job may start here.', default: '$(START)' },
    StartIdleTime: { type: 'int', description: 'Seconds without the owner before a job may start', default: '900', min: 60, max: 86400 },
    RESERVED_MEMORY: { type: 'int', description: 'Memory, in MB, that jobs are never offered', default: '2048', min: 1024 },
    HTC_EP_JOB_NETWORK: { type: 'enum', description: 'What jobs can reach.', default: 'nat', enum: ['nat', 'none'] },
    HTC_EP_ALLOWED_NETWORKS: {
      type: 'string',
      description: 'Private or local networks that jobs may reach',
      default: '',
      pattern: '([0-9.]+(/[0-9]+)?(,[0-9.]+(/[0-9]+)?)*)?',
    },
  },
  components: [
    {
      name: 'ep',
      image: 'docker.io/library/busybox@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028',
      network: 'none',
      config_dir: '/etc/condor',
      files: [
        { path: '30-defaults.conf', template: '', layer: 'defaults' },
        { path: '40-profile.conf', template: '', layer: 'profile' },
        { path: '50-machine.conf', template: '', layer: 'machine' },
      ],
    },
  ],
};

test('settings take durations, sizes and networks, and staff test the central manager', async ({ page, demo }) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'knobs-'));
  fs.writeFileSync(path.join(dir, 'release.json'), JSON.stringify(knobs));
  demo.commit({
    'releases/knobs-1.0.json': execFileSync(release, ['sign', '-key', demo.ready.signing_key_file, dir], { encoding: 'utf8' }),
    'profiles/knobs.conf': 'FLEET_DESCRIPTION = Settings that are knobs.\nFLEET_RELEASE = knobs/1.0\nSETTABLE_ATTRS_OWNER = StartIdleTime, HTC_EP_ALLOWED_NETWORKS\n',
  });
  fs.rmSync(dir, { recursive: true });
  await signIn(page, demo, 'stan', new URL(labURL).pathname);
  const profile = page.getByRole('combobox', { name: 'Profile' });
  await expect(async () => {
    await page.reload();
    await expect(profile.locator('option', { hasText: 'knobs' })).toHaveCount(1, { timeout: 1000 });
  }).toPass();
  await profile.selectOption('knobs');
  await page.getByRole('button', { name: /change the profile$/ }).click();
  // The machine's own values of the other release are gone.
  await lab.said('applied', (d) => !d.values?.site);
  await expect(page.getByText('knobs 1.0').first()).toBeVisible();

  // A central manager is tested from the service, which leaves out its own networks.
  const host = page.getByLabel('CONDOR_HOST', { exact: true });
  await host.fill('127.0.0.1');
  await page.getByRole('button', { name: 'Test', exact: true }).click();
  await expect(page.getByText('127.0.0.1 cannot be reached from the fleet service.')).toBeVisible();
  await expect(page.getByText('127.0.0.1 has no public address that the fleet service tests.')).toBeVisible();
  await page.getByRole('button', { name: 'Discard changes' }).click();
  await expect(host).toHaveValue('cm.example.org');

  const idle = page.getByLabel('StartIdleTime', { exact: true });
  await expect(idle).toHaveValue('15m');
  await idle.fill('soon');
  await expect(idle).toHaveAccessibleDescription(/soon is not a duration/);
  await idle.fill('2h30m');
  const memory = page.getByLabel('RESERVED_MEMORY', { exact: true });
  await expect(memory).toHaveValue('2');
  await expect(page.getByLabel('RESERVED_MEMORY unit')).toHaveValue('GB');
  await memory.fill('4');
  await page.getByLabel('RESERVED_MEMORY unit').selectOption('MB');
  await expect(memory).toHaveValue('4096');
  const nets = page.getByLabel('HTC_EP_ALLOWED_NETWORKS', { exact: true });
  await nets.fill('10.300.0.0/16');
  await nets.press('Enter');
  await expect(nets).toHaveAccessibleDescription(/10.300.0.0\/16 is not an IPv4 network, such as/);
  await expect(page.getByText('IPv4 networks only.')).toBeVisible();
  await nets.fill('10.1.0.0/16');
  await nets.press('Enter');
  await expect(page.getByRole('list', { name: 'HTC_EP_ALLOWED_NETWORKS: networks' }).getByRole('listitem')).toHaveText(['10.1.0.0/16×']);
  await expect(page.getByLabel('START', { exact: true })).toHaveValue('$(START)');
  const { violations } = await new AxeBuilder({ page }).include('section[aria-label="Settings"]').analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.html).join(' ')}`)).toEqual([]);
  if (process.env.E2E_SCREENSHOTS) await page.getByRole('region', { name: 'Settings' }).screenshot({ path: path.join(process.env.E2E_SCREENSHOTS, 'settings-staff.png') });
  await page.getByRole('button', { name: 'Save' }).click();
  await lab.said('applied', (d) => d.values?.StartIdleTime === '9000' && d.values?.RESERVED_MEMORY === '4096' && d.values?.HTC_EP_ALLOWED_NETWORKS === '10.1.0.0/16');
  await expect(page.getByText('This machine').first()).toBeVisible();

  // The owner changes what the profile leaves to owners, and sees the rest.
  await signOut(page);
  await signIn(page, demo, 'olive', new URL(labURL).pathname);
  await expect(page.getByLabel('StartIdleTime', { exact: true })).toHaveValue('2h30m');
  await page.getByText(/^Only staff can change these/).click();
  await expect(page.getByLabel('RESERVED_MEMORY', { exact: true })).toHaveText('4 GB');
  await expect(page.getByLabel('CONDOR_HOST', { exact: true })).toHaveText('cm.example.org');
  await expect(page.getByRole('button', { name: 'Test', exact: true })).toHaveCount(0);
  if (process.env.E2E_SCREENSHOTS) await page.getByRole('region', { name: 'Settings' }).screenshot({ path: path.join(process.env.E2E_SCREENSHOTS, 'settings-owner.png') });
  await page.getByRole('button', { name: 'Remove 10.1.0.0/16' }).click();
  await page.getByRole('button', { name: 'Save' }).click();
  await lab.said('applied', (d) => d.values?.HTC_EP_ALLOWED_NETWORKS === '');

  // An owner may only give the same as the default or less.
  const own = page.getByLabel('StartIdleTime', { exact: true });
  await expect(own).toHaveAccessibleDescription(/Default: 15m. You may choose 15m or longer./);
  await own.fill('5m');
  await expect(own).toHaveAccessibleDescription(/The default is 15m. You can only choose a value that gives the same or less: 15m or longer./);
  await expect(page.getByRole('button', { name: 'Save' })).toBeDisabled();
  await own.fill('1h');
  await page.getByRole('button', { name: 'Save' }).click();
  await lab.said('applied', (d) => d.values?.StartIdleTime === '3600');
});

test('staff find machines in the fleet', async ({ page, demo }) => {
  await signIn(page, demo, 'stan', '/fleet');
  const status = page.getByRole('region', { name: 'Machines', exact: true }).getByRole('status');
  await expect(status).toHaveText('2 total');
  await page.getByLabel('Find').fill('otto');
  await expect(status).toHaveText('1 of 2');
  await expect(page.getByRole('row', { name: /garage/ })).toBeVisible();
});

test('machines get the update of htc-zygote, and staff see who has not', async ({ page, demo }) => {
  const packaged = demo.host('packaged', '-self-update', 'package');
  await signIn(page, demo, 'olive');
  await authorize(page, packaged);
  await packaged.said('applied');
  await page.getByRole('link', { name: 'See the machine' }).click();
  await expect(page.getByText('Updated by the package manager')).toBeVisible();

  await signOut(page);
  await signIn(page, demo, 'stan', '/configuration');
  const card = page.getByRole('region', { name: 'htc-zygote' });
  await expect(card).toContainText(zygoteVersion);
  await expect(card).toContainText(/behind/);
});

test('a bad commit is refused and the last good one stays', async ({ page, demo }) => {
  await signIn(page, demo, 'stan', '/configuration');
  await expect(page.getByRole('region', { name: 'Profiles' })).toContainText('sample 1.0');
  demo.commit({ 'profiles/broken.conf': 'FLEET_DESCRIPTION = Bad\nFLEET_RELEASE = sample/9.9\n' });
  await page.getByRole('button', { name: 'Check now' }).click();
  const refused = page.getByRole('main').getByRole('alert').filter({ hasText: 'was refused' });
  await expect(refused).toContainText('sample/9.9');
  await expect(page.getByRole('region', { name: 'Profiles' })).toContainText('sample 1.0');
  demo.commit({ 'profiles/broken.conf': null });
  await expect(refused).toHaveCount(0);

  await page.getByLabel(/branch would change/).fill('main');
  await page.getByRole('button', { name: 'Preview', exact: true }).click();
  await expect(page.getByText(/is valid. It would change 0 machines/)).toBeVisible();
});

test('staff register a key, and the machine joins by itself', async ({ page, demo }) => {
  const host = demo.host('racked', '-registered');
  const key: string = await host.said('key');
  await signIn(page, demo, 'stan', '/register');
  const box = page.getByLabel(/^Paste the key/);
  await box.fill('ssh-rsa AAAA');
  await page.getByRole('button', { name: 'Continue' }).click();
  await expect(page.getByRole('main').getByRole('alert')).toBeVisible();

  await page.getByLabel('Public key file').setInputFiles({ name: 'host.pub', mimeType: 'text/plain', buffer: Buffer.from(key + '\n') });
  await expect(box).toHaveValue(key);
  await page.getByRole('button', { name: 'Continue' }).click();
  await expect(page.getByText(/^([0-9a-f]{4} ){3}[0-9a-f]{4}$/)).toBeVisible();
  await page.getByRole('textbox', { name: 'Name' }).fill('Racked');
  await page.getByRole('button', { name: 'Register', exact: true }).click();
  await expect(page.getByRole('heading', { level: 1, name: 'Racked' })).toBeVisible();
  await host.said('applied');
});

test('the line that installs htc-zygote is shown when the service has it', async ({ page, demo, browserName }) => {
  await signIn(page, demo, 'olive', '/add');
  const line = `curl -fsSL ${demo.url}/install.sh | sh`;
  const session = await (await page.request.get(demo.url + '/web/v1/session')).json();
  if (session.install) {
    expect(session.install).toBe(line);
    expect((await page.request.get(demo.url + '/install.sh')).status()).toBe(200);
  } else {
    // The demo has no installer, since its address is not https.
    await expect(page.getByRole('radio', { name: 'Debian or Ubuntu (.deb)' })).toBeChecked();
    await expect(page.getByText(line)).toHaveCount(0);
    await page.route('**/web/v1/session', async (route) => {
      const response = await route.fetch();
      await route.fulfill({ response, json: { ...(await response.json()), install: line, arches: ['amd64', 'arm64'] } });
    });
    await page.reload();
  }
  await expect(page.getByText(line)).toBeVisible();
  await expect(page.getByRole('radio', { name: 'One-line installer' })).toBeChecked();
  if (browserName === 'chromium') {
    await page.context().grantPermissions(['clipboard-read', 'clipboard-write']);
    await page.getByRole('button', { name: 'Copy' }).click();
    await expect(page.getByRole('button', { name: 'Copied' })).toBeVisible();
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(line);
  }
});

test('the packages of htc-zygote are offered, with the commands that install them', async ({ page, demo, browserName }) => {
  await signIn(page, demo, 'olive', '/add');
  await page.getByText('RHEL, Fedora or Rocky (.rpm)').click();
  await page.getByText('ARM (aarch64)').click();
  const name = 'htc-zygote-1.2.0-1.aarch64.rpm';
  const url = `${demo.url}/download/packages/${name}`;
  const download = await page.request.get(url);
  expect(download.status()).toBe(200);
  expect(download.headers()['content-type']).toBe('application/x-rpm');
  const body = await download.body();
  expect(body.toString()).toBe(`the package ${name}\n`);
  const sum = createHash('sha256').update(body).digest('hex');
  const fetchLine = `curl -fLO ${url}\necho '${sum}  ${name}' | sha256sum -c`;
  const steps = page.getByRole('main').getByRole('listitem');
  await expect(steps).toHaveCount(4);
  await expect(steps.nth(0).locator('pre')).toHaveText(fetchLine);
  await expect(steps.nth(1).locator('pre')).toHaveText(`sudo dnf install ./${name}`);
  // The keys are the service's own, as the installer has them.
  const session = await (await page.request.get(demo.url + '/web/v1/session')).json();
  expect(session.release_keys.length).toBeGreaterThan(0);
  for (const key of session.release_keys) expect(key).toMatch(/^ml-dsa-87:[A-Za-z0-9+/=]+$/);
  await expect(steps.nth(2).locator('pre')).toHaveText(
    `curl -fsS ${demo.url}/release-keys | sudo /usr/sbin/htc-zygote install -service ${demo.url} -release-keys -`,
  );
  expect(await (await page.request.get(demo.url + '/release-keys')).text()).toBe(session.release_keys.map((k: string) => k + '\n').join(''));
  await expect(steps.nth(3).locator('pre')).toHaveText('sudo htc-zygote enroll');
  expect((await (await page.request.get(`${demo.url}/download/packages/SHA256SUMS`)).text()).split('\n')).toContain(`${sum}  ${name}`);
  if (browserName === 'chromium') {
    await page.context().grantPermissions(['clipboard-read', 'clipboard-write']);
    await steps.nth(0).getByRole('button', { name: 'Copy' }).click();
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(fetchLine);
  }

  await page.getByText('Debian or Ubuntu (.deb)').click();
  await expect(page.getByRole('radio', { name: 'x86_64 (Intel or AMD)' })).toBeChecked();
  await expect(steps.nth(1).locator('pre')).toHaveText('sudo apt install ./htc-zygote_1.2.0-1_amd64.deb');
});

test('an owner revokes a machine, which loses its access', async ({ page, demo }) => {
  await signIn(page, demo, 'olive', new URL(labURL).pathname);
  await page.getByRole('button', { name: 'Revoke' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(dialog).toHaveCount(0);
  await page.getByRole('button', { name: 'Revoke' }).click();
  await dialog.getByRole('button', { name: 'Revoke the machine' }).click();
  await expect(page.getByText('Revoked', { exact: true }).first()).toBeVisible();
  expect((await lab.said('ended')).code).toBe('host_revoked');
  await expect(page.getByRole('button', { name: 'Save' })).toHaveCount(0);

  await signOut(page);
  await signIn(page, demo, 'stan', '/audit');
  await expect(page.getByRole('row').filter({ hasText: /Olive Owner.*revoked the machine/ }).first()).toBeVisible();
});

test('a machine can be turned down', async ({ page, demo }) => {
  const host = demo.host('stranger');
  await signIn(page, demo, 'olive');
  await authorize(page, host, 'This is not my machine');
  await expect(page.getByText('This machine was turned down.')).toBeVisible();
  expect((await host.said('ended')).code).toBe('access_denied');
});

test('a person sees who the service takes them to be, and why', async ({ page, demo, browser }) => {
  // Otto's provider sends his groups as isMemberOf, which the service does not read.
  await signIn(page, demo, 'otto');
  await page.getByRole('link', { name: 'Otto Outsider' }).click();
  await expect(page).toHaveURL(demo.url + '/info');
  const main = page.getByRole('main');
  await expect(main.getByText(`${demo.ready.issuer},otto`)).toBeVisible();
  await expect(main.getByText('No.', { exact: true })).toBeVisible();
  await expect(main.getByText('The identity provider sent no “groups” claim.')).toBeVisible();
  await expect(main.getByRole('list', { name: 'Claims in the userinfo response' })).toContainText('isMemberOf');
  await expect(main.getByRole('list', { name: 'Claims in the ID token' })).toContainText('aud');
  await expect(main.getByText('It sent no claim “groups”.')).toBeVisible();

  const context = await browser.newContext();
  const owner = await context.newPage();
  await signIn(owner, demo, 'olive', '/info');
  const table = owner.getByRole('table', { name: 'Groups from the identity provider' });
  await expect(table.getByRole('row', { name: /fleet-members/ })).toContainText('Adding machines');
  await expect(table.getByRole('row', { name: /olive-lab/ })).toContainText('Nothing');
  await expect(owner.getByText('Yes, as a member of “fleet-members”.')).toBeVisible();
  await owner.getByLabel('Access').selectOption('Nothing');
  await expect(table.getByRole('row')).toHaveCount(2);
  await context.close();

  // Ida's groups come only in the ID token.
  const other = await browser.newContext();
  const ida = await other.newPage();
  await signIn(ida, demo, 'ida', '/info');
  await expect(ida.getByText(/^From the ID token, because the userinfo response had none\./)).toBeVisible();
  await expect(ida.getByText('Yes, as a member of “fleet-members”.')).toBeVisible();
  await expect(ida.getByRole('list', { name: 'Claims in the ID token' })).toContainText('groups');
  await expect(ida.getByRole('list', { name: 'Claims in the userinfo response' })).not.toContainText('groups');
  await other.close();
});

test('staff let one person add machines without approval, and withdraw it', async ({ page, demo, browser }) => {
  await signIn(page, demo, 'otto', '/add');
  await expect(page.getByText('Machines you add need staff approval.')).toBeVisible();

  const context = await browser.newContext();
  const staff = await context.newPage();
  await signIn(staff, demo, 'stan');
  await staff.getByRole('link', { name: 'Grants' }).click();
  await staff.getByLabel('Find a person who has signed in').fill('outsider');
  await staff.getByRole('radio', { name: /Otto Outsider/ }).check();
  await staff.getByRole('button', { name: /^Let Otto Outsider \(otto@example\.org, identifier otto\) add machines$/ }).click();
  const row = staff.getByRole('row', { name: /Otto Outsider/ });
  await expect(row).toContainText('Never');
  await expect(row).toContainText('Stan Staff');

  // At the next step, without signing in again.
  const host = demo.host('workbench');
  await authorize(page, host, 'Authorize');
  await host.said('applied');
  await page.goto(demo.url + '/info');
  await expect(page.getByText(/^Yes, granted by Stan Staff on /)).toBeVisible();
  await expect(page.getByText('No.', { exact: true })).toBeVisible();

  await row.getByRole('button', { name: 'Withdraw' }).click();
  await staff.getByRole('dialog').getByRole('button', { name: 'Withdraw' }).click();
  await expect(staff.getByText('No grants yet.')).toBeVisible();
  await context.close();
  await page.goto(demo.url + '/add');
  await expect(page.getByText('Machines you add need staff approval.')).toBeVisible();
});
