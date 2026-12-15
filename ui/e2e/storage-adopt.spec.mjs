import { test, expect } from '@playwright/test';

// A disk that already holds files (the demo's sdh, Btrfs "disk3") is never
// offered as blank: its row first offers to look at the files read-only,
// then to start using it, and Wipe stays the red entry in its menu. The test
// ends by unmounting it again, so the demo disk is as it was.

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

async function openStorage(page, width) {
  if (width < 600) await page.getByRole('button', { name: 'Menu', exact: true }).click();
  await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
  await expect(page.locator('main h1')).toContainText('Storage');
}

// The row's "…" menu entries; the menu is closed again after.
async function menuEntries(page, row) {
  await row.getByRole('button', { name: /^Actions for/ }).click();
  const menu = page.getByRole('menu');
  await expect(menu).toBeVisible();
  const names = await menu.locator('.menu-label').allTextContents();
  const danger = await menu.locator('.menu-item.danger .menu-label').allTextContents();
  await page.keyboard.press('Escape');
  await expect(menu).toHaveCount(0);
  return { names, danger };
}

// Confirms the plan in the dialog, waits until it is done and closes it.
async function goAhead(page, says) {
  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText(says);
  await dialog.getByRole('button', { name: 'Go ahead' }).click();
  await expect(page.getByRole('heading', { name: 'Done' })).toBeVisible({ timeout: 15000 });
  await page.getByRole('button', { name: 'Close', exact: true }).click();
}

for (const width of [390, 1366]) {
  test(`a disk with files is looked at, then used, never offered as blank at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (e) => errors.push(e.message));
    const plans = [];
    page.on('request', (r) => {
      if (r.method() === 'POST' && r.url().endsWith('/api/v1/storage/plan')) plans.push(r.postDataJSON());
    });
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    await openStorage(page, width);

    const card = page.locator('li[data-disk="sdh"]');
    await expect(card).toContainText('Has files, Btrfs disk3');
    await expect(card.locator('.row-end > .btn')).toHaveText(['Use the files on it']);
    // Not offered for a new pool as a blank disk; Wipe is the red entry.
    expect(await menuEntries(page, card)).toEqual({ names: ['Wipe'], danger: ['Wipe'] });

    // Stage one: the folder, then a plan that writes nothing.
    await card.getByRole('button', { name: 'Use the files on it', exact: true }).click();
    await expect(card.getByLabel('Show the files at')).toHaveValue('/mnt/disk3');
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    await card.getByRole('button', { name: 'Continue', exact: true }).click();
    await goAhead(page, 'Nothing is written to the disk');
    expect(plans.at(-1)).toMatchObject({ action: 'adopt_disk', layout: 'readonly', devices: ['/dev/sdh1'], mountpoint: '/mnt/disk3' });

    await expect(card).toContainText('Read-only at /mnt/disk3');
    await expect(card.locator('.row-end > .btn')).toHaveText(['Start using it']);
    expect(await menuEntries(page, card)).toEqual({ names: ['Unmount'], danger: [] });
    await page.screenshot({ path: `../.dev/browser-results/storage-adopt-looking-${width}.png`, fullPage: true });

    // Stage two: Btrfs asks about compression; the plan says it writes.
    await card.getByRole('button', { name: 'Start using it', exact: true }).click();
    await card.getByText('zstd', { exact: true }).click();
    await card.getByRole('button', { name: 'Continue', exact: true }).click();
    const dialog = page.getByRole('dialog');
    await expect(dialog).toContainText('full parity check');
    await goAhead(page, 'This writes to the disk');
    expect(plans.at(-1)).toMatchObject({ action: 'adopt_disk', layout: 'readwrite', devices: ['/dev/sdh1'], compression: 'zstd' });
    await expect(card).not.toContainText('Read-only');
    await expect(card.locator('.row-end > .btn')).toHaveCount(0);
    await expect(card).toContainText('Files at /mnt/disk3');
    expect(await menuEntries(page, card)).toEqual({ names: ['Unmount'], danger: [] });

    // Back as it was: unmounted, its files still there.
    await card.getByRole('button', { name: /^Actions for/ }).click();
    await page.getByRole('menuitem', { name: /^Unmount/ }).click();
    await goAhead(page, '');
    expect(plans.at(-1)).toMatchObject({ action: 'release_disk', devices: ['/dev/sdh1'] });
    await expect(card).toContainText('Has files, Btrfs disk3');
    await expect(card.locator('.row-end > .btn')).toHaveText(['Use the files on it']);
    expect(errors).toEqual([]);
  });
}
