import AxeBuilder from '@axe-core/playwright';
import fs from 'node:fs';
import path from 'node:path';
import { expect, signIn, test, type Demo } from '../fixtures';
import type { Page } from '@playwright/test';

// A fleet of 2000 machines, three of which talk to the service.
test.use({ machines: 2000 });

const shots = process.env.E2E_SCREENSHOTS;
const names = (page: Page) => page.getByRole('table', { name: 'Machines' }).locator('tbody tr a');
const header = (page: Page, name: string) => page.getByRole('columnheader', { name, exact: true });

async function look(page: Page, name: string) {
  const { violations } = await new AxeBuilder({ page }).analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.html).join(' ')}`), name).toEqual([]);
  const wide = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
  expect(wide, `${name} is wider than the screen`).toBeLessThanOrEqual(0);
  if (shots) await page.screenshot({ path: path.join(shots, `${name}.png`) });
}

test('a view of the fleet is in the address and survives a reload', async ({ page, demo }) => {
  await signIn(page, demo, 'stan', '/fleet?view=software');
  const status = page.getByRole('region', { name: 'Machines', exact: true }).getByRole('status');
  await expect(status).toHaveText('2,000 total');
  await expect(names(page)).toHaveCount(50);

  await header(page, 'htc-zygote').getByRole('button').click();
  await header(page, 'htc-zygote').getByRole('button').click();
  await expect(header(page, 'htc-zygote')).toHaveAttribute('aria-sort', 'descending');
  await expect(page.getByRole('row').nth(1)).toContainText('v1.10.0-rc1');
  await page.getByLabel('State', { exact: true }).selectOption('running');
  await page.getByLabel('Profile').selectOption('next');
  await page.getByLabel('Find').fill('physics');
  await expect(status).toHaveText('0 of 2,000');
  await expect(page.getByText('Nothing matches these filters.')).toBeVisible();
  await page.getByLabel('Find').fill('library');
  await expect(status).toHaveText(/^[1-9]\d* of 2,000$/);
  const [count, first] = [await status.textContent(), await names(page).first().textContent()];
  await look(page, 'fleet-2000-desktop');

  await page.reload();
  await expect(status).toHaveText(count!);
  await expect(names(page).first()).toHaveText(first!);
  await expect(page.getByLabel('Find')).toHaveValue('library');
  await expect(header(page, 'htc-zygote')).toHaveAttribute('aria-sort', 'descending');

  await names(page).first().click();
  await expect(page.getByRole('heading', { level: 1, name: first! })).toBeVisible();
  await page.goBack();
  await expect(status).toHaveText(count!);

  await page.getByRole('button', { name: 'Clear filters' }).click();
  await expect(status).toHaveText('2,000 total');
  await page.getByRole('button', { name: 'Next' }).click();
  await expect(page.getByText('Page 2 of 40')).toBeVisible();
  await expect(page).toHaveURL(/page=2/);
});

test('a phone sorts with a list', async ({ page, demo }) => {
  await page.setViewportSize({ width: 360, height: 740 });
  await signIn(page, demo, 'stan', '/fleet?view=software');
  await expect(header(page, 'Machine')).toBeHidden();
  await page.getByLabel('Sort by').selectOption({ label: 'Last contact, oldest first' });
  await expect(page).toHaveURL(/sort=seen/);
  await expect(page.getByText(/[56] days ago/).first()).toBeVisible();
  await look(page, 'fleet-2000-phone');
});

test('staff search the audit log and download what they found', async ({ page, demo }) => {
  await signIn(page, demo, 'stan', '/audit');
  const log = page.getByRole('table', { name: 'Audit log' });
  const status = page.getByRole('status');
  await expect(status).toHaveText(/^[\d,]+ total$/);
  await page.getByLabel('Event').selectOption('fleet.machine.revoked');
  await expect(status).toHaveText(/^\d+ of [\d,]+$/);
  await expect(log.getByText('revoked the machine').first()).toBeVisible();
  await expect(log.getByText('registered the machine’s key')).toHaveCount(0);
  await page.getByLabel('Who').fill('abbott');
  await expect(page).toHaveURL(/actor=abbott/);
  await expect(log.getByRole('row').nth(1)).toContainText('Abbott');
  const count = Number((await status.textContent())!.split(' ')[0]);
  const [download] = await Promise.all([page.waitForEvent('download'), page.getByRole('link', { name: 'Download as JSON lines' }).click()]);
  const lines = fs.readFileSync(await download.path(), 'utf8').trim().split('\n').map((l) => JSON.parse(l));
  expect(lines).toHaveLength(count);
  expect(lines.every((l) => l.event === 'fleet.machine.revoked' && /Abbott/.test(l.who))).toBe(true);

  await page.getByRole('button', { name: 'Clear filters' }).click();
  await page.getByLabel('Source').selectOption('machine');
  await expect(log.getByText('From the machine').first()).toBeVisible();
  await page.getByLabel('From', { exact: true }).fill('2020-01-01T00:00');
  await page.getByLabel('Until').fill('2020-01-02T00:00');
  await expect(page.getByText('Nothing matches these filters.')).toBeVisible();
  await page.reload();
  await expect(page.getByLabel('Until')).toHaveValue('2020-01-02T00:00');
  await page.getByRole('button', { name: 'Clear filters' }).click();
  await header(page, 'Who').getByRole('button').click();
  await expect(header(page, 'Who')).toHaveAttribute('aria-sort', 'ascending');
  await look(page, 'audit-2000-desktop');
  await page.setViewportSize({ width: 360, height: 740 });
  await look(page, 'audit-2000-phone');
});

async function open(page: Page, demo: Demo, who: string, name: string) {
  await signIn(page, demo, who, '/?q=live');
  await page.getByRole('link', { name }).click();
  await page.getByRole('button', { name: /^Logs/ }).click();
  await expect(page.getByRole('button', { name: /^Logs/ })).toHaveAttribute('aria-expanded', 'true');
}

test('staff read, search, follow and download a log, and its owner only those of htc-zygote', async ({ page, demo }) => {
  await open(page, demo, 'olive', 'live-1');
  const card = page.getByRole('region', { name: 'Logs' });
  const lines = page.getByRole('region', { name: 'Lines of the log' });
  // The release's components are for staff; the owner is offered htc-zygote's log.
  const sources = card.getByLabel('Log', { exact: true }).locator('option');
  await expect(sources.filter({ hasText: /^agent / })).toHaveCount(1);
  await expect(sources.filter({ hasText: /^(worker|monitor) / })).toHaveCount(0);
  const machine = new URL(page.url()).pathname;
  await page.context().clearCookies();
  await signIn(page, demo, 'stan', machine);
  const logs = page.getByRole('button', { name: /^Logs/ });
  if ((await logs.getAttribute('aria-expanded')) !== 'true') await logs.click();
  await expect(logs).toHaveAttribute('aria-expanded', 'true');
  await card.getByLabel('Log', { exact: true }).selectOption({ label: await card.getByRole('option', { name: /^worker/ }).innerText() });
  await expect(page).toHaveURL(/log-source=worker/);
  await card.getByLabel('Follow').check();
  // What a machine sends is text, without what would steer a terminal.
  await expect(lines.getByText('job 4711.0 is called <b>simulation</b>').first()).toBeVisible({ timeout: 40_000 });
  await expect(lines.getByText(/^INFO heartbeat sent/).first()).toBeVisible();
  const before = await lines.locator('time').count();
  await expect.poll(() => lines.locator('time').count(), { timeout: 30_000 }).toBeGreaterThan(before);
  await card.scrollIntoViewIfNeeded();
  await look(page, 'logs-desktop');

  await card.getByLabel('Search').fill('HEARTBEAT pool');
  await expect(page).toHaveURL(/log-q=HEARTBEAT\+pool/);
  await expect(lines.getByText(/^starting/)).toHaveCount(0);
  await expect(lines.getByText(/heartbeat/).first()).toBeVisible();
  const [download] = await Promise.all([page.waitForEvent('download'), card.getByRole('link', { name: 'Download' }).click()]);
  const text = fs.readFileSync(await download.path(), 'utf8').trim().split('\n');
  expect(text.length).toBeGreaterThan(0);
  expect(text.every((l) => /^\d{4}-\d\d-\d\dT[\d:.]+Z INFO heartbeat sent to the pool$/.test(l))).toBe(true);

  await card.getByLabel('Until').fill('2020-01-01T00:00');
  await expect(card.getByText('No matching lines.')).toBeVisible();
  await expect(card.getByLabel('Follow')).toBeDisabled();
  await page.setViewportSize({ width: 360, height: 740 });
  await card.getByRole('button', { name: 'Clear filters' }).click();
  await expect(lines.locator('time').first()).toBeVisible();
  await card.scrollIntoViewIfNeeded();
  await look(page, 'logs-phone');
});

test('a machine whose owner turned the logs off says so', async ({ page, demo }) => {
  await open(page, demo, 'olive', 'live-3');
  await expect(page.getByText('The owner turned off log sending.')).toBeVisible();
  await page.getByRole('button', { name: /^Audit log/ }).click();
  const audit = page.getByRole('region', { name: 'Audit log' }).first();
  await expect(audit.getByText('From the machine', { exact: true }).nth(1)).toBeVisible();
});

// both checks a page in light and dark, and keeps pictures of the whole of it.
async function both(page: Page, name: string) {
  for (const colorScheme of ['light', 'dark'] as const) {
    await page.emulateMedia({ colorScheme });
    await page.waitForLoadState('networkidle');
    await page.evaluate(() => window.scrollTo(0, 0));
    const { violations } = await new AxeBuilder({ page }).analyze();
    expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.html).join(' ')}`), `${name} ${colorScheme}`).toEqual([]);
    if (shots) await page.screenshot({ path: path.join(shots, `${name}-${colorScheme}.png`), fullPage: true });
  }
  await page.emulateMedia({ colorScheme: 'light' });
}

