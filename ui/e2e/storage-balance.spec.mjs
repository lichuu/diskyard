import { test, expect } from '@playwright/test';

// A Btrfs pool's details show its unallocated space and metadata use. When
// metadata is nearly full with nothing left to allocate, the pool's row
// offers a balance; otherwise it is in the row's menu, after Scrub.

const GiB = 1024 ** 3;

function btrfsPool(metadataLow) {
  return {
    kind: 'btrfs', name: 'cache', state: 'online', mountpoint: '/mnt/cache', layout: 'raid1',
    sizeBytes: 20 * GiB, usedBytes: 12 * GiB, freeBytes: 8 * GiB,
    members: [{ name: 'sdx', path: '/dev/sdx', state: 'online' }, { name: 'sdy', path: '/dev/sdy', state: 'online' }],
    canScrub: true, canSync: false, canModify: true,
    allocation: {
      deviceBytes: 40 * GiB, unallocatedBytes: 0, metadataProfile: 'raid1',
      metadataTotalBytes: 2 * GiB, metadataUsedBytes: 1.5 * GiB, globalReserveBytes: 0.4 * GiB,
      metadataAllocatableBytes: 0, metadataLow,
    },
  };
}

for (const width of [390, 1366]) {
  test(`a Btrfs pool short of metadata room offers a balance at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (e) => errors.push(e.message));
    let low = true;
    await page.route('**/api/v1/storage', async (route) => {
      const response = await route.fetch();
      const report = await response.json();
      report.pools.push(btrfsPool(low));
      await route.fulfill({ response, json: report });
    });
    const plans = [];
    await page.route('**/api/v1/storage/plan', async (route) => {
      plans.push(route.request().postDataJSON());
      await route.fulfill({ status: 400, json: { detail: 'Preview only' } });
    });
    await page.setViewportSize({ width, height: 850 });
    await page.goto('/');
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
    if (width < 600) await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
    await expect(page.locator('main h1')).toContainText('Storage');

    const pool = page.locator('li[data-pool="cache"]');
    await pool.getByRole('button', { name: 'Details of cache' }).click();
    const kv = pool.locator('dl.kv');
    await expect(kv.locator('dt')).toContainText(['Unallocated', 'Metadata']);
    await expect(kv.locator('dt', { hasText: 'Unallocated' }).locator('+ dd')).toHaveText('0 B');
    await expect(kv.locator('dt', { hasText: 'Metadata' }).locator('+ dd')).toHaveText('1.5 GiB of 2.0 GiB');
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    await page.screenshot({ path: `../.dev/browser-results/storage-balance-${width}.png`, fullPage: true });

    const button = pool.locator('.row-end > .btn.primary');
    await expect(button).toHaveText('Balance');
    await button.click();
    await expect.poll(() => plans.length).toBe(1);
    expect(plans[0]).toEqual({ action: 'balance_pool', kind: 'btrfs', pool: 'cache' });

    // Enough room again: no button, Balance stays in the menu.
    low = false;
    await page.reload();
    if (width < 600) await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
    await expect(pool).toBeVisible();
    await expect(pool.locator('.row-end > .btn')).toHaveCount(0);
    await pool.getByRole('button', { name: /^Actions for/ }).click();
    await expect(page.getByRole('menu').locator('.menu-label')).toHaveText(['Scrub', 'Balance', 'Add disk', 'Replace disk', 'Destroy']);
    expect(errors).toEqual([]);
  });
}
