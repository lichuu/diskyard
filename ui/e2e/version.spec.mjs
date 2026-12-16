import { test, expect } from '@playwright/test';

// The System page shows the version of the server that is running.

test('the System page shows the running version', async ({ page }) => {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
  const version = await page.evaluate(async () => (await (await fetch('/api/v1/session')).json()).version);
  expect(version).toBeTruthy();
  await page.goto('/#/system/config');
  await expect(page.getByText(`Diskyard ${version}`, { exact: true })).toBeVisible();
});
