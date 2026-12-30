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
