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

for (const setup of [false, true]) {
  const action = setup ? 'Create admin' : 'Sign In';
  test(`${action} can be retried after a lost connection`, async ({ page }) => {
    if (setup) {
      await page.route('**/api/v1/session', (route) => route.fulfill({ json: { setupRequired: true } }));
    }
    const url = setup ? '**/api/v1/auth/setup' : '**/api/v1/auth/login';
    await page.route(url, (route) => route.abort(), { times: 1 });
    await page.goto('/');
    if (setup) await page.getByLabel(/Setup code/).fill('one-time-code');
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    const submit = page.getByRole('button', { name: action, exact: true });
    await submit.click();
    await expect(page.locator('.notice.bad')).toBeVisible();
    await expect(submit).toBeEnabled();
    if (setup) {
      await page.route(url, (route) => route.fulfill({ status: 400, json: { detail: 'Invalid setup code' } }));
      await submit.click();
      await expect(page.locator('.notice.bad')).toHaveText('Invalid setup code');
    } else {
      await submit.click();
      await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
    }
  });
}

test('a dropped session request retries on its own', async ({ page }) => {
  await page.route('**/api/v1/session', (route) => route.abort(), { times: 1 });
  await page.goto('/');
  await expect(page.locator('.notice.bad')).toBeVisible();
  await expect(page.getByLabel('Password', { exact: true })).toBeVisible({ timeout: 10_000 });
});

test('a failed sign-out reports the error and can be retried', async ({ page }) => {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await page.route('**/api/v1/auth/logout', (route) => route.abort(), { times: 1 });
  const button = page.getByRole('button', { name: 'Sign out', exact: true });
  await button.click();
  await expect(page.locator('.toast.bad')).toBeVisible();
  await button.click();
  await expect(page.getByLabel('Password', { exact: true })).toBeVisible();
});
