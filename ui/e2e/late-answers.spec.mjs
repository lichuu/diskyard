import { test, expect, holdResponse } from './test.mjs';

// An answer that comes back late must not replace a newer one, or close or
// fill whatever was opened meanwhile.
test.beforeEach(async ({ page }) => {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
});

const discard = (page) => page.getByRole('button', { name: 'Discard Changes' }).click();

test('a lost connection keeps the folder path and the folder list together', async ({ page }) => {
  await page.goto('/#/shares/folders');
  await page.route('**/folders?path=*tank', (route) => route.fulfill({ json: { roots: ['/srv', '/mnt'], folders: [{ path: '/mnt/tank/films' }] } }));
  await page.locator('[data-folder="/mnt/tank"] .folder-link').click();
  const films = page.locator('[data-folder="/mnt/tank/films"]');
  await expect(films).toBeVisible();
  await page.unroute('**/folders?path=*tank');
  await page.route('**/api/v1/folders*', (route) => route.abort());
  const lost = page.waitForEvent('requestfailed', (r) => r.url().includes('/api/v1/folders'));
  await films.locator('.folder-link').click();
  await lost;
  await expect(page.locator('.crumb-here')).toHaveText('/mnt/tank');
  await expect(films).toBeVisible();
  await expect(page.locator('.notice.bad')).toBeVisible();
});
