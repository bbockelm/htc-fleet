import AxeBuilder from '@axe-core/playwright';
import type { Page } from '@playwright/test';
import { expect, signIn, test } from '../fixtures';

// olive owns live-1.
test.use({ machines: 1 });

async function accessible(page: Page) {
  const { violations } = await new AxeBuilder({ page }).analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.html).join(' ')}`)).toEqual([]);
}

test('a team is made visible, takes members, joins an institution and gets machines', async ({ page, demo, browser }) => {
  // olive creates a team, which only she and staff see.
  await signIn(page, demo, 'olive', '/teams');
  await page.getByRole('textbox', { name: 'Name' }).fill('Chen Lab');
  await page.getByRole('button', { name: 'Create' }).click();
  await expect(page.getByRole('heading', { level: 1, name: 'Chen Lab' })).toBeVisible();
  await expect(page.getByText('Not yet: only its members and staff see it')).toBeVisible();
  const teamPath = new URL(page.url()).pathname;
  await accessible(page);

  const others = await browser.newContext();
  const otto = await others.newPage();
  await signIn(otto, demo, 'otto', '/teams');
  await expect(otto.getByRole('heading', { name: 'All teams' })).toBeVisible();
  await expect(otto.getByRole('link', { name: 'Chen Lab' })).toHaveCount(0);
  await otto.goto(demo.url + teamPath);
  await expect(otto.getByText('There is no such team, or it is not visible yet.')).toBeVisible();

  // Staff make it visible, and make an institution whose admins are olive-lab.
  const staffContext = await browser.newContext();
  const stan = await staffContext.newPage();
  await signIn(stan, demo, 'stan', teamPath);
  // It changes when the service has changed it.
  await stan.getByRole('checkbox', { name: /Visible/ }).click();
  await expect(stan.getByRole('checkbox', { name: /Visible/ })).toBeChecked();
  await expect(stan.getByText('Yes: anyone signed in can see it')).toBeVisible();
  await stan.goto(demo.url + '/institutions');
  await stan.getByRole('textbox', { name: 'Name' }).fill('UW–Madison');
  await stan.getByRole('textbox', { name: 'Admin groups, one to a line' }).fill('olive-lab');
  await stan.getByRole('button', { name: 'Create' }).click();
  await expect(stan.getByRole('link', { name: 'UW–Madison' })).toBeVisible();
  await accessible(stan);

  // otto asks to join; olive approves.
  await otto.goto(demo.url + teamPath);
  await otto.getByRole('textbox', { name: 'Note to the leads (optional)' }).fill('New postdoc');
  await otto.getByRole('button', { name: 'Ask to join' }).click();
  await expect(otto.getByRole('button', { name: 'Withdraw the request' })).toBeVisible();
  await expect(otto.getByRole('region', { name: 'Members' })).toHaveCount(0);

  await page.reload();
  const asking = page.getByRole('region', { name: 'Asking to join' });
  await expect(asking).toContainText('New postdoc');
  await accessible(page);
  await asking.getByRole('button', { name: 'Approve Otto Outsider' }).click();
  await expect(page.getByRole('region', { name: 'Members' })).toContainText('Otto Outsider');
  // With otto in it, olive, its only lead, cannot leave.
  await expect(page.getByRole('button', { name: 'Leave Chen Lab' })).toBeDisabled();

  await otto.reload();
  await expect(otto.getByRole('region', { name: 'Members' })).toContainText('Olive Owner');
  await expect(otto.getByRole('button', { name: 'Leave Chen Lab' })).toBeVisible();

  // olive asks the institution, and approves as one of its admins, by group.
  const institution = page.getByRole('region', { name: 'Institution' });
  await institution.getByLabel('Institution', { exact: true }).selectOption({ label: 'UW–Madison' });
  await institution.getByRole('button', { name: 'Ask to join' }).click();
  await expect(institution).toContainText('Asked to join UW–Madison');
  await page.goto(demo.url + '/institutions');
  await page.getByRole('link', { name: 'UW–Madison' }).click();
  await expect(page.getByText('Admin', { exact: true })).toBeVisible();
  await page.getByRole('button', { name: 'Approve Chen Lab' }).click();
  await expect(page.getByRole('region', { name: 'Teams', exact: true }).getByRole('link', { name: 'Chen Lab' })).toBeVisible();
  await accessible(page);

  // Her machine counts toward the team.
  await page.goto(demo.url + '/teams');
  const machines = page.getByRole('region', { name: 'What your machines count toward' });
  await machines.getByLabel('Team that live-1.demo.example.org counts toward').selectOption({ label: 'Chen Lab' });
  await machines.getByRole('button', { name: 'Save the team of live-1.demo.example.org' }).click();
  await expect(machines).toContainText('It can change again from');
  await expect(machines.getByLabel('Team that live-1.demo.example.org counts toward')).toBeDisabled();
  await accessible(page);

  // Anyone signed in sees the team and its institution on the leaderboard.
  await otto.goto(demo.url + '/leaderboard');
  await otto.getByRole('button', { name: 'Teams', exact: true }).click();
  await expect(otto).toHaveURL(/unit=teams/);
  const row = otto.getByRole('row', { name: /Chen Lab/ });
  await expect(row).toContainText('UW–Madison');
  await expect(row).toContainText('1');
  await otto.getByRole('button', { name: 'Institutions', exact: true }).click();
  await expect(otto).toHaveURL(/unit=institutions/);
  await expect(otto.getByRole('row', { name: /UW–Madison/ })).toBeVisible();
  await accessible(otto);

  await others.close();
  await staffContext.close();
});