test('an owner sees what the machines did, on their list and on a machine', async ({ page, demo }) => {
  await signIn(page, demo, 'olive', '/?sort=-work');
  const summary = page.getByRole('region', { name: 'What your machines did' });
  await expect(summary.getByText('Running jobs')).toBeVisible();
  const table = page.getByRole('table', { name: 'Machines' });
  await expect(table.locator('tbody tr').first().getByRole('img')).toBeVisible();
  await both(page, 'contribution-mine');

  // The machines that did the most have days of activity; one of them was
  // updated.
  const links = await table.locator('tbody tr a').evaluateAll((as) => as.slice(0, 5).map((a) => a.getAttribute('href') ?? ''));
  const lane = page.getByRole('slider', { name: /^Status of / });
  let updated = '';
  for (const href of links) {
    await page.goto(demo.url + href);
    await expect(lane).toBeVisible();
    if ((await page.getByRole('table', { name: 'What happened' }).getByText('Software updated').count()) > 0) {
      updated = href;
      break;
    }
  }
  expect(updated, 'a machine with an update').not.toBe('');
  await lane.focus();
  const last = await lane.getAttribute('aria-valuetext');
  await page.keyboard.press('Home');
  await expect(lane).not.toHaveAttribute('aria-valuetext', last!);
  await expect(page.getByText('What this machine has done')).toBeVisible();
  await both(page, 'contribution-machine-7d');
  const periods = page.getByRole('group', { name: 'Period' }).first();
  await periods.getByRole('button', { name: '24 h' }).click();
  await expect(page).toHaveURL(/period=24h/);
  await both(page, 'contribution-machine-24h');

  await page.goto(demo.url + '/leaderboard');
  await expect(page.getByRole('table').getByText(/^You/).first()).toBeVisible();
  await both(page, 'leaderboard-people');
  for (const unit of ['Teams', 'Institutions']) {
    await page.getByRole('button', { name: unit, exact: true }).click();
    await expect(page).toHaveURL(new RegExp(`unit=${unit.toLowerCase()}`));
    await expect(page.getByRole('paragraph').filter({ hasText: 'How to read: the rank follows' })).toBeVisible();
    await both(page, `leaderboard-${unit.toLowerCase()}`);
  }
});

