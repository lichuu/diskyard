import { test, expect } from './test.mjs';

// The Shares list on Protection: every share in a group, what to do about it,
// and the bell, the Overview and the brand as ways to it.

async function signIn(page, name, password = 'dev-password') {
  await page.goto('/');
  if (name) await page.getByLabel('Name', { exact: true }).fill(name);
  await page.getByLabel('Password', { exact: true }).fill(password);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

async function noOverflow(page, width, what) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth), what).toBeLessThanOrEqual(width);
}

const hoursAgo = (h) => new Date(Date.now() - h * 3600e3).toISOString();
const shareStatus = (name, more) => ({ name, path: `/srv/${name}`, snapshotCount: 0, status: 'at_risk', backedUp: false, ...more });
const ok = { status: 'warning', backedUp: true, lastBackupStatus: 'ok', lastBackupAt: hoursAgo(3) };
const EVERY_GROUP = [
  shareStatus('broken', { lastBackupStatus: 'failed', lastBackupAt: hoursAgo(5) }),
  shareStatus('unreadable', { ...ok, status: 'at_risk', lastVerifiedAt: hoursAgo(8), lastVerifiedSummary: 'failed: bad pack' }),
  ...['books', 'games', 'isos', 'media', 'music', 'tv'].map((n) => shareStatus(n)),
  shareStatus('photos', ok),
  shareStatus('letters', { ...ok, lastVerifiedAt: hoursAgo(900), lastVerifiedSummary: 'overdue: fine' }),
  shareStatus('documents', { ...ok, status: 'protected', lastVerifiedAt: hoursAgo(9) }),
  shareStatus('scratch', { status: 'not_needed' }),
];

async function fakeReadiness(page, shares) {
  await page.route('**/api/v1/recovery/readiness', (route) =>
    route.fulfill({ json: { overallStatus: 'at_risk', poolHealthSummary: '', hasConfigBackup: true, shares } }));
}

// Only the demo's own jobs, whatever other specs left on the server.
async function onlyJobs(page, keep) {
  await page.route('**/api/v1/jobs', async (route) => {
    if (route.request().method() !== 'GET') return route.fallback();
    const res = await route.fetch();
    const body = await res.json();
    await route.fulfill({ response: res, json: { ...body, jobs: body.jobs.filter(keep) } });
  });
}

const list = (page) => page.getByRole('region', { name: 'Shares', exact: true });
const group = (page, id) => list(page).locator(`li[data-share-group="${id}"]`);
const share = (page, name) => list(page).locator(`li[data-protect-share="${name}"]`);
const toggle = (row) => row.locator('.row-toggle');
const bell = (page) => page.getByRole('button', { name: /^Notifications/ });
const notices = (page) => page.getByRole('dialog', { name: 'Notifications' });
const titlePill = (page) => page.locator('.page-head .badge');

async function makeShare(page, name) {
  const path = `/mnt/tank/${name}`;
  expect((await page.request.post('/api/v1/folders', { data: { path } })).ok()).toBe(true);
  const res = await page.request.post('/api/v1/shares', {
    data: {
      name,
      path,
      comment: 'kept',
      smb: { enabled: true, browseable: true, access: 'public', recycleBin: false, timeMachine: false, windowsAcls: false, audit: false },
      nfs: { enabled: false },
    },
  });
  expect(res.ok()).toBe(true);
  return (await (await page.request.get('/api/v1/shares')).json()).shares.find((s) => s.name === name);
}

async function dropShare(page, name) {
  const sh = (await (await page.request.get('/api/v1/shares')).json()).shares.find((s) => s.name === name);
  if (sh) await page.request.delete(`/api/v1/shares/${name}?revision=${sh.revision}&id=${sh.id}`);
}

