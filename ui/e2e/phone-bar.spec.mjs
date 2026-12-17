import { test, expect } from './test.mjs';

const SECTIONS = ['Overview', 'Shares', 'Storage', 'Protection', 'System'];

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

const section = (page, name) => page.locator('.sidebar').getByRole('button', { name, exact: true });
const bell = (page) => page.getByRole('button', { name: /^Notifications/ });
const menuButton = (page) => page.getByRole('button', { name: 'Menu', exact: true });

for (const width of [320, 360, 430, 780]) {
  test(`the phone bar shows the logo above the sections at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 800 });
    await signIn(page);
    const logo = page.locator('.brand img');
    await expect(logo).toBeVisible();
    expect(await logo.evaluate((img) => img.complete && img.naturalWidth > 0)).toBe(true);
    await expect(page.locator('.brand-name')).toHaveText('diskyard');
    await expect(page.locator('.brand-name')).toBeVisible();

    const inside = (box) => {
      expect(box.x).toBeGreaterThanOrEqual(0);
      expect(box.x + box.width).toBeLessThanOrEqual(width);
      expect(box.height).toBeGreaterThanOrEqual(40);
    };
    const bellBox = await bell(page).boundingBox();
    const menuBox = await menuButton(page).boundingBox();
    inside(bellBox);
    inside(menuBox);
    expect(menuBox.y).toBe(bellBox.y);
    const logoBox = await logo.boundingBox();
    expect(logoBox.x).toBe(14);
    expect(logoBox.y).toBeGreaterThanOrEqual(bellBox.y);
    expect(logoBox.y + logoBox.height).toBeLessThanOrEqual(bellBox.y + bellBox.height);

    // The sections share the second row, from one edge of the page's content to the other.
    const boxes = [];
    for (const name of SECTIONS) {
      boxes.push(await section(page, name).boundingBox());
      inside(boxes.at(-1));
      expect(await section(page, name).evaluate((b) => b.scrollWidth <= b.clientWidth), name).toBe(true);
    }
    expect(new Set(boxes.map((b) => b.y)).size).toBe(1);
    expect(boxes[0].y).toBeGreaterThanOrEqual(bellBox.y + bellBox.height);
    expect(boxes[0].x).toBeCloseTo(14, 0);
    expect(boxes[4].x + boxes[4].width).toBeCloseTo(width - 14, 0);

    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    expect((await page.locator('.sidebar').boundingBox()).height).toBeLessThanOrEqual(92);
  });
}

test('the phone bar is reached in the order it is read, and its popovers open under their buttons', async ({ page }) => {
  await page.setViewportSize({ width: 360, height: 800 });
  await signIn(page);
  await bell(page).focus();
  for (const next of [menuButton(page), ...SECTIONS.map((name) => section(page, name))]) {
    await page.keyboard.press('Tab');
    await expect(next).toBeFocused();
  }

  const under = async (button, popover) => {
    await button.click();
    await expect(popover).toBeVisible();
    const b = await button.boundingBox();
    // The popover may still be growing into place.
    await expect(async () => {
      const p = await popover.boundingBox();
      expect(p.y - (b.y + b.height)).toBeGreaterThanOrEqual(0);
      expect(p.y - (b.y + b.height)).toBeLessThanOrEqual(12);
      expect(p.x).toBeGreaterThanOrEqual(0);
      expect(p.x + p.width).toBeLessThanOrEqual(360);
    }).toPass({ timeout: 5000 });
    await page.keyboard.press('Escape');
    await expect(popover).toBeHidden();
  };
  await under(bell(page), page.getByRole('dialog', { name: 'Notifications' }));
  await under(menuButton(page), page.getByRole('menu', { name: 'Menu' }));
});

test('the desktop sidebar keeps its brand, and a shrunk sidebar does not reach the phone bar', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 800 });
  await signIn(page);
  const brand = page.locator('.brand');
  const name = page.locator('.brand-name');
  expect(await brand.boundingBox()).toEqual({ x: 10, y: 14, width: 195, height: 32 });
  expect(await page.locator('.brand img').boundingBox()).toEqual({ x: 18, y: 18, width: 24, height: 24 });
  await expect(name).toBeVisible();
  await expect(menuButton(page)).toBeHidden();

  await page.getByRole('button', { name: 'Shrink the sidebar' }).click();
  await expect(name).toBeHidden();
  await expect(page.locator('.brand img')).toBeVisible();
  expect((await page.locator('.sidebar').boundingBox()).width).toBe(56);

  await page.setViewportSize({ width: 360, height: 800 });
  await expect(name).toBeVisible();
  for (const label of SECTIONS) await expect(section(page, label).locator('.nav-label')).toBeVisible();
  expect((await page.locator('.sidebar').boundingBox()).width).toBe(360);
});
