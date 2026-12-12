import { test, expect } from '@playwright/test';

// A scrub started from the Storage page runs on the server: the dialog
// follows it, the page lists it with its progress, and it can be stopped.
for (const width of [390, 1366]) {
  test(`a storage operation shows its progress at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    await page.setViewportSize({ width, height: 850 });
    await page.goto('/');
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Recovery Readiness' })).toBeVisible();
    if (width < 600) await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
    await expect(page.locator('main h1')).toContainText('Storage');

    const tank = page.locator('table.cards tr', { hasText: 'tank' }).first();
    await tank.getByRole('button', { name: 'Scrub', exact: true }).click();
    const dialog = page.getByRole('dialog');
    await dialog.getByRole('button', { name: 'Execute Plan' }).click();
    await expect(page.getByRole('heading', { name: 'Running on the server' })).toBeVisible();
    await expect(page.getByRole('progressbar').first()).toBeVisible();
    // The dialog itself follows the operation's progress.
    await expect(page.getByRole('dialog').getByText(/% done/)).toBeVisible({ timeout: 10000 });
    await page.screenshot({ path: `../.dev/browser-results/storage-op-dialog-${width}.png` });
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);

    await page.getByRole('button', { name: 'Close', exact: true }).click();
    const ops = page.locator('.card', { hasText: 'Storage operations' });
    await expect(ops).toContainText('Running');
    await expect(tank).toContainText(/Scrub: .*% done/);
    await page.screenshot({ path: `../.dev/browser-results/storage-op-page-${width}.png`, fullPage: true });
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);

    await ops.getByRole('button', { name: 'Stop', exact: true }).click();
    await expect(ops).toContainText('Stopped');
    await expect(tank).not.toContainText(/Scrub: .*% done/);
    expect(errors).toEqual([]);
  });
}
