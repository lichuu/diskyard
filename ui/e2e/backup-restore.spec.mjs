import { test, expect } from '@playwright/test';

// Restoring from a backup job in the demo: pick a snapshot, browse into it,
// restore one file beside the original in the background, and see that
// replacing the original needs the box ticked. At phone and laptop widths.
for (const width of [390, 1366]) {
  test(`restore a file from a backup at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    page.on('response', (r) => {
      if (r.status() >= 400) errors.push(`${r.status()} ${r.url()}`);
    });
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/');
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Recovery Readiness' })).toBeVisible();
    if (width < 700) await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await page.getByRole('button', { name: 'Protection', exact: true }).filter({ visible: true }).click();

    const row = page.getByRole('row').filter({ hasText: 'Nightly Restic Backup (documents)' });
    await row.getByRole('button', { name: 'Restore', exact: true }).click();
    const panel = page.locator('.card').filter({ hasText: 'Restore from backup — Nightly Restic Backup (documents)' }).first();
    await expect(panel.getByRole('button', { name: 'Browse' }).first()).toBeVisible();
    await panel.getByRole('button', { name: 'Browse' }).first().click();
    await expect(panel.getByRole('button', { name: 'Documents/' })).toBeVisible();
    await panel.getByRole('button', { name: 'Documents/' }).click();
    const file = panel.getByRole('row').filter({ hasText: 'report.pdf' });
    await file.getByRole('button', { name: 'Restore…' }).click();

    await expect(panel.getByLabel('Into a new folder — nothing is overwritten')).toBeChecked();
    await expect(panel.getByText(/goes into a new folder "diskyard-restore-…" in \/srv\/documents\/Documents \(beside the original\)/)).toBeVisible();

    await panel.getByLabel('Over the original — replaces the current files').check();
    const replace = panel.getByRole('button', { name: 'Replace with the backup' });
    await expect(replace).toBeDisabled();
    await panel.getByLabel(/Replace the current files/).check();
    await expect(replace).toBeEnabled();
    await panel.getByLabel('Into a new folder — nothing is overwritten').check();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    await page.screenshot({ path: `../.dev/browser-results/backup-restore-${width}.png`, fullPage: true });

    await panel.getByRole('button', { name: 'Start restore' }).click();
    const log = page.locator('.card').filter({ hasText: 'Run Log' }).first();
    await expect(log).toContainText('backup.restore');
    await expect(log.locator('.badge').first()).toHaveText(/ok/, { timeout: 10000 });
    expect(errors).toEqual([]);
  });
}
