import { test, expect } from '@playwright/test';

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Recovery Readiness' })).toBeVisible();
}

async function visit(page, name) {
  await page.getByRole('button', { name, exact: true }).click();
  await expect(page.locator('main h1')).toContainText(name);
}

for (const width of [375, 1440]) {
  test(`console navigation and sign-out at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    page.on('response', r => {
      if (r.status() >= 400) errors.push(`${r.status()} ${r.url()}`);
    });
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    for (const name of ['Shares', 'Storage', 'Protection', 'System', 'Overview']) {
      await visit(page, name);
      for (const tab of await page.locator('main button.subtab').all()) {
        await tab.click();
        await expect(tab).toHaveClass(/active/);
        await expect(page.locator('main')).toBeVisible();
        expect(await page.evaluate(() => document.documentElement.scrollWidth), name).toBeLessThanOrEqual(width);
      }
    }
    if (width === 375) await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await page.getByText('Sign out', { exact: true }).filter({ visible: true }).click();
    await expect(page.getByRole('button', { name: 'Sign In', exact: true })).toBeVisible();
    await page.reload();
    await expect(page.getByRole('button', { name: 'Sign In', exact: true })).toBeVisible();
    expect(errors).toEqual([]);
  });
}

test('switching to a viewer clears admin actions', async ({ page }) => {
  await signIn(page);
  const viewer = { name: 'audit_user', password: 'local-test-only', role: 'viewer' };
  await visit(page, 'System');
  await page.getByRole('button', { name: 'Access', exact: true }).click();
  const form = page.locator('form').filter({ hasText: 'New Local Account' });
  await form.getByLabel('Account Name').fill(viewer.name);
  await expect(form.getByRole('combobox')).toHaveValue(viewer.role);
  await form.getByLabel(/^Password/).fill(viewer.password);
  await form.getByLabel('Confirm Password').fill(viewer.password);
  await form.getByRole('button', { name: 'Create Account' }).click();
  await expect(page.getByRole('row').filter({ hasText: viewer.name })).toBeVisible();
  await visit(page, 'Shares');
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  await page.getByLabel('Account Name').fill(viewer.name);
  await page.getByLabel('Password', { exact: true }).fill(viewer.password);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
  await page.keyboard.press('Control+k');
  const palette = page.getByRole('dialog');
  await expect(palette).toBeVisible();
  await expect(palette).not.toContainText('New Share');
  await page.keyboard.press('Escape');
  await visit(page, 'System');
  await expect(page.getByRole('heading', { name: 'My Password' })).toBeVisible();
  await expect(page.getByRole('button', { name: /Create Account|API Keys/ })).toHaveCount(0);
  const replacement = 'updated-local-password';
  await page.getByLabel('Current Password').fill(viewer.password);
  await page.getByLabel(/^New Password/).fill(replacement);
  await page.getByLabel('Confirm New Password').fill(replacement);
  await page.getByRole('button', { name: 'Change My Password' }).click();
  await expect(page.getByText(/Your password was updated/)).toBeVisible();
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  await page.getByLabel('Account Name').fill(viewer.name);
  await page.getByLabel('Password', { exact: true }).fill(replacement);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await visit(page, 'Shares');
  await expect(page.getByText('media', { exact: true }).first()).toBeVisible();
  await expect(page.getByRole('button', { name: /new share/i })).toHaveCount(0);
});
