import { test, expect } from './test.mjs';

// A server that cannot read its database says so instead of "Connecting" for
// ever, and the page goes on by itself once it can.

test('the page shows why it cannot start, then starts', async ({ page }) => {
  const session = '**/api/v1/session';
  await page.route(session, (route) =>
    route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ detail: 'the server cannot read its database' }) }),
  );
  await page.goto('/');
  await expect(page.getByText('the server cannot read its database')).toBeVisible();
  await expect(page.getByLabel('Password', { exact: true })).toHaveCount(0);
  await page.unroute(session);
  await expect(page.getByLabel('Password', { exact: true })).toBeVisible({ timeout: 10_000 });
});
