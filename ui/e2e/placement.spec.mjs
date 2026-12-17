import { test, expect } from './test.mjs';

for (const width of [390, 1366]) {
  test(`placement preview stays read-only at ${width}px`, async ({ page }) => {
    const writes = [];
    page.on('request', r => {
      if (r.method() === 'POST' && r.url().includes('/storage/')) writes.push(r.url().split('/').pop());
    });
    await page.setViewportSize({ width, height: 850 });
    await page.goto('/');
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
    if (width < 600) await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
    await page.getByRole('button', { name: 'Preview placement' }).click();
    await page.getByLabel('Client path').fill('/srv/imports');
    await page.getByLabel('Primary directories').fill('/mnt/fast/imports');
    await page.getByRole('button', { name: 'Run preview' }).click();
    await expect(page.getByText(/Demo mode cannot scan/)).toBeVisible();
    await expect(page.getByText(/The pool at/)).toHaveCount(0);
    // A folder on a disk of the demo's pool: moves close it in the pool too.
    await page.getByLabel('Primary directories').fill('/mnt/disk1/media');
    await page.getByRole('button', { name: 'Run preview' }).click();
    await expect(page.getByText('The pool at /srv/storage also shows /mnt/disk1/media. While files move, that folder is empty and read-only in the pool too.')).toBeVisible();
    await page.getByLabel('Primary directories').fill('/mnt/other');
    await expect(page.getByText(/The pool at/)).toHaveCount(0);
    await expect(page.getByText(/Demo mode cannot scan/)).toHaveCount(0);
    await page.route('**/api/v1/storage/plan', async route => {
      const { placement } = route.request().postDataJSON();
      expect(placement.proposed.direction).toBe('to_secondary');
      expect(placement.proposed.secondary.directories).toEqual(['/mnt/archive']);
      await route.fulfill({ json: { placement: {
        complete: true, nextWrite: 'primary', eligibleFiles: 1, eligibleBytes: 10485760,
        emptyDirectories: 1, blockers: [], skipped: [{ code: 'hard_link', count: 2, examples: ['a', 'b'] }],
        branches: [{ directory: '/mnt/other', tier: 'primary', identity: 'uuid:example',
          redundancy: 'unknown', freeBytes: 1073741824, files: 4, logicalBytes: 18874368 }],
      } } });
    });
    await page.getByLabel('Move finished files').selectOption('to_secondary');
    await page.getByLabel('Secondary directories').fill('/mnt/archive');
    await page.getByRole('button', { name: 'Run preview' }).click();
    await expect(page.getByText(/4 file names/)).toBeVisible();
    await expect(page.getByText(/hard link × 2/)).toBeVisible();
    await expect(page.getByRole('dialog')).toHaveCount(0);
    expect(writes).toEqual(['plan', 'plan', 'plan']);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  });
}
