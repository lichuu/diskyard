import { test, expect } from './test.mjs';

// Keep the request in flight through both clicks, then cut the connection.
// The same button should work again when the server comes back.
async function submitTwice(page, button, path) {
  const release = Promise.withResolvers();
  const requests = [];
  await page.route('**/api/v1/' + path, async (route) => {
    if (route.request().method() === 'GET') return route.fallback();
    requests.push(route.request().method());
    await release.promise;
    await route.abort();
  });
  await button.dblclick();
  release.resolve();
  await expect.poll(() => requests.length).toBeGreaterThan(0);
  expect(requests).toHaveLength(1);
  await expect(page.locator('.toast.bad').first()).toBeVisible();
  await expect(button).toBeEnabled();
}

test.beforeEach(async ({ page }) => {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
});

test('Create key sends once and allows retry', async ({ page }) => {
  await page.goto('/#/system/keys');
  await page.getByText('New API key', { exact: true }).click();
  await page.getByLabel('Name', { exact: true }).fill('printer');
  await submitTwice(page, page.getByText('Create key', { exact: true }), 'keys');
});

test('Save destination sends once and allows retry', async ({ page }) => {
  await page.goto('/#/system/alerts');
  await page.getByText('Add destination').click();
  await page.getByLabel('Name', { exact: true }).fill('phone');
  await page.getByLabel('Topic address').fill('https://example.com/topic');
  await submitTwice(page, page.getByText('Save destination'), 'alerts/routes');
});

test('Save settings sends once and allows retry', async ({ page }) => {
  await page.goto('/#/system');
  await page.getByLabel('Server address for shares').fill('example.com');
  await submitTwice(page, page.getByText('Save', { exact: true }), 'config');
});
