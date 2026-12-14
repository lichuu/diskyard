import { test, expect } from '@playwright/test';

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
    const upkeep = page.getByRole('region', { name: 'Upkeep', exact: true });
    // Other specs share this server and add jobs, so check the demo's own.
    for (const id of ['job-backup-docs', 'job-mirror-media']) await expect(backups.locator(`li[data-job="${id}"]`)).toHaveCount(1);
    await expect(page.getByRole('region', { name: 'Snapshots', exact: true }).locator('li[data-job="job-snap-media"]')).toHaveCount(1);
    for (const id of ['job-scrub-tank', 'job-recycle-media']) await expect(upkeep.locator(`li[data-job="${id}"]`)).toHaveCount(1);
    const card = page.locator('li[data-job="job-backup-docs"]');
    await expect(card).toContainText('Backs up documents to s3:backups.example.com/nas');
    await expect(card).toContainText('Every night at 2:30');
    await expect(page.locator('li[data-job="job-scrub-tank"] .pills .badge')).toHaveText('Never run');
    await expect(card.locator('.pills .badge')).toHaveText(/^(Never run|Worked, .+)$/);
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

    // Run now: the pill says it worked and the log opens on the card.
    await card.getByRole('button', { name: 'Run now' }).click();
    const log = card.getByRole('region', { name: /^Log of / });
    await expect(log).toContainText('restic backup');
    await expect(card.locator('.pills .badge')).toHaveText(/^Worked, /, { timeout: 10000 });
    await log.getByRole('button', { name: 'Close' }).click();
    await expect(log).toHaveCount(0);

    // History is a table; each log opens in place.
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'History', exact: true }).click();
    const history = card.getByRole('region', { name: /^Run history/ });
    await expect(history.locator('tbody .badge').first()).toHaveText('Worked');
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
    await expect(form.getByRole('button', { name: /^(Back up my files|Keep earlier versions|Keep things healthy)/ })).toHaveCount(3);
    await expect(form.getByRole('button', { name: 'Create job' })).toHaveCount(0);
    await noOverflow(page, width, 'new job, step 1');
    await form.getByRole('button', { name: /^Keep things healthy/ }).click();
    await expect(form.getByRole('img', { name: 'Step 2 of 3' })).toBeVisible();
    await expect(form.getByRole('heading', { name: 'Keep things healthy' })).toBeVisible();
    await expect(form.getByRole('button', { name: /^Scrub a pool/ })).toBeVisible();
    await expect(form.getByRole('button', { name: /^Keep snapshots of a share/ })).toHaveCount(0);
    await form.getByRole('button', { name: 'Back', exact: true }).click();
    await form.getByRole('button', { name: /^Keep earlier versions/ }).click();
    await expect(form.locator('.ways button')).toHaveCount(2);
    await form.getByRole('button', { name: /^Keep snapshots of a share/ }).click();
    await expect(form.getByRole('img', { name: 'Step 3 of 3' })).toBeVisible();
    await expect(form.getByRole('heading', { name: 'Keep snapshots of a share' })).toBeVisible();
    await expect(form.getByLabel('Name', { exact: true })).toHaveValue('Daily Snapshot');
    await expect(form.getByLabel('Snapshots to keep')).toBeHidden();
    await expect(form.getByRole('radio', { name: 'Every night' })).toBeChecked();
    await expect(form.getByLabel(/^Schedule/)).toHaveCount(0);
    await form.getByRole('radio', { name: 'Custom' }).check();
    await form.getByLabel(/^Schedule/).fill('15 9 * * *');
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
    await expect(page.getByRole('region', { name: 'Snapshots of documents' })).toContainText('None yet');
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
    expect(errors).toEqual([]);
  });
}
