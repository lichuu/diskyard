import { test, expect, holdResponse } from './test.mjs';

test.beforeEach(async ({ page }) => {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
});

const refresh = (page) => page.getByRole('button', { name: 'Refresh', exact: true }).first().click();

test('a slow storage report cannot put an old pool back on Overview', async ({ page }) => {
  const pool = (name) => ({ pools: [{ name, kind: 'zfs', sizeBytes: 100, usedBytes: 10, state: 'online' }] });
  const url = '**/api/v1/storage';
  await page.route(url, (route) => route.fulfill({ json: pool('new-pool') }));
  const old = await holdResponse(page, url, pool('old-pool'));
  await refresh(page);
  await old.started;
  await refresh(page);
  const latest = page.getByText('new-pool', { exact: true });
  await expect(latest).toBeVisible();
  await old.finish();
  await expect(latest).toBeVisible();
});

test('a slow job refresh cannot remove a newer job', async ({ page }) => {
  await page.goto('/#/protection');
  const job = page.locator('[data-job="job-backup-docs"]');
  await expect(job).toBeVisible();
  const url = '**/api/v1/jobs';
  const old = await holdResponse(page, url, { jobs: [], runs: [] });
  await refresh(page);
  await old.started;
  const next = page.waitForResponse(url);
  await refresh(page);
  await next;
  await old.finish();
  await expect(job).toBeVisible();
});

test('a slow settings refresh cannot undo the latest one', async ({ page }) => {
  await page.goto('/#/system');
  const host = page.getByLabel('Server address for shares');
  await expect(host).toBeVisible();
  const url = '**/api/v1/config';
  await page.route(url, (route) => route.fulfill({ json: { shareHost: 'new.example.com' } }));
  const old = await holdResponse(page, url, { shareHost: 'old.example.com' });
  await refresh(page);
  await old.started;
  await refresh(page);
  await expect(host).toHaveValue('new.example.com');
  await old.finish();
  await expect(host).toHaveValue('new.example.com');
});

test('discarding single sign-on settings clears the typed secret too', async ({ page }) => {
  await page.goto('/#/system');
  const details = page.locator('summary').filter({ hasText: 'Single sign-on' });
  const enable = page.getByLabel('Single sign-on (OIDC)');
  const secret = page.getByLabel('Client secret');
  await details.click();
  await enable.check();
  await secret.fill('discard-me');
  await page.getByRole('button', { name: 'Accounts', exact: true }).click();
  const reload = page.waitForResponse('**/api/v1/config');
  await page.getByRole('button', { name: 'Discard Changes' }).click();
  await reload;
  await page.locator('.subtab').filter({ hasText: 'Settings' }).click();
  await details.click();
  await enable.check();
  await expect(secret).toHaveValue('');
});

test('a replacement disk is no longer selected after another disk takes its path', async ({ page }) => {
  await page.goto('/#/storage');
  const tank = page.locator('li[data-pool="tank"]');
  await tank.getByRole('button', { name: /^Actions for/ }).click();
  await page.getByRole('menuitem', { name: /^Replace disk/ }).click();
  const chosen = tank.locator('input[name="replace-disk"][value="/dev/sdd"]');
  await chosen.check();
  await page.route('**/api/v1/storage', async (route) => {
    const json = await (await route.fetch()).json();
    const disk = json.disks.find((d) => d.path === '/dev/sdd');
    disk.serial = 'another-serial';
    disk.model = 'Another disk';
    await route.fulfill({ json });
  });
  await page.getByRole('button', { name: 'More', exact: true }).click();
  await page.getByRole('menuitem', { name: /^Rescan/ }).click();
  await expect(tank).toContainText('Another disk');
  await expect(tank.locator('input[name="replace-disk"]:checked')).toHaveCount(0);
});
