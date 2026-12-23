import { test, expect } from './test.mjs';

// How big a backup job's repository is and what it costs: the opened row, the
// price beside the repository's login, and a new job's share.

const B2 = 's3:https://s3.us-west-004.backblazeb2.com/nas-backups/docs';

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

async function noOverflow(page, width, what) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth), what).toBeLessThanOrEqual(width);
}

const fact = (row, name) => row.locator('dl.kv dt').getByText(name, { exact: true }).locator('xpath=following-sibling::dd[1]');

async function menu(page, row, name) {
  await row.locator('summary', { hasText: 'More' }).click();
  await row.getByRole('button', { name, exact: true }).click();
}

for (const width of [390, 1366]) {
  test(`a backup's size, cost and price at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    await page.emulateMedia({ colorScheme: 'dark' });
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    const made = await page.request.post('/api/v1/jobs', {
      data: { name: `Offsite ${width}`, kind: 'backup.restic', schedule: '', enabled: true, spec: { repo: `${B2}-${width}`, paths: ['/srv/documents'] } },
    });
    expect(made.ok()).toBe(true);
    const { id } = await made.json();
    try {
      await page.goto('/#/protection');

      // The demo's job has a month of measurements.
      const demo = page.locator('li[data-job="job-backup-docs"]');
      await expect(demo).not.toContainText('136.4 GB');
      await demo.locator('.row-toggle').click();
      await expect(fact(demo, 'Stored')).toHaveText('136.4 GB, and 15.0 GB in old versions');
      await expect(fact(demo, 'Added by the last run')).toHaveText('412.0 MB');
      await expect(fact(demo, 'Cost')).toHaveText('about $0.98 a month');
      await expect(fact(demo, 'Measured')).not.toBeEmpty();
      const labels = await demo.locator('dl.kv dt').allTextContents();
      expect(labels.slice(labels.indexOf('Repository'), labels.indexOf('Repository') + 5)).toEqual(['Repository', 'Stored', 'Added by the last run', 'Cost', 'Measured']);
      const chart = demo.getByRole('slider', { name: /^Bytes stored in the repository/ });
      await expect(chart).toBeVisible();
      await expect(demo.locator('.usage-words')).toContainText(/^\+1[0-9]\.\d GB since /);
      await expect(chart).toHaveAttribute('aria-valuetext', /^151 GB stored on /);
      await noOverflow(page, width, 'the opened row');
      if (process.env.SHOTS) await demo.screenshot({ path: `${process.env.SHOTS}/row-${width}.png` });
      await demo.locator('.row-toggle').click();

      // A job that never ran is measured from its menu.
      const row = page.locator(`li[data-job="${id}"]`);
      await row.locator('.row-toggle').click();
      await expect(fact(row, 'Measured')).toHaveText('never');
      await expect(row.locator('dl.kv')).not.toContainText('Cost');
      await menu(page, row, 'Measure now');
      await expect(fact(row, 'Stored')).toHaveText('136.4 GB, and 15.0 GB in old versions');
      await expect(fact(row, 'Cost')).toHaveText('about $0.98 a month');
      await expect(row.getByRole('slider')).toHaveCount(0); // one day is no line

      // Backblaze's price is filled in, and can be changed or removed.
      const reveal = row.locator('details', { has: page.locator('summary', { hasText: 'Storage login and price' }) });
      const price = row.getByLabel('Price per TB a month ($)');
      const free = row.getByLabel('Free (GB)');
      const openPrice = async () => {
        await menu(page, row, 'Edit');
        await reveal.locator('summary').click();
      };
      await openPrice();
      await expect(price).toHaveValue('6.95');
      await expect(free).toHaveValue('10');
      await noOverflow(page, width, 'the price');
      if (process.env.SHOTS) {
        await price.scrollIntoViewIfNeeded();
        await reveal.screenshot({ path: `${process.env.SHOTS}/price-${width}.png` });
      }
      await price.fill('10');
      await free.fill('0');
      await row.getByRole('button', { name: 'Save changes' }).click();
      await expect(fact(row, 'Cost')).toHaveText('about $1.51 a month');
      await openPrice();
      await expect(price).toHaveValue('10');
      await price.fill('');
      await expect(free).toBeDisabled();
      await row.getByRole('button', { name: 'Save changes' }).click();
      await expect(row.locator('dl.kv')).not.toContainText('Cost');
      await expect(fact(row, 'Stored')).toHaveText('136.4 GB, and 15.0 GB in old versions');

      // A new job: what the share holds, and would cost there.
      await page.getByRole('button', { name: 'New job' }).click();
      const form = page.getByRole('dialog', { name: 'New job' });
      await form.getByRole('button', { name: /^Backup$/ }).click();
      await form.getByRole('button', { name: /^Back up a share/ }).click();
      await form.getByRole('combobox').first().selectOption('media');
      await form.getByLabel('Where the backup goes').fill('b2:nas-backups:media');
      await expect(form.getByText('media: 4.2 TB, about $29 a month')).toBeVisible();
      await form.getByLabel('Where the backup goes').fill('sftp:nas2:/srv/backup');
      await expect(form.getByText('media: 4.2 TB', { exact: true })).toBeVisible();
      await form.getByRole('combobox').first().selectOption('documents');
      await expect(form.getByText(/TB/)).toHaveCount(0);
      await noOverflow(page, width, 'the new job');
      expect(errors).toEqual([]);
    } finally {
      await page.request.delete(`/api/v1/jobs/${id}`);
    }
  });
}

test('a repository that could not be measured says why', async ({ page }) => {
  await page.route('**/api/v1/jobs/job-backup-docs/usage', (route) =>
    route.fulfill({ json: { repo: 's3:x/y', measuring: false, error: 'listing the S3 bucket nas: 403 AccessDenied', price: { freeGB: 0 }, jobs: [] } }));
  await signIn(page);
  await page.goto('/#/protection');
  const row = page.locator('li[data-job="job-backup-docs"]');
  await row.locator('.row-toggle').click();
  await expect(row.locator('.notice.bad')).toHaveText('The repository could not be measured: listing the S3 bucket nas: 403 AccessDenied');
  await expect(fact(row, 'Measured')).toHaveText('never');
  await expect(row.locator('dl.kv')).not.toContainText('Stored');
});
