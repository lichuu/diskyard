import { test, expect } from './test.mjs';

// Activity picks its time range with the same segmented control as Space,
// and all seven ranges fit on a phone.
for (const width of [360, 1366]) {
  test(`Activity picks its range with the segmented control at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    await page.setViewportSize({ width, height: 850 });
    await page.goto('/');
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();

    const activity = page.locator('section.activity');
    await expect(activity.locator('select')).toHaveCount(0);
    const seg = activity.getByRole('group', { name: 'Activity time range' });
    const items = seg.locator('.seg-item');
    await expect(items).toHaveText(['1h', '24h', '7d', '30d', '90d', '1y', '2y']);
    await expect(seg.locator('.seg-item[data-state="on"]')).toHaveText('1h');
    // The same control as the one over Space.
    await expect(seg).toHaveClass('seg');
    await expect(activity.locator('.head-acts')).toHaveCount(1);

    // Every range is on screen, none past the right edge.
    for (const item of await items.all()) {
      await expect(item).toBeInViewport({ ratio: 1 });
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);

    // A day is asked for as thin as the tiles can draw it, and only their series.
    const day = page.waitForResponse(r => r.url().includes('/api/v1/metrics/history') && r.url().includes('range=24h') && !r.url().includes('prefix='));
    await items.filter({ hasText: /^24h$/ }).click();
    const reply = await day;
    expect(new URL(reply.url()).searchParams.get('points')).toBe('600');
    const { series } = await reply.json();
    expect(Object.keys(series).sort()).toEqual(['cpu_pct', 'disk_mbps', 'mem_pct', 'net_mbps']);
    await expect(activity.locator('.tile strong').first()).toHaveText(`${series.cpu_pct.at(-1).mean.toFixed(1)} %`);
    await expect(activity.locator('.tile polyline')).toHaveCount(4);

    const asked = page.waitForRequest(r => r.url().includes('/api/v1/metrics/history') && r.url().includes('range=7d') && !r.url().includes('prefix='));
    await items.filter({ hasText: /^7d$/ }).click();
    await asked;
    await expect(seg.locator('.seg-item[data-state="on"]')).toHaveText('7d');
    // A click on the range already shown keeps it.
    await items.filter({ hasText: /^7d$/ }).click();
    await expect(seg.locator('.seg-item[data-state="on"]')).toHaveText('7d');
    // And the keyboard moves along the ranges.
    await items.filter({ hasText: /^7d$/ }).focus();
    await page.keyboard.press('ArrowRight');
    await expect(items.filter({ hasText: /^30d$/ })).toBeFocused();
    await page.keyboard.press('Enter');
    await expect(seg.locator('.seg-item[data-state="on"]')).toHaveText('30d');

    await items.filter({ hasText: /^1h$/ }).click();
    await expect(seg.locator('.seg-item[data-state="on"]')).toHaveText('1h');
    await page.mouse.move(0, 0);
    for (const scheme of ['light', 'dark']) {
      await page.emulateMedia({ colorScheme: scheme });
      await page.screenshot({ path: `../.dev/browser-results/overview-activity-${width}-${scheme}.png` });
    }
    expect(errors).toEqual([]);
  });
}
