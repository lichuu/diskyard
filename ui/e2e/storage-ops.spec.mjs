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
    await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
    if (width < 600) await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
    await expect(page.locator('main h1')).toContainText('Storage');

    const tank = page.locator('li[data-pool="tank"]');
    await tank.getByRole('button', { name: /^Actions for/ }).click();
    await page.getByRole('menuitem', { name: /^Scrub/ }).click();
    const dialog = page.getByRole('dialog');
    await dialog.getByRole('button', { name: 'Go ahead' }).click();
    await expect(page.getByRole('heading', { name: 'Working on it' })).toBeVisible();
    await expect(page.getByRole('progressbar').first()).toBeVisible();
    // The dialog itself follows the operation's progress.
    await expect(page.getByRole('dialog').getByText(/% done/)).toBeVisible({ timeout: 10000 });
    await page.screenshot({ path: `../.dev/browser-results/storage-op-dialog-${width}.png` });
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);

    await page.getByRole('button', { name: 'Close', exact: true }).click();
    // Near the top while it runs: its progress, Stop in its menu, the log when opened.
    const ops = page.getByRole('region', { name: 'Running now' });
    const running = ops.locator('.op-row').first();
    await expect(running.getByRole('progressbar')).toBeVisible();
    await expect(running.locator('pre')).toHaveCount(0);
    await running.getByRole('button', { name: /^Details of/ }).click();
    await expect(running.locator('pre')).toBeVisible();
    await expect(tank).toContainText(/Scrub: .*% done/);
    await page.screenshot({ path: `../.dev/browser-results/storage-op-page-${width}.png`, fullPage: true });
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);

    await running.getByRole('button', { name: /^Actions for/ }).click();
    await page.getByRole('menuitem', { name: /^Stop/ }).click();
    // Nothing runs, so the list is out of the way: folded at the bottom.
    await expect(ops).toHaveCount(0);
    const recent = page.locator('details.recent');
    await expect(recent.locator('.op-row').first()).toBeHidden();
    await recent.getByText('Recent storage tasks').click();
    await expect(recent.locator('.op-row').first()).toContainText('Stopped');
    await expect(tank).not.toContainText(/Scrub: .*% done/);
    expect(errors).toEqual([]);
  });
}

for (const [width, failed] of [[390, ['d2']], [1366, ['d2', 'd3']]]) {
  test(`SnapRAID pairs only explicitly chosen replacements at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    let swapped = false;
    await page.route('**/api/v1/storage', async route => {
      const response = await route.fetch();
      const report = await response.json();
      if (swapped) report.disks.find(d => d.path === '/dev/sdd').serial = 'DIFFERENT-DISK';
      const pool = report.pools.find(p => p.kind === 'snapraid');
      pool.state = 'degraded';
      pool.canSync = false;
      pool.members = ['parity', '2-parity', 'd1', 'd2', 'd3'].map(name => ({
        name, path: '/mnt/' + name, state: failed.includes(name) ? 'faulted' : 'online',
      }));
      await route.fulfill({ response, json: report });
    });
    await page.route('**/api/v1/storage/plan', route => route.fulfill({ status: 400, json: { detail: 'Preview only' } }));
    await page.goto('/');
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
    if (width < 600) await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
    const card = page.locator('li[data-pool="snapraid"]');
    await expect(card.locator('.badge.state')).toHaveText('Needs a look');
    // A degraded array shows one button in its row: Replace disk.
    const main = card.locator('.row-end > .btn.primary');
    await expect(main).toHaveText('Replace disk');
    await main.click();
    const form = page.locator('form', { hasText: 'Replace a disk in snapraid' });
    await expect(form).toBeVisible();
    const preview = form.getByRole('button', { name: 'Continue', exact: true });
    await expect(preview).toBeDisabled();
    const devices = ['/dev/sdd', '/dev/sdc'].slice(0, failed.length);
    for (const [i, name] of failed.entries()) {
      const selects = page.locator('.pair-grid').nth(i).locator('select');
      await expect(selects.first()).toHaveValue(name);
      await expect(selects.last()).toHaveValue('');
      await selects.last().selectOption(devices[i]);
    }
    await expect(preview).toBeEnabled();
    swapped = true;
    await page.getByRole('button', { name: 'More', exact: true }).click();
    await page.getByRole('menuitem', { name: /^Rescan/ }).click();
    const firstDevice = page.locator('.pair-grid').first().locator('select').last();
    await expect(firstDevice).toHaveValue('');
    await expect(preview).toBeDisabled();
    await firstDevice.selectOption(devices[0]);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    const request = page.waitForRequest('**/api/v1/storage/plan');
    await preview.click();
    const body = (await request).postDataJSON();
    expect(body.devices).toEqual(devices);
    expect(body.targetMembers ?? [body.targetMember]).toEqual(failed);
  });
}
