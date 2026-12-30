import { test, expect, holdResponse } from './test.mjs';

// The Protection page with the demo's jobs: cards grouped by what they
// protect against, one main button each, the rest in More; the new-job flow
// asks what to do first; snapshots are grouped per share; nothing scrolls
// sideways at phone and laptop widths.

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

async function noOverflow(page, width, what) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth), what).toBeLessThanOrEqual(width);
}

for (const width of [390, 1366]) {
  test(`protection jobs, new job, snapshots and cloud at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    page.on('response', (r) => {
      if (r.status() >= 400) errors.push(`${r.status()} ${r.url()}`);
    });
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    await page.goto('/#/protection');
    await expect(page.locator('main h1')).toHaveText('Protection');

    // Grouped cards in plain words.
    const backups = page.getByRole('region', { name: 'Backups', exact: true });
    const upkeep = page.getByRole('region', { name: 'Maintenance', exact: true });
    // Other specs share this server and add jobs, so check the demo's own.
    for (const id of ['job-backup-docs', 'job-mirror-media']) await expect(backups.locator(`li[data-job="${id}"]`)).toHaveCount(1);
    await expect(page.getByRole('region', { name: 'Snapshots', exact: true }).locator('li[data-job="job-snap-media"]')).toHaveCount(1);
    for (const id of ['job-scrub-tank', 'job-recycle-media']) await expect(upkeep.locator(`li[data-job="${id}"]`)).toHaveCount(1);
    const card = page.locator('li[data-job="job-backup-docs"]');
    await expect(card).toContainText('Backs up documents to backups.example.com');
    await expect(card).toContainText('Every night at 2:30');
    await expect(page.locator('li[data-job="job-scrub-tank"] .pills .badge')).toHaveText('Never run');
    await expect(card.locator('.pills .badge')).toHaveText(/^(Never run|Successful, .+)$/);
    await expect(card.getByText('backup.restic')).toBeHidden();
    await expect(page.locator('li[data-job="job-scrub-tank"]')).toContainText('Every Sunday at 4:00');
    await noOverflow(page, width, 'jobs');

    // Secondary actions wait in More; Delete is the only red one.
    for (const name of ['Edit', 'Pause', 'History', 'Restore', 'Delete']) {
      await expect(card.getByRole('button', { name, exact: true, includeHidden: true })).toBeHidden();
    }
    await card.locator('summary', { hasText: 'More' }).click();
    await expect(card.locator('.menu-item.danger')).toHaveCount(1);
    await expect(card.locator('.menu-item.danger')).toHaveAttribute('aria-label', 'Delete');
    await noOverflow(page, width, 'more menu');
    await page.keyboard.press('Escape');

    // Run now: the pill says it succeeded and the log opens on the card.
    await card.getByRole('button', { name: 'Run now' }).click();
    const log = card.getByRole('region', { name: /^Log of / });
    await expect(log).toContainText('restic backup');
    await expect(card.locator('.pills .badge')).toHaveText(/^Successful, /, { timeout: 10000 });
    await log.getByRole('button', { name: 'Close' }).click();
    await expect(log).toHaveCount(0);

    // History is a table; each log opens in place.
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'History', exact: true }).click();
    const history = card.getByRole('region', { name: /^Run history/ });
    await expect(history.locator('tbody .badge').first()).toHaveText('Successful');
    await history.getByRole('button', { name: 'Show log' }).first().click();
    await expect(history.locator('pre')).toContainText('restic backup');
    await noOverflow(page, width, 'history');
    await history.getByRole('button', { name: 'Hide log' }).click();
    await expect(history.locator('pre')).toHaveCount(0);

    // Pause turns the main button into Resume.
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'Pause', exact: true }).click();
    await expect(card.locator('.pills')).toContainText('Paused');
    await card.getByRole('button', { name: 'Resume', exact: true }).click();
    await expect(card.locator('.pills')).not.toContainText('Paused');

    // New job: one question at a time, then only that choice's fields.
    await page.getByRole('button', { name: 'New job' }).click();
    const form = page.getByRole('dialog', { name: 'New job' });
    // Nothing picked yet, so Escape just closes it.
    await page.keyboard.press('Escape');
    await expect(form).toHaveCount(0);
    await page.getByRole('button', { name: 'New job' }).click();
    await expect(form.getByRole('img', { name: 'Step 1 of 3' })).toBeVisible();
    await expect(form.getByRole('button', { name: 'Back', exact: true })).toHaveCount(0);
    await expect(form.getByRole('button', { name: /^(Backup|Snapshots|Maintenance)$/ })).toHaveCount(3);
    await expect(form.getByRole('button', { name: 'Create job' })).toHaveCount(0);
    await noOverflow(page, width, 'new job, step 1');
    await form.getByRole('button', { name: /^Maintenance$/ }).click();
    await expect(form.getByRole('img', { name: 'Step 2 of 3' })).toBeVisible();
    await expect(form).toBeFocused();
    await expect(form.getByRole('heading', { name: 'Maintenance' })).toBeVisible();
    await expect(form.getByRole('button', { name: /^Scrub a pool/ })).toBeVisible();
    await expect(form.getByRole('button', { name: /^Snapshot a share/ })).toHaveCount(0);
    await form.getByRole('button', { name: 'Back', exact: true }).click();
    await form.getByRole('button', { name: /^Snapshots$/ }).click();
    await expect(form.locator('.ways button')).toHaveCount(2);
    await form.getByRole('button', { name: /^Snapshot a share/ }).click();
    await expect(form.getByRole('img', { name: 'Step 3 of 3' })).toBeVisible();
    await expect(form).toBeFocused();
    await expect(form.getByRole('heading', { name: 'Snapshot a share' })).toBeVisible();
    await expect(form.getByLabel('Name', { exact: true })).toHaveValue('Daily Snapshot');
    await expect(form.getByLabel('Snapshots to keep')).toBeHidden();
    await expect(form.getByRole('radio', { name: 'Every night' })).toBeChecked();
    await expect(form.getByLabel('Cron schedule')).toHaveCount(0);
    await form.getByRole('radio', { name: 'Custom' }).check();
    await form.getByLabel('Cron schedule').fill('15 9 * * *');
    await form.getByLabel('Name', { exact: true }).fill(`Snapshots at ${width}`);
    await noOverflow(page, width, 'new job');
    const created = page.waitForRequest((r) => r.url().endsWith('/api/v1/jobs') && r.method() === 'POST');
    await form.getByRole('button', { name: 'Create job' }).click();
    const body = (await created).postDataJSON();
    expect(body).toMatchObject({ kind: 'snap.create', schedule: '15 9 * * *', spec: { shareName: 'documents', keepCount: 14 } });
    const made = page.locator('li[data-job]').filter({ hasText: `Snapshots at ${width}` });
    await expect(made).toContainText('Every day at 9:15');

    // Snapshots: grouped per share, newest first, Browse files the main action.
    const snapResp = await page.request.post('/api/v1/shares/media/snapshots', { data: { snapName: `manual_20261201-0${width}` } });
    expect(snapResp.ok()).toBe(true);
    await page.getByRole('button', { name: /^Snapshots/ }).click();
    const media = page.getByRole('region', { name: 'Snapshots of media' });
    await expect(media.locator('li[data-snapshot]').first()).toBeVisible();
    await expect(page.getByRole('region', { name: 'Snapshots of documents' })).toContainText('None');
    const before = await media.locator('li[data-snapshot]').count();
    const titles = await media.locator('li[data-snapshot] .card-title').allTextContents();
    expect(titles).toEqual([...titles].sort().reverse());
    await page.getByRole('button', { name: 'Take snapshot' }).click();
    const take = page.locator('form').filter({ hasText: 'Take a snapshot' });
    await take.getByRole('combobox').selectOption('media');
    await take.getByRole('button', { name: 'Take snapshot' }).click();
    await expect(media.locator('li[data-snapshot]')).toHaveCount(before + 1);
    const snap = media.locator('li[data-snapshot]').first();
    await expect(snap.getByRole('button', { name: 'Delete', exact: true, includeHidden: true })).toBeHidden();
    await snap.getByRole('button', { name: 'Browse files' }).click();
    await expect(media.getByRole('region', { name: 'Files in the snapshot' })).toBeVisible();
    await noOverflow(page, width, 'snapshots');

    // Cloud storage: a card per account, the form picks a provider card.
    await page.getByRole('button', { name: /^Cloud storage/ }).click();
    const remote = page.locator('li[data-remote="b2-offsite"]');
    await expect(remote).toContainText('Used by Offsite Cloud Mirror (media)');
    await expect(page.getByRole('radio', { name: 'Backblaze B2' })).toBeChecked();
    await noOverflow(page, width, 'cloud');

    // Each provider asks for what it needs; an SFTP server's host key is
    // trusted before the remote can be saved.
    await page.route('**/api/v1/backups/ssh/hostkey/scan', (route) =>
      route.fulfill({ json: { host: 'sftp.example', port: 2222, keys: [{ host: 'sftp.example', port: 2222, keyType: 'ssh-ed25519', publicKey: 'AAAA', fingerprint: 'SHA256:abc', line: 'x', trusted: false }] } }));
    await page.route('**/api/v1/backups/ssh/hostkey/trust', (route) =>
      route.fulfill({ json: { ok: true, knownHostsPath: '/x', key: { host: 'sftp.example', port: 2222, keyType: 'ssh-ed25519', publicKey: 'AAAA', fingerprint: 'SHA256:abc', line: 'x', trusted: true } } }));
    let saved;
    await page.route('**/api/v1/cloud/remotes', (route) => {
      if (route.request().method() !== 'POST') return route.fallback();
      saved = route.request().postDataJSON();
      return route.fulfill({ json: { ok: true } });
    });
    await expect(page.getByLabel('Application key ID (keyID)')).toBeVisible();
    await page.getByRole('radio', { name: 'SFTP' }).check({ force: true });
    await page.getByLabel('Name', { exact: true }).fill('box');
    await page.getByLabel('Host', { exact: true }).fill('sftp.example');
    await page.getByLabel('User', { exact: true }).fill('nas');
    await page.getByLabel('Port', { exact: true }).fill('2222');
    await page.getByLabel('Password', { exact: true }).fill('hunter22');
    await page.getByRole('button', { name: 'Scan host key' }).click();
    await expect(page.getByText('SHA256:abc')).toBeVisible();
    await page.getByRole('button', { name: 'Trust', exact: true }).click();
    await page.getByRole('alertdialog').getByRole('button', { name: 'Trust', exact: true }).click();
    await expect(page.getByText('Trusted', { exact: true })).toBeVisible();
    await noOverflow(page, width, 'sftp');
    await page.getByRole('button', { name: 'Save', exact: true }).click();
    await expect.poll(() => saved).toMatchObject({
      remote: { name: 'box', provider: 'sftp', options: { host: 'sftp.example', user: 'nas', port: '2222' } },
      secrets: { pass: 'hunter22' },
    });
    expect(errors).toEqual([]);
  });
}

test('the schedule preview always describes the latest choice', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/protection');
  const card = page.locator('[data-job="job-backup-docs"]');
  const url = '**/api/v1/schedule/preview';
  const first = await holdResponse(page, url, { valid: false, error: 'old schedule' });
  await card.locator('summary', { hasText: 'More' }).click();
  await card.getByRole('button', { name: 'Edit', exact: true }).click();
  await first.started;
  await card.getByRole('radio', { name: 'Custom' }).check();
  await card.getByLabel('Cron schedule').fill('15 9 * * *');
  await expect(card.locator('.sched-preview')).toContainText('09:15');
  await first.finish();
  await expect(card.locator('.sched-preview')).toContainText('09:15');
});

test('an old log cannot replace the output just refreshed', async ({ page }) => {
  await signIn(page);
  const runs = [{ id: 'test-run', status: 'ok', startedAt: '2026-01-01T00:00:00Z', trigger: 'manual' }];
  await page.route('**/jobs/job-backup-docs/runs*', (route) => route.fulfill({ json: { runs } }));
  const url = '**/jobs/runs/test-run/log';
  await page.route(url, (route) => route.fulfill({ json: { log: 'new log' } }));
  const old = await holdResponse(page, url, { log: 'old log' });
  await page.goto('/#/protection');
  const card = page.locator('[data-job="job-backup-docs"]');
  await card.locator('summary', { hasText: 'More' }).click();
  await card.getByRole('button', { name: 'History', exact: true }).click();
  await card.getByText('Show log').click();
  await old.started;
  await card.getByText('Refresh log').click();
  const log = card.locator('.run-log pre');
  await expect(log).toHaveText('new log');
  await old.finish();
  await expect(log).toHaveText('new log');
});

test('a log that answers slower than it is read again still appears', async ({ page }) => {
  await signIn(page);
  const runs = [{ id: 'test-run', status: 'running', startedAt: new Date().toISOString(), trigger: 'manual' }];
  await page.route('**/jobs/job-backup-docs/runs*', (route) => route.fulfill({ json: { runs } }));
  await page.route('**/jobs/runs/test-run/log', async (route) => {
    await new Promise((resolve) => setTimeout(resolve, 4000));
    await route.fulfill({ json: { log: 'copying files' } });
  });
  await page.goto('/#/protection');
  const card = page.locator('[data-job="job-backup-docs"]');
  await card.locator('summary', { hasText: 'More' }).click();
  await card.getByRole('button', { name: 'History', exact: true }).click();
  await card.getByText('Show log').click();
  await expect(card.locator('.run-log pre')).toHaveText('copying files', { timeout: 9000 });
});
