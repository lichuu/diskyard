import { test, expect } from './test.mjs';

// A restic job's newer settings and a run report go out in one PUT, and a
// share marked as needing no backup leaves the "not backed up" notice.

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

async function noOverflow(page, width, what) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth), what).toBeLessThanOrEqual(width);
}

// The notice for the shares that are not backed up, as the console words it.
async function notBackedUpText(page) {
  const res = await page.request.get('/api/v1/recovery/readiness');
  expect(res.ok()).toBe(true);
  const open = (await res.json()).shares.filter((s) => !s.backedUp && s.status !== 'not_needed');
  if (open.length === 0) return null;
  return open.length === 1 ? `"${open[0].name}" is not backed up.` : `${open.length} shares are not backed up.`;
}

for (const width of [390]) {
  test(`a restic job saves monthly retention, prune, excludes, settings and a report at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    const made = await page.request.post('/api/v1/jobs', {
      data: {
        name: `Restic edit ${width}`,
        kind: 'backup.restic',
        schedule: '',
        enabled: false,
        spec: { repo: `/mnt/e2e-repo-${width}`, paths: ['/srv/media'], keepDaily: 7, keepWeekly: 4 },
      },
    });
    expect(made.ok()).toBe(true);
    const job = await made.json();

    await page.goto('/#/protection');
    const card = page.locator(`li[data-job="${job.id}"]`);
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'Edit', exact: true }).click();
    const panel = card.getByRole('region', { name: `Edit Restic edit ${width}` });

    await panel.locator('summary', { hasText: 'Keep 7 daily, 4 weekly' }).click();
    await panel.getByLabel('Monthly', { exact: true }).fill('6');
    await expect(panel.locator('summary', { hasText: 'Keep 7 daily, 4 weekly, 6 monthly' })).toBeVisible();
    await panel.getByRole('radio', { name: 'Weekly', exact: true }).check();
    await panel.getByLabel('Exclude (one pattern per line)').fill('*.tmp\n/srv/media/cache\n');
    await panel.getByRole('checkbox', { name: "Diskyard's settings" }).check();
    await panel.locator('summary', { hasText: 'Report, none' }).click();
    await panel.getByRole('radio', { name: 'Gatus', exact: true }).check();
    await panel.getByLabel('Address', { exact: true }).fill('https://status.example/api/v1/endpoints/nas_backup/external');
    await panel.getByLabel('Token', { exact: true }).fill('tok-123');
    await noOverflow(page, width, 'restic edit, every section open');

    const put = page.waitForRequest((r) => r.url().endsWith(`/api/v1/jobs/${job.id}`) && r.method() === 'PUT');
    await panel.getByRole('button', { name: 'Save changes' }).click();
    const body = (await put).postDataJSON();
    expect(body.reportToken).toBe('tok-123');
    expect(body.spec).toEqual({
      repo: `/mnt/e2e-repo-${width}`,
      paths: ['/srv/media'],
      keepDaily: 7,
      keepWeekly: 4,
      keepMonthly: 6,
      // Chosen when the job was made; the form keeps it.
      engine: 'rustic',
      pruneEvery: 'week',
      exclude: ['*.tmp', '/srv/media/cache'],
      settings: true,
      report: { type: 'gatus', url: 'https://status.example/api/v1/endpoints/nas_backup/external' },
    });
    await expect(panel).toHaveCount(0);

    // Opened again, it shows what was saved and that a token is stored.
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'Edit', exact: true }).click();
    await expect(panel.locator('summary', { hasText: 'Keep 7 daily, 4 weekly, 6 monthly, 2 excluded' })).toBeVisible();
    await expect(panel.getByRole('checkbox', { name: "Diskyard's settings" })).toBeChecked();
    await panel.locator('summary', { hasText: 'Report, Gatus, token saved' }).click();
    await expect(panel.getByLabel('Token', { exact: true })).toHaveAttribute('placeholder', 'Saved');

    // None takes the report away and an empty token keeps nothing extra.
    await panel.getByRole('radio', { name: 'None', exact: true }).check();
    const put2 = page.waitForRequest((r) => r.url().endsWith(`/api/v1/jobs/${job.id}`) && r.method() === 'PUT');
    await panel.getByRole('button', { name: 'Save changes' }).click();
    const body2 = (await put2).postDataJSON();
    expect(body2.spec.report).toBeUndefined();
    expect(body2.reportToken).toBeUndefined();
    expect(body2.spec.keepMonthly).toBe(6);

    await page.request.delete(`/api/v1/jobs/${job.id}`);
    expect(errors).toEqual([]);
  });

  test(`the program of a backup is chosen, shown and switched at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    await page.goto('/#/protection');
    await page.getByRole('button', { name: 'New job' }).click();
    const form = page.getByRole('dialog', { name: 'New job' });
    await form.getByRole('button', { name: /^Backup$/ }).click();
    await form.getByRole('button', { name: /^Back up a share \(Rustic, restic\)/ }).click();
    const program = form.getByRole('radiogroup', { name: 'Program' });
    const restic = program.getByRole('radio', { name: 'restic', exact: true });
    const rustic = program.getByRole('radio', { name: 'Rustic', exact: true });
    // It follows the address until somebody picks.
    const where = form.getByLabel('Where the backup goes');
    await where.fill('sftp:nas@backup.example:/repo');
    await expect(restic).toBeChecked();
    await where.fill(`/mnt/program-repo-${width}`);
    await expect(rustic).toBeChecked();
    await form.getByLabel('Name', { exact: true }).fill(`Program ${width}`);
    await noOverflow(page, width, 'new backup job');
    const post = page.waitForRequest((r) => r.url().endsWith('/api/v1/jobs') && r.method() === 'POST');
    await form.getByRole('button', { name: 'Create job' }).click();
    // Not picked, so not sent: the server chooses when it saves the job.
    expect((await post).postDataJSON().spec.engine).toBeUndefined();
    await expect(page.getByText(`Job "Program ${width}" created. It uses Rustic.`)).toBeVisible();

    // Switched to restic in the edit form; nothing else changes.
    const card = page.locator('li[data-job]').filter({ hasText: `Program ${width}` });
    await expect(card.locator('.job-what')).toContainText(`to /mnt/program-repo-${width}`);
    await expect(card.locator('.job-what')).not.toContainText('Rustic');
    await card.locator('.row-toggle').click();
    const usedProgram = card.locator('dl.kv dt', { hasText: /^Program$/ }).locator('xpath=following-sibling::dd[1]');
    await expect(usedProgram).toHaveText('Rustic');
    const id = await card.getAttribute('data-job');
    const before = (await (await page.request.get('/api/v1/jobs')).json()).jobs.find((j) => j.id === id);
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'Edit', exact: true }).click();
    const panel = card.getByRole('region', { name: `Edit Program ${width}` });
    await expect(panel.getByRole('radio', { name: 'Rustic', exact: true })).toBeChecked();
    await panel.getByRole('radio', { name: 'restic', exact: true }).check();
    await noOverflow(page, width, 'edit a backup job');
    await panel.getByRole('button', { name: 'Save changes' }).click();
    await expect(panel).toHaveCount(0);
    const after = (await (await page.request.get('/api/v1/jobs')).json()).jobs.find((j) => j.id === id);
    expect(after.spec).toEqual({ ...before.spec, engine: 'restic' });
    await expect(usedProgram).toHaveText('restic');

    // An exclude pattern Rustic cannot apply: the form shows restic, and
    // the job is saved with it.
    await page.getByRole('button', { name: 'New job' }).click();
    await form.getByRole('button', { name: /^Back up a share \(Rustic, restic\)/ }).click();
    await where.fill(`/mnt/program-repo-${width}`);
    await expect(rustic).toBeChecked();
    await form.locator('summary', { hasText: /^Keep / }).click();
    await form.getByLabel('Exclude (one pattern per line)').fill('?.tmp');
    await expect(restic).toBeChecked();
    await form.getByLabel('Name', { exact: true }).fill(`Excluded ${width}`);
    await form.getByRole('button', { name: 'Create job' }).click();
    await expect(page.getByText(`Job "Excluded ${width}" created. It uses restic.`)).toBeVisible();
    const excluded = page.locator('li[data-job]').filter({ hasText: `Excluded ${width}` });
    const excludedId = await excluded.getAttribute('data-job');
    const saved = (await (await page.request.get('/api/v1/jobs')).json()).jobs.find((j) => j.id === excludedId);
    expect(saved.spec.engine).toBe('restic');
    await page.request.delete(`/api/v1/jobs/${excludedId}`);

    // A verify job has the same choice.
    await page.getByRole('button', { name: 'New job' }).click();
    // It opens at the group of the job made last.
    await form.getByRole('button', { name: 'Back', exact: true }).click();
    await form.getByRole('button', { name: 'Maintenance', exact: true }).click();
    await form.getByRole('button', { name: /^Verify a backup/ }).click();
    await form.getByLabel('Backup to check').fill(`/mnt/program-repo-${width}`);
    await expect(restic).toBeChecked();
    await rustic.check();
    await form.getByLabel('Backup to check').fill('/mnt/another');
    await expect(rustic).toBeChecked();

    // So has a job that watches a restic repository, and only that.
    const made = await page.request.post('/api/v1/jobs', {
      data: {
        name: `Watch ${width}`,
        kind: 'backup.watch',
        schedule: '',
        enabled: false,
        spec: { tool: 'restic', repo: `/mnt/program-repo-${width}`, maxAgeHours: 26 },
      },
    });
    expect(made.ok()).toBe(true);
    const watch = await made.json();
    await page.reload();
    const row = page.locator(`li[data-job="${watch.id}"]`);
    await row.locator('.row-toggle').click();
    const watchProgram = row.locator('dl.kv dt', { hasText: /^Program$/ }).locator('xpath=following-sibling::dd[1]');
    await expect(watchProgram).toHaveText('restic');
    await row.locator('summary', { hasText: 'More' }).click();
    await row.getByRole('button', { name: 'Edit', exact: true }).click();
    const watchPanel = row.getByRole('region', { name: `Edit Watch ${width}` });
    await watchPanel.getByRole('radio', { name: 'Rustic', exact: true }).check();
    await noOverflow(page, width, 'edit a monitoring job');
    await watchPanel.getByRole('button', { name: 'Save changes' }).click();
    await expect(watchPanel).toHaveCount(0);
    await expect(watchProgram).toHaveText('Rustic');
    await page.request.delete(`/api/v1/jobs/${watch.id}`);

    await page.request.delete(`/api/v1/jobs/${id}`);
    expect(errors).toEqual([]);
  });
}

