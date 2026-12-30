import { test, expect } from './test.mjs';

test.beforeEach(async ({ page }) => {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
});

test('a lost account list does not leave Accounts loading', async ({ page }) => {
  await page.route('**/api/v1/accounts', (route) => route.abort());
  await page.goto('/#/system/access');
  await expect(page.locator('main .notice.bad').first()).toBeVisible();
  await expect(page.getByText('Loading…')).toHaveCount(0);
});

test('a dropped password change leaves the fields ready to retry', async ({ page }) => {
  await page.route('**/api/v1/me/password', (route) => route.abort());
  await page.goto('/#/system/access');
  await page.getByText('Change password', { exact: true }).click();
  await page.getByLabel('Current password').fill('dev-password');
  await page.getByLabel('New password', { exact: true }).fill('replacement');
  await page.getByLabel('Confirm new password').fill('replacement');
  const save = page.getByRole('button', { name: 'Save password' });
  await save.click();
  await expect(page.locator('form .notice.bad')).toBeVisible();
  await expect(save).toBeEnabled();
});

test('an unreadable account reply leaves Create account ready to retry', async ({ page }) => {
  await page.goto('/#/system/access');
  await page.getByText('New account', { exact: true }).click();
  const form = page.locator('form').filter({ hasText: 'Create account' });
  await form.getByLabel('Name', { exact: true }).fill('family');
  await form.getByLabel(/^Password/).fill('family-password');
  await form.getByLabel('Confirm password').fill('family-password');
  await page.route('**/api/v1/accounts', (route) => route.fulfill({ body: 'offline' }));
  const save = form.getByRole('button', { name: 'Create account' });
  await save.click();
  await expect(form.locator('.notice.bad')).toBeVisible();
  await expect(save).toBeEnabled();
});

test('a lost folder listing reports the error in the picker', async ({ page }) => {
  await page.goto('/#/shares');
  await expect(page.locator('[data-share="media"]')).toBeVisible();
  await page.route('**/api/v1/folders*', (route) => route.abort());
  await page.getByText('New share', { exact: true }).click();
  await page.getByText('Browse', { exact: true }).click();
  await expect(page.locator('.folder-picker .notice.bad')).toBeVisible();
});

test('a lost folder rule list reports the error', async ({ page }) => {
  await page.route('**/api/v1/storage/folders', (route) => route.abort());
  await page.goto('/#/storage/folders');
  await expect(page.locator('main .notice.bad').first()).toBeVisible();
});

test('a dropped storage plan reports the error', async ({ page }) => {
  await page.route('**/api/v1/storage/plan', (route) => route.abort());
  await page.goto('/#/storage');
  await page.locator('[data-pool="tank"]').getByRole('button', { name: /^Actions for/ }).click();
  await page.getByRole('menuitem', { name: /^Export/ }).click();
  await expect(page.locator('.toast.bad')).toBeVisible();
});

test('a lost storage log stops loading and shows the error', async ({ page }) => {
  await page.route('**/api/v1/storage/operations', (route) => route.fulfill({ json: {
    operations: [{ id: 'abc', status: 'running', summary: 'Check disks' }],
  } }));
  await page.route('**/api/v1/storage/operations/abc', (route) => route.abort());
  await page.goto('/#/storage');
  const row = page.locator('[data-op="abc"]');
  await row.locator('.row-toggle').click();
  await expect(row.locator('.notice.bad')).toBeVisible();
});

for (const [action, path] of [['History', 'runs*'], ['Restore', 'backups'], ['Edit', 'job']]) {
  test(`a lost job request shows the error in ${action}`, async ({ page }) => {
    await page.goto('/#/protection');
    const card = page.locator('li[data-job="job-backup-docs"]');
    const url = '**/api/v1/jobs/job-backup-docs' + (action === 'Edit' ? '' : '/' + path);
    await page.route(url, (route) => route.abort());
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: action, exact: true }).click();
    if (action === 'Edit') await card.getByRole('button', { name: 'Save changes' }).click();
    await expect(card.locator('.notice.bad').first()).toBeVisible();
    await expect(card.getByText(/^(Loading|Reading the backups|Saving)…$/)).toHaveCount(0);
  });
}

test('a failed job log shows an error and can be refreshed', async ({ page }) => {
  await page.route('**/jobs/job-backup-docs/runs*', (route) => route.fulfill({ json: {
    runs: [{ id: 'xyz', status: 'ok', startedAt: '2026-01-01T00:00:00Z', trigger: 'manual' }],
  } }));
  const url = '**/jobs/runs/xyz/log';
  await page.route(url, (route) => route.abort(), { times: 1 });
  await page.goto('/#/protection');
  const card = page.locator('[data-job="job-backup-docs"]');
  await card.locator('summary', { hasText: 'More' }).click();
  await card.getByRole('button', { name: 'History', exact: true }).click();
  await card.getByText('Show log').click();
  await expect(card.locator('.run-log .notice.bad')).toBeVisible();
  await page.route(url, (route) => route.fulfill({ json: { log: 'finished' } }));
  await card.getByText('Refresh log').click();
  await expect(card.locator('.run-log pre')).toHaveText('finished');
});

test('Overview reports a lost request to apply shares', async ({ page }) => {
  await page.route('**/api/v1/status', async (route) => {
    const response = await route.fetch();
    const json = await response.json();
    json.host.inSync = false;
    await route.fulfill({ json });
  });
  await page.route('**/api/v1/shares/apply', (route) => route.abort());
  await page.getByText('Refresh', { exact: true }).click();
  const card = page.getByRole('status', { name: 'Server status' });
  await card.getByText('Put them back').click();
  await page.getByRole('alertdialog').getByText('Put them back').click();
  await expect(card).toContainText('The shares were not put back');
});
