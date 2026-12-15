import { test, expect } from '@playwright/test';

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

for (const width of [390, 1366]) {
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
