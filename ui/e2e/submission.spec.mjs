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

test('Create folder sends once and allows retry', async ({ page }) => {
  await page.goto('/#/shares/folders');
  await page.getByText('New folder', { exact: true }).click();
  await submitTwice(page, page.getByText('Create folder', { exact: true }), 'folders');
});

test('Add user sends once and allows retry', async ({ page }) => {
  await page.goto('/#/shares/users');
  await page.getByText('Add user', { exact: true }).click();
  await page.getByLabel('Name', { exact: true }).fill('printer');
  await page.getByLabel('Password', { exact: true }).fill('printer-password');
  await submitTwice(page, page.locator('form').getByText('Add user'), 'users');
});

for (const link of [false, true]) {
  test(`Save ${link ? 'email' : 'password'} sends once and allows retry`, async ({ page }) => {
    await page.goto('/#/shares/users');
    await page.getByRole('button', { name: 'Actions for bob' }).click();
    await page.getByRole('menuitem', { name: link ? 'Link email' : 'Set password' }).click();
    await page.getByLabel(link ? 'SSO email' : 'New password').fill(link ? 'bob@example.com' : 'printer-password');
    await submitTwice(page, page.getByText(link ? 'Save email' : 'Save password'), link ? 'users/bob/link' : 'users/bob/password');
  });
}

test('Take snapshot sends once and allows retry', async ({ page }) => {
  await page.goto('/#/protection/snapshots');
  await page.getByText('Take snapshot', { exact: true }).click();
  await submitTwice(page, page.locator('form').getByText('Take snapshot', { exact: true }), 'shares/*/snapshots');
});

test('Create job sends once and allows retry', async ({ page }) => {
  await page.goto('/#/protection');
  await page.getByRole('button', { name: 'New job' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByRole('button', { name: 'Snapshots', exact: true }).click();
  await dialog.getByRole('button', { name: /^Snapshot a share/ }).click();
  await submitTwice(page, dialog.getByText('Create job'), 'jobs');
});

test('Run now sends once and allows retry', async ({ page }) => {
  await page.goto('/#/protection');
  const card = page.locator('[data-job="job-backup-docs"]');
  await submitTwice(page, card.getByRole('button', { name: 'Run now' }), 'jobs/job-backup-docs/trigger');
});

test('Save cloud storage sends once and allows retry', async ({ page }) => {
  await page.goto('/#/protection/cloud');
  await page.getByLabel('Name', { exact: true }).fill('copy');
  await page.getByLabel('Application key ID (keyID)').fill('my-id');
  await page.getByLabel('Application key', { exact: true }).fill('my-key');
  await submitTwice(page, page.getByText('Save', { exact: true }), 'cloud/remotes');
});

test('Send a test sends once and allows retry', async ({ page }) => {
  const destination = { id: 'one', name: 'To phone', kind: 'ntfy', endpoint: 'https://example.com/topic' };
  await page.route('**/api/v1/alerts', (route) => route.fulfill({ json: { routes: [destination] } }));
  await page.goto('/#/system/alerts');
  const card = page.locator('li.card').filter({ hasText: 'To phone' });
  await submitTwice(page, card.getByText('Send a test'), 'alerts/routes/one/test');
});
