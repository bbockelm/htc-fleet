import AxeBuilder from '@axe-core/playwright';
import { expect, signIn, test } from '../fixtures';

test('staff approve a list of known machines, and those that agree join by themselves', async ({ page, demo }) => {
  const agrees = demo.host('known-1.example.org', '-serial', 'K-0001');
  const differs = demo.host('known-2.example.org', '-serial', 'K-0002');
  const [a, b] = await Promise.all([agrees.said('thumbprint'), differs.said('thumbprint')]);
  await Promise.all([agrees.said('enrolled'), differs.said('enrolled')]);
  // The keys of machines that have not asked.
  const unseen = ['A'.repeat(43), 'B'.repeat(42) + 'A'];
  const csv = [
    'Serial,Thumbprint,Hostname,Room',
    `K-0001,${a},KNOWN-1.example.org,120`,
    `K-9999,${b},known-2.example.org,120`,
    `,${unseen[0]},known-3.example.org,121`,
    `,${unseen[1]},known-4.example.org,121`,
  ].join('\r\n');
  const accessible = async () => {
    const { violations } = await new AxeBuilder({ page }).analyze();
    expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.html).join(' ')}`)).toEqual([]);
  };

  await signIn(page, demo, 'stan', '/lists');
  await page.getByRole('link', { name: 'Upload a list' }).click();
  await page.getByLabel('CSV file').setInputFiles({ name: 'lab.csv', mimeType: 'text/csv', buffer: Buffer.from('thumbprint\nnot a key\n') });
  await page.getByRole('textbox', { name: 'Name' }).fill('Lab 120');
  await page.getByRole('textbox', { name: 'Where the keys come from' }).fill('Jamf inventory');
  await page.getByRole('button', { name: 'Check the list' }).click();
  await expect(page.getByRole('main').getByRole('alert')).toContainText('line 2');

  await page.getByLabel('CSV file').setInputFiles({ name: 'lab.csv', mimeType: 'text/csv', buffer: Buffer.from(csv) });
  await page.getByRole('button', { name: 'Check the list' }).click();
  await expect(page.getByRole('row', { name: /known-1/ })).toContainText('Joins now');
  await expect(page.getByRole('row', { name: /known-1/ })).toContainText('just now');
  const second = page.getByRole('row', { name: /known-2/ });
  await expect(second).toContainText('Look at it');
  await expect(second).toContainText('The list has the serial number K-9999, and the machine says K-0002.');
  await expect(page.getByRole('row', { name: /known-3/ })).toContainText('Joins when it asks');
  await expect(page.getByText('Not read: the columns Room.')).toBeVisible();
  await accessible();
  expect(agrees.events.some((e) => e.event === 'joined')).toBe(false);

  await expect(page.getByRole('button', { name: 'Approve 3 machines' })).toBeVisible();
  await second.getByRole('checkbox', { name: 'Approve it anyway' }).check();
  await page.getByRole('button', { name: 'Approve 4 machines' }).click();
  await expect(page.getByRole('heading', { level: 1, name: 'Lab 120' })).toBeVisible();
  await agrees.said('joined');
  await expect(page.getByRole('row', { name: /KNOWN-1/ })).toContainText('Joined');
  await expect(page.getByRole('row', { name: /KNOWN-1/ }).getByRole('link', { name: 'known-1.example.org' })).toBeVisible();
  await expect(page.getByRole('row', { name: /known-2/ })).toContainText('Not yet');
  await expect(page.getByRole('row', { name: /known-3/ })).toContainText('Not yet');
  await accessible();

  await page.getByRole('button', { name: 'Take off known-3.example.org' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Take off' }).click();
  await expect(page.getByRole('row', { name: /known-3/ })).toContainText('Withdrawn');
  await expect(page.getByRole('row', { name: /known-4/ })).toContainText('Not yet');

  await page.getByRole('button', { name: 'Withdraw', exact: true }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Withdraw' }).click();
  await expect(page.getByRole('row', { name: /known-4/ })).toContainText('Withdrawn');
  await expect(page.getByRole('row', { name: /known-2/ })).toContainText('Withdrawn');
  await expect(page.getByRole('button', { name: 'Withdraw', exact: true })).toHaveCount(0);

  await page.getByRole('link', { name: 'Machine lists' }).click();
  await expect(page.getByRole('row', { name: /Lab 120/ })).toContainText('Stan Staff');
  expect(differs.events.some((e) => e.event === 'joined')).toBe(false);
});