for (const width of [390, 1366]) {
  test(`a job with many folders has a short line and lists them when opened at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    const others = [
      '/mnt/user/pc_backup/laptop',
      '/mnt/user/pc_backup/desktop',
      '/mnt/user/backups/desktop',
      '/mnt/user/backups/ab_20260102_030405',
      '/etc',
      '/root/notes.git',
      '/usr/local/sbin',
      '/var/lib/a-folder-with-a-very-long-name-that-has-no-place-to-break-on-a-phone-screen',
      '/opt/one',
      '/opt/two',
    ];
    const repo = 's3:https://s3.us-east-005.backblazeb2.com/example-backup/homelab';
    const made = await page.request.post('/api/v1/jobs', {
      data: {
        name: `Offsite ${width}`,
        kind: 'backup.restic',
        schedule: '',
        enabled: false,
        spec: { repo, engine: 'rustic', paths: ['/srv/documents', '/srv/media', ...others], exclude: ['*.tmp', '*.bak'] },
      },
    });
    expect(made.ok()).toBe(true);
    const job = await made.json();

    await page.goto('/#/protection');
    const row = page.locator(`li[data-job="${job.id}"]`);
    await expect(row.locator('.job-what > .small')).toHaveText('Backs up documents, media, /mnt/user/pc_backup/laptop and 9 more to Backblaze B2');
    await noOverflow(page, width, 'the closed row');
    await row.locator('.row-toggle').click();
    const facts = row.locator('dl.kv');
    // The size is read after the row opens, and adds its line.
    await expect(facts.locator('dt')).toHaveText(['Folders', 'Repository', 'Measured', 'Program', 'Excluded', 'Type', 'ID', 'Schedule']);
    await expect(facts.locator('dd').nth(0).locator('div')).toHaveText(['documents', 'media', ...others]);
    await expect(facts.locator('dd').nth(1)).toHaveText(repo);
    await expect(facts.locator('dd').nth(2)).toHaveText('never');
    await expect(facts.locator('dd').nth(3)).toHaveText('Rustic');
    await expect(facts.locator('dd').nth(4)).toHaveText('2 patterns');
    await noOverflow(page, width, 'the opened row');
    // Nothing is cut off or scrolls inside the row either.
    expect(await row.evaluate((el) => [el, ...el.querySelectorAll('.row-detail, dl, dd')].every((e) => e.scrollWidth <= e.clientWidth))).toBe(true);

    await page.request.delete(`/api/v1/jobs/${job.id}`);
  });
}

for (const width of [390]) {
  test(`marking a share as needing no backup takes it off the notice at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    const name = `scratch${width}`;
    const path = `/mnt/tank/${name}`;
    expect((await page.request.post('/api/v1/folders', { data: { path } })).ok()).toBe(true);
    const made = await page.request.post('/api/v1/shares', {
      data: {
        name,
        path,
        comment: '',
        smb: { enabled: true, browseable: true, access: 'public', recycleBin: false, timeMachine: false, windowsAcls: false, audit: false },
        nfs: { enabled: false },
      },
    });
    expect(made.ok()).toBe(true);

    const before = await notBackedUpText(page);
    expect(before).not.toBeNull();
    await page.goto('/#/shares');
    await page.getByRole('button', { name: /^Notifications/ }).click();
    const notices = page.getByRole('dialog', { name: 'Notifications' });
    await expect(notices).toContainText(before);
    await page.keyboard.press('Escape');

    await page.getByRole('button', { name: `Actions for ${name}`, exact: true }).click();
    await page.getByRole('menuitem', { name: 'No backup needed', exact: true }).click();
    await expect(page.locator('.toast').last()).toContainText(`"${name}" needs no backup.`);
    const after = await notBackedUpText(page);
    expect(after).not.toBe(before);
    await page.getByRole('button', { name: /^Notifications/ }).click();
    await expect(notices).not.toContainText(before);
    if (after) await expect(notices).toContainText(after);
    await expect(notices).not.toContainText(name);
    await page.keyboard.press('Escape');

    // The editor shows the mark, and the menu turns it back.
    await page.getByRole('button', { name: `Actions for ${name}`, exact: true }).click();
    await page.getByRole('menuitem', { name: 'Edit', exact: true }).click();
    await page.locator('form details.section summary', { hasText: 'No backup needed' }).click();
    await expect(page.getByRole('checkbox', { name: 'No backup needed' })).toBeChecked();
    await noOverflow(page, width, 'share editor with the mark');
    await page.getByRole('button', { name: 'Cancel', exact: true }).click();
    await page.getByRole('button', { name: `Actions for ${name}`, exact: true }).click();
    await page.getByRole('menuitem', { name: 'Needs a backup', exact: true }).click();
    await expect(page.locator('.toast').last()).toContainText(`"${name}" needs a backup.`);
    expect(await notBackedUpText(page)).toBe(before);
  });
}
