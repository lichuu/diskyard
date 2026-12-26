import { test, expect } from './test.mjs';

// Restoring from a backup job in the demo: pick a snapshot, browse into it,
// restore one file beside the original in the background, and see that
// replacing the original needs the box ticked. At phone and laptop widths.
for (const width of [390, 1366]) {
  test(`restore a file from a backup at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    page.on('response', (r) => {
      if (r.status() >= 400) errors.push(`${r.status()} ${r.url()}`);
    });
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/');
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
    await page.getByRole('button', { name: 'Protection', exact: true }).filter({ visible: true }).click();

    const card = page.locator('li[data-job="job-backup-docs"]');
    await expect(card.getByRole('button', { name: 'Restore', exact: true, includeHidden: true })).toBeHidden();
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'Restore', exact: true }).click();
    const panel = card.getByRole('region', { name: 'Restore from Nightly Restic Backup (documents)' });
    await expect(panel.getByRole('button', { name: 'Browse' }).first()).toBeVisible();
    await panel.getByRole('button', { name: 'Browse' }).first().click();
    await expect(panel.getByRole('button', { name: 'Documents/' })).toBeVisible();
    await panel.getByRole('button', { name: 'Documents/' }).click();
    const file = panel.getByRole('row').filter({ hasText: 'report.pdf' });
    await file.getByRole('button', { name: 'Restore…' }).click();

    const intoNew = panel.getByRole('radio', { name: /Into a new folder/ });
    const overOriginal = panel.getByRole('radio', { name: /Over the original/ });
    await expect(intoNew).toBeChecked();
    await expect(panel.getByText('The current version is kept beside it')).toBeVisible();
    await expect(panel.getByText(/goes into a new folder "diskyard-restore-…" in \/srv\/documents\/Documents \(beside the original\)/)).toBeVisible();

    await overOriginal.check();
    const replace = panel.getByRole('button', { name: 'Replace with the backup' });
    await expect(replace).toBeDisabled();
    await panel.getByLabel(/Replace the current files/).check();
    await expect(replace).toBeEnabled();
    await intoNew.check();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    await page.screenshot({ path: `../.dev/browser-results/backup-restore-${width}.png`, fullPage: true });

    await panel.getByRole('button', { name: 'Start restore' }).click();
    const log = card.getByRole('region', { name: /^Log of / });
    await expect(log).toContainText('backup.restore');
    await expect(log.locator('.badge').first()).toHaveText('Successful', { timeout: 10000 });
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    expect(errors).toEqual([]);
  });
}

const START = '/srv/documents';

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

// Opens a job's restore panel and records the folders it asks the server for.
async function openPanel(page, job = 'job-backup-docs') {
  const asked = [];
  page.on('request', (r) => {
    const m = new URL(r.url()).pathname.match(/\/backups\/([^/]+)\/files$/);
    if (m) asked.push(`${m[1]} ${new URL(r.url()).searchParams.get('path')}`);
  });
  await page.goto('/#/protection');
  const card = page.locator(`li[data-job="${job}"]`);
  await card.locator('summary', { hasText: 'More' }).click();
  await card.getByRole('button', { name: 'Restore', exact: true }).click();
  const panel = card.getByRole('region', { name: /^Restore from / });
  const browse = panel.getByRole('button', { name: 'Browse' });
  await expect(browse.first()).toBeVisible();
  return {
    asked,
    panel,
    browse,
    crumb: panel.locator('.crumbs .active'),
    folder: (name) => panel.getByRole('button', { name: `${name}/`, exact: true }),
    up: panel.getByRole('button', { name: 'Up', exact: true }),
    all: panel.getByRole('button', { name: 'All backups' }),
  };
}

// Holds the first request for a folder until the returned function answers it,
// with a file no other folder has, and the page has had time to show it.
async function holdFirst(page, path) {
  let held;
  await page.route(`**/files?path=${encodeURIComponent(path)}`, (route) => {
    if (held) return route.fallback();
    held = route;
  });
  return async () => {
    const done = page.waitForEvent('requestfinished', (r) => r === held.request());
    await held.fulfill({ json: { path, files: [{ name: 'late.txt', path: `${path}/late.txt`, isDir: false, sizeBytes: 1, modTime: '2026-12-11T02:00:00Z' }], truncated: false } });
    await done;
    await page.waitForTimeout(200);
  };
}

test('a backup folder that was opened is not asked for again', async ({ page }) => {
  await signIn(page);
  const { asked, browse, crumb, folder, up, all } = await openPanel(page);
  await browse.first().click();
  await folder('Documents').click();
  await folder('Contracts').click();
  await expect(crumb).toHaveText('Contracts');
  await up.click();
  await expect(crumb).toHaveText('Documents');
  await up.click();
  await expect(crumb).toHaveText('documents');
  await folder('Documents').click();
  await expect(crumb).toHaveText('Documents');
  await expect(folder('Contracts')).toBeVisible();
  const first = asked[0].split(' ')[0];
  expect(asked).toEqual([START, `${START}/Documents`, `${START}/Documents/Contracts`].map((p) => `${first} ${p}`));

  // Another backup has its own content.
  await all.click();
  await browse.nth(1).click();
  await expect(folder('Documents')).toBeVisible();
  expect(asked).toHaveLength(4);
  expect(asked[3]).toMatch(new RegExp(` ${START}$`));
  expect(asked[3].split(' ')[0]).not.toBe(first);
});

test('a shortened backup folder still says so when it is opened again', async ({ page }) => {
  await page.route(`**/files?path=${encodeURIComponent(START)}`, async (route) => {
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...(await response.json()), truncated: true } });
  });
  await signIn(page);
  const { asked, panel, browse, folder, up } = await openPanel(page);
  const note = panel.getByText(/^First \d+ items shown\.$/);
  await browse.first().click();
  await expect(note).toBeVisible();
  await folder('Documents').click();
  await expect(folder('Contracts')).toBeVisible();
  await expect(note).toHaveCount(0);
  await up.click();
  await expect(note).toBeVisible();
  expect(asked).toHaveLength(2);
});

test('a late reply does not replace the backup opened after it', async ({ page }) => {
  const release = await holdFirst(page, START);
  await signIn(page);
  const { panel, browse, folder, all } = await openPanel(page);
  await browse.first().click();
  await expect(panel.getByText('Reading the folder…')).toBeVisible();
  await all.click();
  await browse.nth(1).click();
  await expect(folder('Documents')).toBeVisible();
  await release();
  await expect(folder('Documents')).toBeVisible();
  await expect(panel.getByText('late.txt')).toHaveCount(0);
});

test('a late reply does not replace a remembered backup folder', async ({ page }) => {
  const release = await holdFirst(page, `${START}/Documents`);
  await signIn(page);
  const { asked, panel, browse, crumb, folder, all } = await openPanel(page);
  await browse.first().click();
  await folder('Documents').click();
  await expect(panel.getByText('Reading the folder…')).toBeVisible();
  await all.click();
  await browse.first().click();
  await expect(folder('Photos')).toBeVisible();
  expect(asked).toHaveLength(2);
  await release();
  await expect(crumb).toHaveText('documents');
  await expect(folder('Photos')).toBeVisible();
  await expect(panel.getByText('late.txt')).toHaveCount(0);
});

test('a backup folder that could not be read is asked for again', async ({ page }) => {
  let failed = false;
  await page.route(`**/files?path=${encodeURIComponent(`${START}/Documents`)}`, (route) => {
    if (failed) return route.fallback();
    failed = true;
    return route.fulfill({ status: 502, json: { detail: 'the repository did not answer' } });
  });
  await signIn(page);
  const { asked, panel, browse, folder } = await openPanel(page);
  await browse.first().click();
  await folder('Documents').click();
  await expect(panel.locator('.notice.bad')).toHaveText('the repository did not answer');
  await folder('Documents').click();
  await expect(folder('Contracts')).toBeVisible();
  await expect(panel.locator('.notice.bad')).toHaveCount(0);
  expect(asked).toHaveLength(3);
});

test('a job moved to another repository reads its backups and folders again', async ({ page }) => {
  await signIn(page);
  const spec = { repo: 's3:backups.example.com/first', paths: [START] };
  const made = await page.request.post('/api/v1/jobs', {
    data: { name: 'Moved backup', kind: 'backup.restic', schedule: '', enabled: true, spec },
  });
  expect(made.ok()).toBe(true);
  const { id } = await made.json();
  try {
    const { asked, browse, folder } = await openPanel(page, id);
    await browse.first().click();
    await expect(folder('Documents')).toBeVisible();
    const lists = [];
    page.on('request', (r) => { if (r.url().endsWith(`/jobs/${id}/backups`)) lists.push(r.url()); });

    // Pausing or renaming keeps the panel where it is.
    const refreshed = page.waitForResponse((r) => r.url().endsWith('/api/v1/jobs') && r.request().method() === 'GET');
    expect((await page.request.put(`/api/v1/jobs/${id}`, { data: { name: 'Moved backup 2' } })).ok()).toBe(true);
    await refreshed;
    await expect(page.locator(`li[data-job="${id}"]`)).toContainText('Moved backup 2');
    await expect(folder('Documents')).toBeVisible();
    expect(lists).toHaveLength(0);

    expect((await page.request.put(`/api/v1/jobs/${id}`, { data: { spec: { ...spec, repo: 's3:backups.example.com/second' } } })).ok()).toBe(true);
    await expect(browse.first()).toBeVisible();
    expect(lists).toHaveLength(1);
    await browse.first().click();
    await expect(folder('Documents')).toBeVisible();
    expect(asked).toHaveLength(2);
  } finally {
    await page.request.delete(`/api/v1/jobs/${id}`);
  }
});
