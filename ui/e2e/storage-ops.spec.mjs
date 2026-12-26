import { test, expect } from './test.mjs';

// A scrub started from the Storage page runs on the server: the dialog
// follows it, the page lists it with its progress, and it can be stopped.
for (const width of [390, 1366]) {
  test(`a storage operation shows its progress at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    await page.setViewportSize({ width, height: 850 });
    await page.goto('/');
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
    await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
    await expect(page.locator('main h1')).toContainText('Storage');

    const tank = page.locator('li[data-pool="tank"]');
    await tank.getByRole('button', { name: /^Actions for/ }).click();
    await page.getByRole('menuitem', { name: /^Scrub/ }).click();
    const dialog = page.getByRole('dialog');
    await dialog.getByRole('button', { name: 'Go ahead' }).click();
    await expect(page.getByRole('heading', { name: 'Working on it' })).toBeVisible();
    await expect(page.getByRole('progressbar').first()).toBeVisible();
    // The dialog itself follows the operation's progress.
    await expect(page.getByRole('dialog').getByText(/% done/)).toBeVisible({ timeout: 10000 });
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);

    await page.getByRole('button', { name: 'Close', exact: true }).click();
    // Near the top while it runs: its progress, Stop in its menu, the log when opened.
    const ops = page.getByRole('region', { name: 'Running now' });
    const running = ops.locator('.op-row').first();
    await expect(running.getByRole('progressbar')).toBeVisible();
    await expect(running.locator('pre')).toHaveCount(0);
    await running.getByRole('button', { name: /^Details of/ }).click();
    await expect(running.locator('pre')).toBeVisible();
    await expect(tank).toContainText(/Scrub: .*% done/);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);

    await running.getByRole('button', { name: /^Actions for/ }).click();
    await page.getByRole('menuitem', { name: /^Stop/ }).click();
    // Nothing runs, so the list is out of the way: folded at the bottom.
    await expect(ops).toHaveCount(0);
    const recent = page.locator('details.recent');
    await expect(recent.locator('.op-row').first()).toBeHidden();
    await recent.getByText('Recent storage tasks').click();
    await expect(recent.locator('.op-row').first()).toContainText('Stopped');
    await expect(tank).not.toContainText(/Scrub: .*% done/);
    expect(errors).toEqual([]);
  });
}

for (const [width, failed] of [[360, ['d2']], [1366, ['d2']], [360, ['d2', 'd3']]]) {
  test(`SnapRAID pairs only explicitly chosen replacements for ${failed.length} failed at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    let swapped = false;
    await page.route('**/api/v1/storage', async route => {
      const response = await route.fetch();
      const report = await response.json();
      if (swapped) report.disks.find(d => d.path === '/dev/sdd').serial = 'DIFFERENT-DISK';
      const pool = report.pools.find(p => p.kind === 'snapraid');
      pool.state = 'degraded';
      pool.canSync = false;
      pool.members = ['parity', '2-parity', 'd1', 'd2', 'd3'].map(name => ({
        name, path: name === 'd1' ? '/mnt/disk1' : '/mnt/' + name, state: failed.includes(name) ? 'faulted' : 'online',
      }));
      await route.fulfill({ response, json: report });
    });
    await page.route('**/api/v1/storage/plan', route => route.fulfill({ status: 400, json: { detail: 'Preview only' } }));
    await page.goto('/');
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
    await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
    const card = page.locator('li[data-pool="snapraid"]');
    await expect(card.locator('.badge.state')).toHaveText('Needs a look');
    // A degraded array shows one button in its row: Replace disk.
    const main = card.locator('.row-end > .btn.primary');
    await expect(main).toHaveText('Replace disk');
    await main.click();
    const form = page.locator('form', { hasText: 'Replace a disk in snapraid' });
    await expect(form).toBeVisible();
    const preview = form.getByRole('button', { name: 'Continue', exact: true });
    await expect(preview).toBeDisabled();
    const two = failed.length === 2;
    const oldGroup = i => form.getByRole('radiogroup', { name: two ? `Old disk ${i + 1}` : 'Old disk', exact: true });
    const newGroup = i => form.getByRole('radiogroup', { name: two ? `New disk ${i + 1}` : 'New disk', exact: true });
    const pick = (group, value) => group.locator(`input[type="radio"][value="${value}"]`);
    const row = (group, value) => group.locator('label').filter({ has: page.locator(`input[value="${value}"]`) });
    // An old disk that is there shows the disk it is mounted from.
    await expect(row(oldGroup(0), 'd1')).toContainText('WD Red Plus 4TB');
    await expect(row(oldGroup(0), 'd1')).toContainText('VDG201');
    const devices = ['/dev/sdd', '/dev/sdc'].slice(0, failed.length);
    for (const [i, name] of failed.entries()) {
      await expect(pick(oldGroup(i), name)).toBeChecked();
      await expect(newGroup(i).locator('input:checked')).toHaveCount(0);
      await pick(newGroup(i), devices[i]).check();
    }
    if (two) {
      // Which new disk replaces which old one, in each pair's name.
      await expect(form.locator('[data-pair="1"] legend')).toHaveText(/^1\s*d2\s*→\s*replaced by\s*Seagate IronWolf 8TB \(sdd\)$/);
      await expect(form.locator('[data-pair="2"] legend')).toHaveText(/^2\s*d3\s*→\s*replaced by\s*Seagate IronWolf 8TB \(sdc\)$/);
      // A disk the other pair has can't be picked, and says why.
      await expect(pick(newGroup(1), '/dev/sdd')).toBeDisabled();
      await expect(row(newGroup(1), '/dev/sdd')).toContainText('Replaces d2');
      await expect(pick(oldGroup(1), 'd2')).toBeDisabled();
    } else {
      // Two at once never picks an online old disk or any new disk.
      await form.getByRole('radio', { name: 'Two disks at once' }).check();
      const group = (what, n) => form.getByRole('radiogroup', { name: `${what} disk ${n}`, exact: true });
      await expect(pick(group('Old', 1), 'd2')).toBeChecked();
      await expect(pick(group('New', 1), devices[0])).toBeChecked();
      await expect(group('Old', 2).locator('input:checked')).toHaveCount(0);
      await expect(group('New', 2).locator('input:checked')).toHaveCount(0);
      await expect(preview).toBeDisabled();
      await expect(pick(group('New', 2), devices[0])).toBeDisabled();
      await expect(row(group('New', 2), devices[0])).toContainText('Replaces d2');
      await pick(group('Old', 2), 'd3').check();
      await pick(group('New', 2), '/dev/sdc').check();
      await expect(form.locator('[data-pair="2"] legend')).toHaveText(/^2\s*d3\s*→\s*replaced by\s*Seagate IronWolf 8TB \(sdc\)$/);
      await expect(preview).toBeEnabled();
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
      // Another old disk drops the new disk picked for the one before, and only that one.
      await pick(group('Old', 1), 'd1').check();
      await expect(group('New', 1).locator('input:checked')).toHaveCount(0);
      await expect(pick(group('New', 2), '/dev/sdc')).toBeChecked();
      await form.getByRole('radio', { name: 'One disk' }).check();
      await expect(form.getByRole('radiogroup', { name: 'Old disk 2', exact: true })).toHaveCount(0);
      await pick(oldGroup(0), 'd2').check();
      await expect(newGroup(0).locator('input:checked')).toHaveCount(0);
      await pick(newGroup(0), devices[0]).check();
    }
    await expect(preview).toBeEnabled();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    swapped = true;
    await page.getByRole('button', { name: 'More', exact: true }).click();
    await page.getByRole('menuitem', { name: /^Rescan/ }).click();
    await expect(newGroup(0).locator('input:checked')).toHaveCount(0);
    await expect(preview).toBeDisabled();
    await pick(newGroup(0), devices[0]).check();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    const request = page.waitForRequest('**/api/v1/storage/plan');
    await preview.click();
    const body = (await request).postDataJSON();
    expect(body.devices).toEqual(devices);
    expect(body.targetMembers ?? [body.targetMember]).toEqual(failed);
  });
}

test('the disks are read again when an operation ends while they still load', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  await page.goto('/');
  if (await page.getByLabel('Password', { exact: true }).count()) {
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  }
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();

  let ended = false;
  await page.route('**/api/v1/storage/operations', (route) => {
    const status = ended ? 'ok' : 'running';
    return route.fulfill({
      contentType: 'application/json',
      body: JSON.stringify({
        operations: [{ id: 'op_9', action: 'scrub_pool', kind: 'zfs', pool: 'tank', summary: 'Scrub tank', stepCount: 1, startedAt: '2026-12-14T02:00:00Z', status }],
      }),
    });
  });
  let reads = 0;
  await page.route('**/api/v1/storage', async (route) => {
    reads += 1;
    const response = await route.fetch();
    if (reads === 1) {
      ended = true;
      // Until the page has seen the end.
      await page.waitForResponse(async (r) => r.url().endsWith('/api/v1/storage/operations') && (await r.text()).includes('"ok"'));
    }
    await route.fulfill({ response });
  });
  await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
  await expect.poll(() => reads, { timeout: 5000 }).toBeGreaterThan(1);
});
