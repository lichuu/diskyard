import { test, expect } from '@playwright/test';

// Safari on iPhone sends no click for a tap on plain page. This swallows those
// clicks before the app sees them, so what closes here closes there.

test.use({ viewport: { width: 390, height: 850 }, hasTouch: true, isMobile: true });

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    window.addEventListener(
      'click',
      (e) => {
        if (!e.target.closest?.('a, button, input, label, select, summary')) e.stopImmediatePropagation();
      },
      true,
    );
  });
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).tap();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
});

test('a tap on the page closes the notifications, a tap inside does not', async ({ page }) => {
  const bell = page.getByRole('button', { name: /^Notifications/ });
  const panel = page.getByRole('dialog', { name: 'Notifications' });
  await bell.tap();
  await expect(panel).toBeVisible();
  await panel.getByText('Notifications', { exact: true }).tap();
  await page.waitForTimeout(300);
  await expect(panel).toBeVisible();
  await page.touchscreen.tap(200, 800);
  await expect(panel).toBeHidden();

  // The bell itself still opens and closes it.
  await bell.tap();
  await expect(panel).toBeVisible();
  await bell.tap();
  await expect(panel).toBeHidden();
  await page.waitForTimeout(300);
  await expect(panel).toBeHidden();
});

for (const name of ['Shares', 'Storage']) {
  test(`a tap on the page closes a row menu in ${name}`, async ({ page }) => {
    await page.getByRole('button', { name, exact: true }).tap();
    await page.getByRole('button', { name: /^Actions for / }).first().tap();
    const menu = page.getByRole('menu');
    await expect(menu).toBeVisible();
    await page.touchscreen.tap(20, 840);
    await expect(menu).toBeHidden();
  });
}
