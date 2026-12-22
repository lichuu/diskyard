import { test, expect } from './test.mjs';

// The bell: the Overview's findings and the server's alerts in one list, and
// dismissals kept on the server for the signed-in user. Alerts are faked per
// test (the real check needs two minutes to raise one); everything else is
// the dev server's.

const fullPool = (level) => ({
  key: 'pool:btrfs:btrfs-5509e150:space',
  source: 'storage',
  level,
  message: `Pool cache (btrfs) is ${level === 'critical' ? 98 : 91}% full (10.2 GiB free).`,
  firstSeen: '2026-12-14T08:00:00Z',
  lastSeen: '2026-12-14T08:00:00Z',
});
// The dev server's own storage report already says this disk is wearing out.
const wornDisk = {
  key: 'disk:sdb:warning',
  source: 'storage',
  level: 'warning',
  message: 'Disk sdb (WDC WD80EFBX, serial VDG102) shows early signs of failure in SMART: 8 reallocated sectors. Plan to replace it.',
  firstSeen: '2026-12-14T08:00:00Z',
  lastSeen: '2026-12-14T08:00:00Z',
};

// A warning only the alert check reports.
const failedJob = {
  key: 'job:job-nightly:failed',
  source: 'jobs',
  level: 'warning',
  message: 'Job "Nightly backup (photos)" failed: repository is locked',
  firstSeen: '2026-12-14T08:00:00Z',
  lastSeen: '2026-12-14T08:00:00Z',
};

async function fakeAlerts(page, initial) {
  const state = { active: initial };
  await page.route('**/api/v1/alerts', (route) =>
    route.fulfill({ json: { active: state.active, routes: [], settings: { remindHours: 24 } } }),
  );
  return state;
}

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

async function clearDismissals(page) {
  const status = await page.evaluate(async () => {
    const r = await fetch('/api/v1/me/dismissed-notices', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ dismissed: [] }),
    });
    return r.status;
  });
  expect(status).toBe(200);
}

const bell = (page) => page.getByRole('button', { name: /^Notifications/ });
const panel = (page) => page.getByRole('dialog', { name: 'Notifications' });
const shown = (page) => panel(page).getByRole('list', { name: 'Needs a look' }).getByRole('listitem');
const hidden = (page) => panel(page).getByRole('list', { name: 'Dismissed' }).getByRole('listitem');

async function openBell(page) {
  if (await panel(page).isVisible()) await page.keyboard.press('Escape');
  await bell(page).click();
  await expect(panel(page)).toBeVisible();
}

test.beforeEach(async ({ page }) => {
  await signIn(page);
  await clearDismissals(page);
});

// Leave nothing dismissed for the specs that run after this one.
test.afterEach(async ({ page }) => {
  if (page.url().startsWith('http')) await clearDismissals(page).catch(() => {});
});

test('a slow earlier bell refresh cannot clear a newer alert', async ({ page }) => {
  const first = Promise.withResolvers();
  let calls = 0;
  await page.route('**/api/v1/alerts', (route) => {
    if (++calls === 1) {
      first.resolve(route);
      return;
    }
    return route.fulfill({ json: { active: [failedJob] } });
  });
  await openBell(page);
  const pending = await first.promise;
  await openBell(page);
  const job = shown(page).filter({ hasText: 'Nightly backup (photos)' });
  await expect(job).toHaveCount(1);
  const finished = page.waitForEvent('requestfinished', (req) => req === pending.request());
  await pending.fulfill({ json: { active: [] } });
  await finished;
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  await expect(job).toHaveCount(1);
});

test('a failed protection report stays visible in the bell', async ({ page }) => {
  await page.route('**/api/v1/recovery/readiness', (route) => route.fulfill({ status: 503 }));
  await page.reload();
  await expect(page.getByRole('region', { name: 'Protection' })).toContainText('Not available.');
  await openBell(page);
  await expect(shown(page).filter({ hasText: 'Could not check backup protection.' })).toHaveCount(1);
});

