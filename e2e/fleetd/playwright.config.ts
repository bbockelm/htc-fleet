import { defineConfig, devices } from '@playwright/test';

// E2E_BROWSERS picks the browsers: a space- or comma-separated list of
// chromium, webkit and firefox. Each starts a demo of its own.
const known: Record<string, (typeof devices)[string]> = {
  chromium: devices['Desktop Chrome'],
  webkit: devices['Desktop Safari'],
  firefox: devices['Desktop Firefox'],
};

export default defineConfig({
  testDir: './tests',
  globalSetup: './global-setup.ts',
  // The tests of a file run in order against one demo.
  fullyParallel: false,
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: 0,
  timeout: 60_000,
  expect: { timeout: 15_000 },
  reporter: process.env.CI ? [['list'], ['html', { open: 'never' }]] : 'list',
  use: {
    actionTimeout: 10_000,
    navigationTimeout: 15_000,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
  },
  projects: (process.env.E2E_BROWSERS ?? 'chromium')
    .split(/[\s,]+/)
    .filter(Boolean)
    .map((name) => {
      if (!known[name]) throw new Error(`E2E_BROWSERS: unknown browser ${name}`);
      return { name, use: { ...known[name] } };
    }),
});
