import { test, expect } from '@playwright/test';

// A disk's open row shows its temperature, its error counts and a day of
// temperature readings; an alert about a disk opens that disk.

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

test.beforeEach(async ({ page }) => {
  await signIn(page);
});

test('a disk alert opens the disk, with its temperature and error counts', async ({ page }) => {
  await page.route('**/api/v1/alerts', async (route) => {
    const res = await route.fetch();
    const body = await res.json();
    body.active = [
      { key: 'disk:sdb:link-errors', source: 'storage', level: 'warning', message: 'Disk sdb logged new CRC errors: 3, up from 0.', firstSeen: '2026-12-15T08:00:00Z', lastSeen: '2026-12-15T08:00:00Z' },
    ];
    await route.fulfill({ response: res, json: body });
  });
  await page.goto('/#/system/alerts');
  const row = page.getByRole('link', { name: /Disk sdb logged new CRC errors/ });
  await expect(row).toHaveAttribute('href', '#/storage');
  await row.click();
  await expect(page.locator('main h1')).toContainText('Storage');
  const toggle = page.getByRole('button', { name: /Details of .*\(sdb\)/ });
  await expect(toggle).toHaveAttribute('aria-expanded', 'true');
  const disk = page.locator('li[data-disk="sdb"]');
  for (const fact of ['Temperature', 'Peak temperature', 'Uncorrectable errors', 'CRC errors', 'Powered on', 'Self-test']) {
    await expect(disk.locator('dt', { hasText: fact }).first()).toBeVisible();
  }
  // The chart reads out a temperature, with the warning limit drawn on it.
  const chart = disk.getByRole('slider', { name: /^Temperature of .* over 24 hours$/ });
  await expect(chart).toBeVisible();
  await expect(chart).toHaveAttribute('aria-valuetext', /^\d+°C at /);
  await expect(disk.locator('svg line.warn')).toHaveCount(1);
});

test('a disk with uncorrectable errors is a warning until its count is acknowledged', async ({ page }) => {
  await page.goto('/#/storage');
  const disk = page.locator('li[data-disk="sdh"]');
  await expect(disk.locator('.badge.state')).toHaveText('Wearing out');
  await disk.getByRole('button', { name: /^Details of/ }).click();
  await expect(disk.locator('dd', { hasText: 'Wearing out: 214 reported uncorrectable errors' })).toBeVisible();
  const ack = disk.getByRole('button', { name: 'Acknowledge' });
  await ack.click();
  await expect(ack).toHaveCount(0);
  await expect(disk.locator('.badge.state')).toHaveCount(0);
  await expect(disk.locator('dd', { hasText: /^Healthy$/ })).toBeVisible();
  // Kept on the server: a reload still shows it acknowledged.
  await page.reload();
  await expect(page.locator('li[data-disk="sdh"] .badge.state')).toHaveCount(0);
});