test('alerts join the bell worst first, each condition once, and every count agrees', async ({ page }) => {
  await fakeAlerts(page, [wornDisk, fullPool('critical'), failedJob]);
  await page.reload();
  await openBell(page);
  const items = shown(page);
  // The full pool was only an alert; the worn disk was both, and is one item.
  await expect(items.filter({ hasText: 'Pool cache (btrfs) is 98% full' })).toHaveCount(1);
  await expect(items.filter({ hasText: 'sdb' })).toHaveCount(1);
  await expect(items.filter({ hasText: 'sdb' })).toContainText('Plan to replace it.');
  await expect(items.filter({ hasText: 'Nightly backup (photos)' })).toHaveCount(1);
  // Each notice is itself the link, one line with its x: no Open buttons.
  await expect(items.filter({ hasText: 'Nightly backup (photos)' }).getByRole('link')).toHaveAttribute('href', '#/protection/jobs');
  await expect(panel(page).getByRole('link', { name: /^Open / })).toHaveCount(0);
  // Worst first: the failures lead.
  await expect(items.nth(0)).toHaveClass(/broken/);
  await expect(items.nth(1)).toHaveClass(/broken/);
  await expect(items.last()).toHaveClass(/hold/);
  await expect(items.filter({ hasText: 'Pool cache' }).getByRole('link')).toHaveAttribute('href', '#/storage');
  const box = await items.filter({ hasText: 'Pool cache' }).getByRole('link').boundingBox();
  expect(box.height).toBeGreaterThanOrEqual(44);
  const n = await items.count();
  await expect(bell(page)).toHaveAccessibleName(`Notifications, ${n} need a look`);
  await page.keyboard.press('Escape');
  await expect(panel(page)).toBeHidden();
  await expect(page.getByRole('status', { name: 'Server status' })).toContainText(`${n} things need a look`);

  // The Alerts tab lists what is up now, each alert a link to where it is
  // dealt with, with no sentence about the bell.
  await page.getByRole('button', { name: 'System', exact: true }).click();
  await page.getByRole('button', { name: 'Alerts', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Alerts now' })).toBeVisible();
  await expect(page.getByRole('link', { name: /Pool cache \(btrfs\) is 98% full/ })).toHaveAttribute('href', '#/storage');
  await expect(page.getByText('The bell shows these too')).toHaveCount(0);
});

test('a dismissed notice stays away after a reload and in another browser, and can be shown again', async ({ page, browser }) => {
  await fakeAlerts(page, [failedJob]);
  await page.reload();
  await openBell(page);
  const before = await shown(page).count();
  const job = (p) => shown(p).filter({ hasText: 'Nightly backup (photos)' });
  await job(page).getByRole('button', { name: 'Dismiss' }).click();
  await expect(job(page)).toHaveCount(0);
  await expect(shown(page)).toHaveCount(before - 1);
  if (before > 1) await expect(bell(page)).toHaveAccessibleName(`Notifications, ${before - 1} need a look`);
  await expect(panel(page)).toContainText('Dismissed (1)');

  await page.reload();
  await openBell(page);
  await expect(job(page)).toHaveCount(0);
  await expect(panel(page)).toContainText('Dismissed (1)');

  // Another browser, same user: the server kept it.
  const other = await browser.newContext();
  const second = await other.newPage();
  await fakeAlerts(second, [failedJob]);
  await signIn(second);
  await openBell(second);
  await expect(panel(second)).toContainText('Dismissed (1)');
  await expect(job(second)).toHaveCount(0);
  await other.close();

  await panel(page).getByRole('button', { name: 'Dismissed (1)' }).click();
  await expect(hidden(page)).toHaveCount(1);
  await expect(hidden(page)).toContainText('Nightly backup (photos)');
  await hidden(page).getByRole('button', { name: 'Show again' }).click();
  await expect(job(page)).toHaveCount(1);
  await expect(panel(page).getByRole('list', { name: 'Dismissed' })).toHaveCount(0);
});

test('clear all puts everything away, failures only for a day', async ({ page }) => {
  await fakeAlerts(page, [fullPool('critical')]);
  await page.reload();
  await openBell(page);
  const n = await shown(page).count();
  await expect(shown(page).filter({ hasText: 'Pool cache' }).getByRole('button', { name: 'Hide for a day' })).toBeVisible();
  await panel(page).getByRole('button', { name: 'Clear all' }).click();
  await expect(panel(page).getByRole('list', { name: 'Needs a look' })).toHaveCount(0);
  await expect(panel(page).getByRole('button', { name: `Dismissed (${n})` })).toBeVisible();
  await expect(bell(page)).toHaveAccessibleName('Notifications, nothing new');
  await expect(page.locator('.bell-count')).toHaveCount(0);

  await panel(page).getByRole('button', { name: `Dismissed (${n})` }).click();
  await expect(hidden(page)).toHaveCount(n);
  await expect(hidden(page).filter({ hasText: 'Pool cache' })).toContainText(/Hidden until \d{1,2}:\d\d.* (today|tomorrow)/);
  // The server holds the failure for a day, the rest while unchanged.
  const stored = await page.evaluate(async () => (await (await fetch('/api/v1/me/dismissed-notices')).json()).dismissed);
  expect(stored).toHaveLength(n);
  const failures = stored.filter((d) => d.until);
  expect(failures.length).toBeGreaterThanOrEqual(1);
  for (const d of failures) {
    const left = Date.parse(d.until) - Date.now();
    expect(left).toBeGreaterThan(23 * 3600_000);
    expect(left).toBeLessThanOrEqual(24 * 3600_000);
  }
  // The Overview still tells the truth about the server.
  await page.keyboard.press('Escape');
  await expect(page.getByRole('status', { name: 'Server status' })).toContainText(`${n} things need a look`);
});

test('a dismissed notice comes back when it gets worse', async ({ page }) => {
  const alerts = await fakeAlerts(page, [fullPool('warning')]);
  await page.reload();
  await openBell(page);
  const pool = () => shown(page).filter({ hasText: 'Pool cache (btrfs)' });
  await pool().getByRole('button', { name: 'Dismiss' }).click();
  await expect(pool()).toHaveCount(0);

  // Same warning, read again: still away.
  await openBell(page);
  await expect(pool()).toHaveCount(0);

  // Now it is a failure: back, and it can only be hidden for a day.
  alerts.active = [fullPool('critical')];
  await openBell(page);
  await expect(pool()).toHaveCount(1);
  await expect(pool()).toHaveClass(/broken/);
  await expect(pool()).toContainText('98% full');
  await expect(pool().getByRole('button', { name: 'Hide for a day' })).toBeVisible();
  // The old dismissal no longer applies, so it was dropped.
  const stored = await page.evaluate(async () => (await (await fetch('/api/v1/me/dismissed-notices')).json()).dismissed);
  expect(stored).toEqual([]);
});

const degradedTank = {
  key: 'pool:zfs:tank:state',
  source: 'storage',
  level: 'critical',
  message: 'Pool tank (zfs) is degraded',
  firstSeen: '2026-12-14T08:00:00Z',
  lastSeen: '2026-12-14T08:00:00Z',
};

for (const width of [390, 1440]) {
  test(`an alert row and its bell notice open the pool or disk they name at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await fakeAlerts(page, [degradedTank, wornDisk]);
    await page.reload();
    await page.getByRole('button', { name: 'System', exact: true }).click();
    await page.getByRole('button', { name: 'Alerts', exact: true }).click();
    const row = page.getByRole('link', { name: /Pool tank \(zfs\) is degraded/ });
    await expect(row).toHaveAttribute('href', '#/storage');
    // The source is not a second line under it.
    await expect(row).not.toContainText('storage');
    const box = await row.boundingBox();
    expect(box.height).toBeGreaterThanOrEqual(44);
    await row.click();
    await expect(page.locator('main h1')).toContainText('Storage');
    await expect(page.getByRole('button', { name: 'Details of tank' })).toHaveAttribute('aria-expanded', 'true');

    // The bell's notice for the worn disk goes to the same place, the disk opened.
    await bell(page).click();
    await shown(page).filter({ hasText: 'sdb' }).getByRole('link').click();
    await expect(panel(page)).toBeHidden();
    await expect(page.getByRole('button', { name: /Details of .*\(sdb\)/ })).toHaveAttribute('aria-expanded', 'true');
  });
}
