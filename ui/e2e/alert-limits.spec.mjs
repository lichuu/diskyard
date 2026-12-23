import { test, expect } from './test.mjs';

// Alert limits: an admin changes one, it is still there after a reload, and
// one turned off reads Off.

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

const limitsForm = (page) => page.getByRole('form', { name: 'Alert limits' });

async function putDefaults(page) {
  await page.evaluate(async () => {
    const got = await (await fetch('/api/v1/alerts')).json();
    const settings = {
      remindHours: 24,
      pushContact: got.settings?.pushContact ?? '',
      limits: { hddWarnC: 55, hddCriticalC: 60, ssdWarnC: 70, ssdCriticalC: 80, poolWarnPct: 90, poolCriticalPct: 95, poolFullDays: 14, scrubDays: 35, diskErrors: true },
    };
    await fetch('/api/v1/alerts/settings', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ settings }) });
  });
}

test.beforeEach(async ({ page }) => {
  await signIn(page);
  await putDefaults(page);
});

test.afterEach(async ({ page }) => {
  await putDefaults(page);
});

for (const width of [390, 1366]) {
  test(`an alert limit is changed, kept after a reload, and turned off at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/#/system/alerts');
    const form = limitsForm(page);
    const hddWarn = form.getByRole('textbox', { name: 'Hard disk temperature warning' });
    const ssdWarn = form.getByRole('textbox', { name: 'SSD temperature warning' });
    await expect(hddWarn).toHaveValue('55');
    await expect(form.getByRole('textbox', { name: 'Reminder' })).toHaveValue('24');
    await expect(form.getByRole('textbox', { name: 'Pool full in' })).toHaveValue('14');
    await expect(form.getByRole('switch', { name: 'New disk errors' })).toBeChecked();
    await expect(form.getByRole('switch', { name: "NVMe drive's own limits" })).toBeChecked();

    // Critical at or under warning is caught at its field, before anything is sent.
    let puts = 0;
    page.on('request', (r) => { if (r.method() === 'PUT' && r.url().endsWith('/api/v1/alerts/settings')) puts++; });
    await hddWarn.fill('65');
    await form.getByRole('button', { name: 'Save' }).click();
    await expect(form.getByRole('textbox', { name: 'Hard disk temperature critical' })).toHaveAttribute('aria-invalid', 'true');
    await expect(form).toContainText('Above warning');
    expect(puts).toBe(0);

    // A good value and one limit off.
    await hddWarn.fill('50');
    await ssdWarn.fill('');
    await form.getByRole('textbox', { name: 'Pool full in' }).fill('');
    await expect(ssdWarn).toHaveAttribute('placeholder', 'Off');
    await form.getByRole('switch', { name: 'New disk errors' }).uncheck();
    const saved = page.waitForResponse((r) => r.request().method() === 'PUT' && r.url().endsWith('/api/v1/alerts/settings'));
    await form.getByRole('button', { name: 'Save' }).click();
    expect((await saved).status()).toBe(200);
    await expect(page.locator('.toast').last()).toContainText('Alert limits saved.');

    await page.reload();
    await expect(hddWarn).toHaveValue('50');
    await expect(ssdWarn).toHaveValue('');
    await expect(ssdWarn).toHaveAttribute('placeholder', 'Off');
    await expect(form.getByRole('switch', { name: 'New disk errors' })).not.toBeChecked();
    await expect(form.getByRole('textbox', { name: 'Pool full in' })).toHaveValue('');
    // The reminder was sent back as it was read.
    await expect(form.getByRole('textbox', { name: 'Reminder' })).toHaveValue('24');
    const box = await form.boundingBox();
    expect(box.width).toBeLessThanOrEqual(width);
  });
}

test('the server says why it refused, next to the form', async ({ page }) => {
  await page.route('**/api/v1/alerts/settings', (route) =>
    route.fulfill({ status: 400, contentType: 'application/problem+json', json: { title: 'Bad Request', status: 400, detail: 'SSD temperature: the critical limit must be above the warning limit' } }),
  );
  await page.goto('/#/system/alerts');
  const form = limitsForm(page);
  await form.getByRole('textbox', { name: 'Pool space warning' }).fill('80');
  await form.getByRole('button', { name: 'Save' }).click();
  await expect(form.getByRole('alert')).toContainText('the critical limit must be above the warning limit');
});

test('a restored destination can be completed and turned back on', async ({ page }) => {
  let saved = { id: 'restored', name: 'Restored phone', kind: 'heartbeat', endpoint: '', enabled: false, config: { intervalMinutes: '7' } };
  await page.route('**/api/v1/alerts', (route) =>
    route.fulfill({ json: { routes: [saved], active: [], settings: { remindHours: 24 } } }),
  );
  await page.route('**/api/v1/alerts/routes', (route) => {
    saved = route.request().postDataJSON().route;
    return route.fulfill({ json: saved });
  });
  await page.goto('/#/system/alerts');
  const card = page.getByRole('listitem').filter({ hasText: 'Restored phone' });
  await expect(card).toContainText('Off');
  await card.getByText('More', { exact: true }).click();
  await card.getByRole('button', { name: 'Edit', exact: true }).click();
  const enabled = page.getByRole('checkbox', { name: 'Enable destination' });
  await expect(enabled).not.toBeChecked();
  await page.getByLabel('Ping address', { exact: true }).fill('https://example.invalid/topic');
  await enabled.check();
  await page.getByRole('button', { name: 'Save destination' }).click();
  await expect(card).toContainText('Not used yet');
  expect(saved).toMatchObject({ id: 'restored', enabled: true, endpoint: 'https://example.invalid/topic', config: { intervalMinutes: '7' } });
});