test('staff chart the hours of the machines they select', async ({ page, demo }) => {
  await signIn(page, demo, 'stan');
  const asked = Date.now();
  await page.goto(demo.url + '/fleet');
  const chosen = page.getByText(/^[\d,]+ of 2,000 machines selected$/);
  await expect(chosen).toHaveText('2,000 of 2,000 machines selected');
  const bars = page.getByRole('slider', { name: /^How the 2,000 selected machines spent each hour/ });
  await expect(bars).toBeVisible();
  test.info().annotations.push({ type: 'fleet page with 2000 machines', description: `${Date.now() - asked} ms to the chart` });
  const table = page.getByRole('table', { name: 'Machines in the fleet' });
  await expect(table.getByRole('img').first()).toBeVisible();
  await both(page, 'contribution-fleet');
  await table.locator('tbody tr').first().getByRole('link').first().click();
  await expect(page.getByRole('slider', { name: /^Status of / })).toBeVisible();
  await both(page, 'contribution-machine-staff');
  await page.goBack();

  // Only the machines with days of activity.
  const fleet = await (await page.request.get(demo.url + '/web/v1/fleet/activity?period=7d')).json();
  const known = (m: { totals: { states: Record<string, number> } }) =>
    Object.entries(m.totals.states).reduce((n, [state, seconds]) => n + (state === 'off' ? 0 : seconds), 0);
  const full: string[] = fleet.machines.filter((m: { totals: { states: Record<string, number> } }) => known(m) > 100 * 3600).map((m: { label: string }) => m.label);
  expect(full).toHaveLength(20);
  await page.getByRole('button', { name: 'Select none' }).click();
  for (const label of full) {
    await page.getByLabel('Find').fill(label);
    await table.getByRole('checkbox', { name: `Show ${label} in the chart`, exact: true }).check();
  }
  await page.getByLabel('Find').fill('');
  await expect(chosen).toHaveText('20 of 2,000 machines selected');
  await expect(page.getByRole('slider', { name: /^How the 20 selected machines/ })).toBeVisible();
  await both(page, 'contribution-fleet-20');

  await page.getByRole('button', { name: 'Select none' }).click();
  await expect(page.getByText('No machines selected. Choose some in the table below.')).toBeVisible();
  await table.getByRole('checkbox').nth(0).check();
  await table.getByRole('checkbox').nth(1).check();
  await expect(chosen).toHaveText('2 of 2,000 machines selected');
  await expect(page.getByRole('slider', { name: /^How the 2 selected machines/ })).toBeVisible();
  await page.getByLabel('Find').fill('library');
  await page.getByRole('button', { name: /^Select only these/ }).click();
  await expect(chosen).toHaveText(/^[1-9][\d,]* of 2,000 machines selected$/);
  await both(page, 'contribution-fleet-some');
  await page.getByRole('button', { name: 'Select all', exact: true }).click();
  await expect(chosen).toHaveText('2,000 of 2,000 machines selected');
});