for (const width of [390, 1366]) {
  test(`the bell and the Overview lead to the group they name at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    await page.setViewportSize({ width, height: 900 });
    await fakeReadiness(page, EVERY_GROUP);
    await signIn(page);

    // Names under a notice about several shares, none under one about a single share.
    await bell(page).click();
    const link = notices(page).getByRole('link', { name: /^6 shares are not backed up\./ });
    await expect(link).toContainText('books, games, isos and 3 more');
    await expect(notices(page).getByRole('link', { name: /"photos" has not been checked/ }).locator('.notice-names')).toHaveCount(0);
    await expect(notices(page)).toContainText('The backup check for "letters" is out of date.');
    await expect(notices(page)).not.toContainText('scratch');
    await noOverflow(page, width, 'the bell with names');
    await link.click();
    const open = group(page, 'not-backed-up');
    await expect(open).toBeFocused();
    await expect(open).toBeInViewport();
    await expect(toggle(open)).toHaveAttribute('aria-expanded', 'true');
    await expect(share(page, 'tv')).toContainText('No backup yet');
    await noOverflow(page, width, 'an open group');

    // Every group in order, the rest shut; the good ones are quiet.
    await expect(list(page).locator('[data-share-group] > .row-line .row-title')).toHaveText([
      'The backup of "broken" is failing',
      'The backup check for "unreadable" is failing',
      '6 shares are not backed up',
      'The backup of "photos" has not been checked',
      'The backup check for "letters" is out of date',
      '1 share is backed up',
      '1 share needs no backup',
    ]);
    await expect(list(page).locator('.row-toggle[aria-expanded="true"]')).toHaveCount(1);
    await expect(group(page, 'backed-up').locator('.badge')).toHaveClass(/\bon\b/);
    await expect(group(page, 'no-backup-needed').locator('.badge')).not.toHaveClass(/hold|broken/);
    await expect(titlePill(page)).toHaveText('Backup of 1 share failing');
    // The list comes before the jobs.
    const top = (await list(page).boundingBox()).y;
    expect(top).toBeLessThan((await page.getByRole('region', { name: 'Backups', exact: true }).boundingBox()).y);

    // From the bell again, already on the page: the focus is not taken back.
    await bell(page).click();
    await notices(page).getByRole('link', { name: /"letters" is out of date/ }).click();
    await expect(notices(page)).toBeHidden();
    await expect(group(page, 'check-outdated')).toBeFocused();
    await page.waitForTimeout(300);
    await expect(group(page, 'check-outdated')).toBeFocused();
    await expect(share(page, 'letters')).toContainText('check overdue');

    // The Overview: its list, and each line of the Protection card.
    await page.getByRole('button', { name: 'Overview', exact: true }).click();
    const status = page.getByRole('status', { name: 'Server status' });
    await status.getByRole('button', { name: /need a look$/ }).click();
    await status.getByRole('link', { name: '6 shares are not backed up.' }).click();
    await expect(group(page, 'not-backed-up')).toBeFocused();
    await page.getByRole('button', { name: 'Overview', exact: true }).click();
    const card = page.getByRole('region', { name: 'Protection' });
    for (const [text, id] of [[/check overdue.*letters/, 'check-outdated'], [/Backed up.*documents.*Backed up/, 'backed-up']]) {
      await noOverflow(page, width, 'the Protection card');
      await card.getByRole('link', { name: text }).click();
      await expect(group(page, id)).toBeFocused();
      await expect(toggle(group(page, id))).toHaveAttribute('aria-expanded', 'true');
      await page.getByRole('button', { name: 'Overview', exact: true }).click();
    }
    expect(errors).toEqual([]);
  });

  test(`a share is backed up, checked and restored from its row at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    const name = `safe${width}`;
    const repo = `/mnt/tank/repo${width}`;
    const sh = await makeShare(page, name);
    expect((await page.request.put('/api/v1/backups/credentials', { data: { tool: 'restic', repo, password: 'stored-pass' } })).ok()).toBe(true);
    // One backup job, so one repository to offer.
    const other = await (await page.request.post('/api/v1/jobs', {
      data: { name: `Other ${width}`, kind: 'backup.restic', schedule: '', enabled: true, spec: { repo, paths: ['/srv/elsewhere'] } },
    })).json();
    const mine = new Set([other.id]);
    // Other specs leave shares behind; the server's word on this one is what counts.
    await page.route('**/api/v1/recovery/readiness', async (route) => {
      const res = await route.fetch();
      const body = await res.json();
      await route.fulfill({ response: res, json: { ...body, shares: body.shares.filter((s) => s.name === name) } });
    });
    await onlyJobs(page, (j) => mine.has(j.id) || j.name.endsWith(` ${name}`));
    await page.goto('/#/protection');

    // Back up: the last step, with the share and the repository filled in.
    const open = group(page, 'not-backed-up');
    if ((await toggle(open).getAttribute('aria-expanded')) !== 'true') await toggle(open).click();
    await noOverflow(page, width, 'not backed up');
    const backUp = share(page, name).getByRole('button', { name: `Back up ${name}` });
    await backUp.click();
    const form = page.getByRole('dialog', { name: 'New job' });
    await expect(form.getByRole('img', { name: 'Step 3 of 3' })).toBeVisible();
    await expect(form.getByRole('heading', { name: 'Back up a share (Rustic, restic)' })).toBeVisible();
    await expect(form.getByRole('combobox').first()).toHaveValue(name);
    await expect(form.getByLabel('Where the backup goes')).toHaveValue(repo);
    await expect(form.getByLabel(/^Backup password/)).toHaveAttribute('placeholder', 'Saved');
    await noOverflow(page, width, 'the dialog');
    // Given up: back on the button it came from.
    await page.keyboard.press('Escape');
    await expect(form).toHaveCount(0);
    await expect(backUp).toBeFocused();
    await backUp.click();
    await expect(form.getByLabel(/^Backup password/)).toHaveAttribute('placeholder', 'Saved');
    await form.getByLabel('Name', { exact: true }).fill(`Back up ${name}`);
    const post = page.waitForResponse((r) => r.url().endsWith('/api/v1/jobs') && r.request().method() === 'POST');
    await form.getByRole('button', { name: 'Create job' }).click();
    const made = await post;
    expect(made.request().postDataJSON()).toMatchObject({ kind: 'backup.restic', spec: { repo, shareId: sh.id, secretName: `restic:${repo}` } });
    const job = await made.json();

    // It has a job now, so the row leads there instead of making a second.
    const show = share(page, name).getByRole('button', { name: `Show job for ${name}` });
    await expect(show).toBeFocused();
    await show.click();
    const jobRow = page.locator(`li[data-job="${job.id}"]`);
    await expect(jobRow).toBeFocused();
    await jobRow.getByRole('button', { name: 'Run now' }).click();

    // Backed up but never checked, and there is no check to run.
    const unchecked = group(page, 'never-checked');
    await expect(unchecked).toContainText(`The backup of "${name}" has not been checked`);
    await unchecked.getByRole('button', { name: 'Add a check' }).click();
    await expect(form.getByRole('heading', { name: 'Verify a backup' })).toBeVisible();
    await expect(form.getByLabel('Backup to check')).toHaveValue(repo);
    await form.getByLabel('Name', { exact: true }).fill(`Check ${name}`);
    const post2 = page.waitForResponse((r) => r.url().endsWith('/api/v1/jobs') && r.request().method() === 'POST');
    await form.getByRole('button', { name: 'Create job' }).click();
    const check = await (await post2).json();
    expect(check.kind).toBe('backup.verify');

    // Check now runs that check and nothing else; the share is safe after it.
    const checkNow = unchecked.getByRole('button', { name: 'Check now' });
    await expect(checkNow).toBeFocused();
    await toggle(unchecked).click();
    await expect(share(page, name).getByRole('button', { name: `Restore ${name}` })).toBeVisible();
    await noOverflow(page, width, 'never checked');
    const started = [];
    page.on('request', (r) => { if (r.url().endsWith('/trigger')) started.push(r.url().split('/').at(-2)); });
    await checkNow.press('Enter');
    const safe = group(page, 'backed-up');
    await expect(safe).toBeVisible();
    await expect(unchecked).toHaveCount(0);
    expect(started).toEqual([check.id]);
    await expect.poll(() => page.evaluate(() => Boolean(document.activeElement?.closest('[data-share-group]')))).toBe(true);
    await bell(page).click();
    await expect(notices(page)).not.toContainText(`"${name}" has not been checked`);
    await page.keyboard.press('Escape');

    // Restore opens on the row of the job that has the backup.
    if ((await toggle(safe).getAttribute('aria-expanded')) !== 'true') await toggle(safe).click();
    await expect(share(page, name)).toContainText(/Backed up .*, checked /);
    await share(page, name).getByRole('button', { name: `Restore ${name}` }).click();
    await expect(jobRow).toBeFocused();
    await expect(jobRow).toBeInViewport();
    await expect(jobRow.getByRole('region', { name: `Restore from Back up ${name}` })).toBeVisible();
    await noOverflow(page, width, 'restore');

    for (const id of [job.id, check.id, other.id]) await page.request.delete(`/api/v1/jobs/${id}`);
    await dropShare(page, name);
    expect(errors).toEqual([]);
  });

  test(`the brand leads to the Overview at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    const brand = page.getByRole('link', { name: 'diskyard', exact: true });
    await expect(brand).toHaveAttribute('href', '#/overview');
    await page.getByRole('button', { name: 'Shares', exact: true }).click();
    await expect(page.locator('main h1')).toContainText('Shares');
    if (width > 780) await page.getByRole('button', { name: 'Shrink the sidebar' }).click();
    await brand.press('Enter');
    await expect(page.locator('main h1')).toHaveText('Overview');
    expect(new URL(page.url()).hash).toBe('#/overview');

    // Unsaved changes are asked about, as with the buttons under it.
    await page.goto('/#/system/config');
    await page.getByLabel('Server address for shares').fill('nas.example');
    await brand.click();
    const dialog = page.getByRole('alertdialog');
    await dialog.getByRole('button', { name: 'Cancel' }).or(dialog.getByRole('button', { name: /Keep/ })).first().click();
    expect(new URL(page.url()).hash).toMatch(/^#\/system/);
    await expect(page.getByLabel('Server address for shares')).toHaveValue('nas.example');
    await brand.click();
    await dialog.getByRole('button', { name: 'Discard Changes' }).click();
    await expect(page.locator('main h1')).toHaveText('Overview');
  });
}

for (const width of [390]) {
  test(`a share is marked as needing no backup and back on Protection at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    const name = `mute${width}`;
    const before = await makeShare(page, name);
    await page.goto('/#/protection');
    const row = group(page, 'not-backed-up');
    if ((await toggle(row).getAttribute('aria-expanded')) !== 'true') await toggle(row).click();
    const title = await row.locator('.row-title').first().textContent();
    await bell(page).click();
    await expect(notices(page)).toContainText(title);
    await page.keyboard.press('Escape');

    const put = page.waitForRequest((r) => r.method() === 'PUT' && r.url().endsWith(`/api/v1/shares/${name}`));
    await share(page, name).getByRole('button', { name: `No backup needed for ${name}` }).press('Enter');
    // The whole share goes back with the one change.
    expect((await put).postDataJSON()).toEqual({ ...before, noBackup: true });
    await expect(row.locator(`li[data-protect-share="${name}"]`)).toHaveCount(0);
    const muted = group(page, 'no-backup-needed');
    await expect(muted).toBeVisible();
    // The focus stays in the list, and the open row stays open.
    await expect.poll(() => page.evaluate(() => Boolean(document.activeElement?.closest('[data-share-group]')))).toBe(true);
    if (await row.count()) await expect(toggle(row)).toHaveAttribute('aria-expanded', 'true');
    await bell(page).click();
    await expect(notices(page)).not.toContainText(title);
    await expect(notices(page)).not.toContainText(name);
    await page.keyboard.press('Escape');

    if ((await toggle(muted).getAttribute('aria-expanded')) !== 'true') await toggle(muted).click();
    await noOverflow(page, width, 'no backup needed');
    await share(page, name).getByRole('button', { name: `Needs a backup: ${name}` }).click();
    await expect(row.locator(`li[data-protect-share="${name}"]`)).toHaveCount(1);
    await expect(row.locator('.row-title').first()).toHaveText(title);
    await bell(page).click();
    await expect(notices(page)).toContainText(title);
    await dropShare(page, name);
  });

  test(`without any backup job the shares to back up show at once at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await fakeReadiness(page, [shareStatus('media'), shareStatus('documents')]);
    await onlyJobs(page, (j) => j.kind !== 'backup.restic');
    await signIn(page);
    await page.goto('/#/protection');
    const open = group(page, 'not-backed-up');
    await expect(toggle(open)).toHaveAttribute('aria-expanded', 'true');
    await expect(titlePill(page)).toHaveText('2 shares not backed up');
    await share(page, 'media').getByRole('button', { name: 'Back up media' }).click();
    await expect(page.getByLabel('Where the backup goes')).toHaveValue('');
    await page.keyboard.press('Escape');
    // Shut by hand, it stays shut when the page reads the server again.
    await toggle(open).click();
    const read = page.waitForResponse('**/api/v1/recovery/readiness');
    await page.getByRole('button', { name: 'Refresh', exact: true }).click();
    await read;
    await expect(toggle(open)).toHaveAttribute('aria-expanded', 'false');
  });
}

test('a protection report that cannot be read gives no all-clear', async ({ page }) => {
  await page.route('**/api/v1/recovery/readiness', (route) => route.fulfill({ status: 503 }));
  await signIn(page);
  await page.goto('/#/protection');
  await expect(list(page)).toContainText('Could not check backup protection.');
  await expect(page.locator('.page-head .badge.on')).toHaveCount(0);
});

test('a viewer sees the shares of every group and no buttons', async ({ page }) => {
  await signIn(page);
  const viewer = { name: 'protect_viewer', password: 'protect-viewer-pass', role: 'viewer' };
  expect((await page.request.post('/api/v1/accounts', { data: viewer })).ok()).toBe(true);
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  await fakeReadiness(page, EVERY_GROUP);
  await page.getByLabel('Name', { exact: true }).fill(viewer.name);
  await page.getByLabel('Password', { exact: true }).fill(viewer.password);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
  await page.goto('/#/protection');
  await expect(list(page).locator('.row-toggle')).toHaveCount(7);
  for (const t of await list(page).locator('.row-toggle').all()) if ((await t.getAttribute('aria-expanded')) !== 'true') await t.click();
  await expect(list(page).locator('[data-protect-share]')).toHaveCount(EVERY_GROUP.length);
  await expect(list(page).locator('button:not(.row-toggle)')).toHaveCount(0);
});
