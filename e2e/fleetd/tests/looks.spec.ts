import AxeBuilder from '@axe-core/playwright';
import path from 'node:path';
import { authorize, expect, signIn, test } from '../fixtures';

// Every page, on a desktop and on a phone, in light and dark. E2E_SCREENSHOTS
// names a directory to keep pictures in.
const shots = process.env.E2E_SCREENSHOTS;
const looks = [
  { name: 'desktop-light', colorScheme: 'light', viewport: { width: 1280, height: 900 } },
  { name: 'desktop-dark', colorScheme: 'dark', viewport: { width: 1280, height: 900 } },
  { name: 'phone-light', colorScheme: 'light', viewport: { width: 360, height: 740 } },
  { name: 'phone-dark', colorScheme: 'dark', viewport: { width: 360, height: 740 } },
] as const;

for (const look of looks) {
  test.describe(look.name, () => {
    test.use({ colorScheme: look.colorScheme, viewport: look.viewport });
    test('every page is accessible and fits', async ({ page, demo }) => {
      test.setTimeout(120_000);
      const host = demo.host(`a-machine-with-quite-a-long-name-${look.name}.department.example.org`);
      const waiting = demo.host(`unclaimed-${look.name}`);
      const { user_code } = await waiting.said('enrolled');

      const check = async (name: string) => {
        const { violations } = await new AxeBuilder({ page }).analyze();
        expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.html).join(' ')}`), name).toEqual([]);
        const wide = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
        expect(wide, `${name} is wider than the screen`).toBeLessThanOrEqual(0);
        if (shots) await page.screenshot({ path: path.join(shots, `${name}-${look.name}.png`), fullPage: true });
      };

      await page.goto(demo.url);
      await expect(page.getByRole('link', { name: 'Sign in' })).toBeVisible();
      await check('signin');
      await signIn(page, demo, 'stan');
      await authorize(page, host);
      await host.said('applied');
      await page.getByRole('link', { name: 'See the machine' }).click();
      await expect(page.getByText('Running the latest configuration.')).toBeVisible();
      await check('machine');
      const closed = page.getByRole('main').locator('section > h2 > button[aria-expanded="false"]');
      while ((await closed.count()) > 0) await closed.first().click();
      await expect(page.getByRole('table', { name: 'Audit log' })).toBeVisible();
      await check('machine-open');
      for (const [name, at, seen] of [
        ['machines', '/', host],
        ['add', '/add', 'Install htc-zygote'],
        ['authorize', `/authorize?user_code=${user_code}`, 'Claim the machine'],
        // A table of one row has no filters unless the address sets one.
        ['fleet', `/fleet?q=${look.name}`, 'Find'],
        ['approvals', '/approvals', 'No machines are waiting for approval.'],
        ['register', '/register', 'public key'],
        ['lists', '/lists', 'Add a list'],
        ['upload', '/lists/new', 'Paste the list'],
        ['configuration', '/configuration', 'Trusted keys'],
        ['audit', '/audit', 'Stan Staff'],
        ['info', '/info', 'Identity'],
        ['grants', '/grants', 'Find a person who has signed in'],
      ] as const) {
        await page.goto(demo.url + at);
        await expect(page.getByRole('main').getByText(typeof seen === 'string' ? seen : look.name).first()).toBeVisible();
        await check(name);
      }
      if (look.viewport.width < 768) {
        await page.getByRole('button', { name: 'Menu' }).click();
        await expect(page.getByRole('link', { name: 'Configuration' })).toBeVisible();
        await check('menu');
        await page.getByRole('link', { name: 'Configuration' }).click();
        await expect(page.getByRole('link', { name: 'Configuration' })).toBeHidden();
      }
    });
  });
}
