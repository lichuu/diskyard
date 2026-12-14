import { test, expect } from '@playwright/test';

// The Disks & Pools and Remote mounts tabs: one card per pool, disk and
// remote mount, one main button each, the rest in More. Create pool is a
// step dialog: the goal first, then the kind, then only that kind's fields.

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

async function openStorage(page, width) {
  if (width < 600) await page.getByRole('button', { name: 'Menu', exact: true }).click();
  await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
  await expect(page.locator('main h1')).toContainText('Storage');
}

async function noOverflow(page, width, what) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth), what).toBeLessThanOrEqual(width);
}

// The card's More menu entries, by accessible name.
async function menuEntries(card) {
  return card.locator('.menu .menu-item').evaluateAll((els) => els.map((e) => e.getAttribute('aria-label')));
}

const hidden = (card, name) => card.getByRole('button', { name, exact: true, includeHidden: true });

for (const width of [390, 1366]) {
  test(`pools and disks are cards with one main button at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (e) => errors.push(e.message));
    const plans = [];
    await page.route('**/api/v1/storage/plan', async (route) => {
      plans.push(route.request().postDataJSON());
      await route.fulfill({ status: 400, json: { detail: 'Preview only' } });
    });
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    await openStorage(page, width);

    // Pools: state pill, how full, its disks, one main button.
    const tank = page.locator('li[data-pool="tank"]');
    await expect(tank.locator('.badge.state')).toHaveText('Healthy');
    await expect(tank).toContainText('of 7.3 TiB used');
    await expect(tank.getByRole('meter')).toBeVisible();
    await expect(tank.locator('.chips li')).toHaveText(['sda', 'sdb']);
    await expect(tank.locator('.card-acts > .btn')).toHaveText(['Scrub']);
    expect(await menuEntries(tank)).toEqual(['Add disk', 'Attach disk', 'Replace disk', 'Export', 'Destroy']);
    await expect(tank.locator('.menu-item.danger')).toHaveAttribute('aria-label', 'Destroy');
    await expect(hidden(tank, 'Destroy')).toBeHidden();
    await tank.locator('summary').click();
    await expect(tank.getByRole('button', { name: 'Destroy', exact: true })).toBeVisible();
    await noOverflow(page, width, 'tank menu open');
    await tank.getByRole('button', { name: 'Export', exact: true }).click();
    await expect.poll(() => plans.length).toBe(1);
    expect(plans[0]).toMatchObject({ action: 'export_pool', kind: 'zfs', pool: 'tank' });

    const snap = page.locator('li[data-pool="snapraid"]');
    await expect(snap.locator('.card-acts > .btn')).toHaveText(['Sync']);
    expect(await menuEntries(snap)).toEqual(['Scrub', 'Repair', 'Add disk', 'Replace disk']);
    await expect(hidden(snap, 'Destroy')).toHaveCount(0);

    const merged = page.locator('li[data-pool="storage"]');
    await expect(merged.locator('.card-acts > .btn')).toHaveText(['Add disk']);
    expect(await menuEntries(merged)).toEqual(['Remove a folder', 'Remove pool']);
    await expect(merged.locator('.menu-item.danger')).toHaveCount(0);

    // Problems: one banner naming the disk, pointing at its card.
    const banner = page.getByRole('alert', { name: 'Problems' });
    await expect(banner).toContainText('Disk sdb (WD Red Plus 8TB) is wearing out.');
    await expect(banner).not.toContainText('reallocated');
    await banner.getByRole('button', { name: 'Show disk sdb' }).click();
    const sdb = page.locator('li[data-disk="sdb"]');
    await expect(sdb).toBeFocused();
    await expect(sdb.locator('.badge.state')).toHaveText('Wearing out');
    await expect(sdb).toContainText('Pool tank');
    // Device details wait behind a reveal.
    await expect(sdb.getByText('8 reallocated sectors', { exact: false })).toBeHidden();
    await sdb.getByText('Details', { exact: true }).click();
    await expect(sdb.getByText('8 reallocated sectors', { exact: false })).toBeVisible();

    // The system disk offers nothing.
    const os = page.locator('li[data-disk="nvme0n1"]');
    await expect(os).toContainText('System disk');
    await expect(os.getByRole('button', { includeHidden: true })).toHaveCount(0);
    await expect(os.locator('.card-acts')).toHaveCount(0);

    // An unused disk: Use in a pool, Wipe in More (red).
    const sdc = page.locator('li[data-disk="sdc"]');
    await expect(sdc.locator('.card-acts > .btn')).toHaveText(['Use in a pool']);
    expect(await menuEntries(sdc)).toEqual(['Wipe']);
    await expect(sdc.locator('.menu-item.danger')).toHaveCount(1);
    await sdc.locator('summary', { hasText: 'More' }).click();
    await sdc.getByRole('button', { name: 'Wipe', exact: true }).click();
    await expect.poll(() => plans.length).toBe(2);
    expect(plans[1]).toEqual({ action: 'wipe_disk', kind: 'disk', devices: ['/dev/sdc'] });

    // Create pool is a step dialog: the question first, Escape closes it.
    await page.getByRole('button', { name: 'Create pool', exact: true }).click();
    const form = page.getByRole('dialog', { name: 'Create pool' });
    await expect(form.getByRole('img', { name: 'Step 1 of 3' })).toBeVisible();
    await expect(form.getByRole('heading', { name: 'What matters most?' })).toBeVisible();
    await expect(form.getByRole('button', { name: 'Back', exact: true })).toHaveCount(0);
    await expect(form.getByRole('button', { name: /^Keep my files safe/ })).toBeVisible();
    await expect(form.getByRole('button', { name: /^Use every bit of space/ })).toBeVisible();
    await expect(form.getByRole('button', { name: /^Join folders I already have/ })).toBeVisible();
    await noOverflow(page, width, 'create pool, step 1');
    // Nothing picked yet, so Escape just closes it.
    await page.keyboard.press('Escape');
    await expect(form).toHaveCount(0);

    // Use in a pool opens the flow with that disk ticked.
    await sdc.getByRole('button', { name: 'Use in a pool', exact: true }).click();
    await expect(form).toBeVisible();
    await form.getByRole('button', { name: /^Keep my files safe/ }).click();
    await expect(form.getByRole('img', { name: 'Step 2 of 3' })).toBeVisible();
    await expect(form.getByRole('heading', { name: 'Keep my files safe if a disk fails' })).toBeVisible();
    // The kinds for that goal, the usual one first.
    await expect(form.locator('.ways .pick-name')).toHaveText(['ZFS', 'Btrfs', 'Linux RAID', 'SnapRAID']);
    await noOverflow(page, width, 'create pool, step 2');
    await form.getByRole('button', { name: /^ZFS/ }).click();
    await expect(form.getByRole('img', { name: 'Step 3 of 3' })).toBeVisible();
    await expect(form.getByRole('heading', { name: 'ZFS', exact: true })).toBeVisible();
    await expect(form.getByRole('radio', { name: /^Mirror/ })).toBeChecked();
    await expect(form.getByRole('checkbox', { name: /sdc/ })).toBeChecked();
    const go = form.getByRole('button', { name: 'Continue', exact: true });
    await expect(go).toBeDisabled();
    await form.getByRole('checkbox', { name: /sdd/ }).check();
    await expect(go).toBeEnabled();
    await expect(form.getByText('Show it at')).toBeHidden();
    await noOverflow(page, width, 'create pool, step 3');
    await go.click();
    await expect.poll(() => plans.length).toBe(3);
    expect(plans[2]).toMatchObject({ action: 'create_pool', kind: 'zfs', pool: 'archive', layout: 'mirror', devices: ['/dev/sdc', '/dev/sdd'] });

    // Back keeps what was typed; another kind changes the protection choices.
    await form.getByRole('textbox', { name: 'Name', exact: true }).fill(`safe-${width}`);
    await form.getByRole('button', { name: 'Back', exact: true }).click();
    await expect(form.getByRole('img', { name: 'Step 2 of 3' })).toBeVisible();
    await form.getByRole('button', { name: /^SnapRAID/ }).click();
    await expect(form.getByRole('img', { name: 'Step 3 of 3' })).toBeVisible();
    await expect(form.getByRole('textbox', { name: 'Name', exact: true })).toHaveValue(`safe-${width}`);
    await expect(form.getByRole('radio', { name: /^Mirror/ })).toHaveCount(0);
    await expect(form).toContainText('Parity disks');
    await form.getByText('More options').click();
    await expect(form.getByRole('radio', { name: /^ext4/ })).toBeChecked();
    await noOverflow(page, width, 'snapraid form');

    // A goal with one kind skips the kind step; its fields are there at once.
    await page.keyboard.press('Escape');
    const discard = page.getByRole('alertdialog');
    await expect(discard).toContainText('Discard unsaved changes?');
    await discard.getByRole('button', { name: 'Discard Changes' }).click();
    await expect(form).toHaveCount(0);
    await page.getByRole('button', { name: 'Create pool', exact: true }).click();
    await form.getByRole('button', { name: /^Join folders I already have/ }).click();
    await expect(form.getByRole('img', { name: 'Step 3 of 3' })).toBeVisible();
    await expect(form.getByRole('heading', { name: 'Join folders', exact: true })).toBeVisible();
    await expect(form.getByText('Folders to join')).toBeVisible();
    await noOverflow(page, width, 'mergerfs step');
    await page.keyboard.press('Escape');
    await expect(form).toHaveCount(0);
    await page.getByRole('button', { name: 'Create pool', exact: true }).click();
    await form.getByRole('button', { name: /^Use every bit of space/ }).click();
    await expect(form.getByRole('heading', { name: 'LVM', exact: true })).toBeVisible();
    await expect(form.getByRole('radio', { name: /^One after another/ })).toHaveCount(0);
    await page.keyboard.press('Escape');
    await expect(form).toHaveCount(0);
    expect(errors).toEqual([]);
  });

  test(`remote mounts are cards at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    let mounts = [];
    const posts = [];
    await page.route('**/api/v1/remotes', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON();
        posts.push(body);
        mounts = [{ ...body.mount, id: 'rm1', mounted: false, status: 'mount failed: host unreachable' }];
        return route.fulfill({ json: mounts[0] });
      }
      return route.fulfill({ json: { mounts } });
    });
    const deletes = [];
    await page.route('**/api/v1/remotes/*', async (route) => {
      deletes.push(route.request().url().split('/').pop());
      mounts = [];
      await route.fulfill({ status: 204, body: '' });
    });
    await signIn(page);
    await openStorage(page, width);
    await page.getByRole('tab', { name: /^Remote mounts/ }).click();
    const empty = page.locator('.card.empty', { hasText: 'No remote mounts yet' });
    await expect(empty).toBeVisible();
    await empty.getByRole('button', { name: 'Add remote mount' }).click();

    const form = page.locator('form', { hasText: 'Add a remote mount' });
    await expect(form.getByRole('radio', { name: /^NFS/ })).toBeChecked();
    await expect(form.getByLabel('Password')).toHaveCount(0);
    await form.getByRole('radio', { name: /^SMB/ }).check();
    await form.getByRole('textbox', { name: 'From' }).fill('//192.0.2.50/archive');
    await form.getByRole('textbox', { name: 'Show it at' }).fill('/mnt/nas2');
    await form.getByLabel('Name', { exact: true }).fill('nas2');
    await form.getByLabel('User name (optional)').fill('guest');
    await form.getByLabel('Password').fill('not-a-real-password');
    await noOverflow(page, width, 'remote mount form');
    await form.getByRole('button', { name: 'Connect', exact: true }).click();
    await expect.poll(() => posts.length).toBe(1);
    expect(posts[0]).toMatchObject({
      mount: { name: 'nas2', protocol: 'smb', source: '//192.0.2.50/archive', mountpoint: '/mnt/nas2', username: 'guest' },
      password: 'not-a-real-password',
    });

    const card = page.locator('li[data-mount="nas2"]');
    await expect(card.locator('.badge.state')).toHaveText('Not connected');
    await expect(card).toContainText('host unreachable');
    await expect(card.locator('.card-acts > .btn')).toHaveText(['Remove']);
    await noOverflow(page, width, 'remote mount card');
    await card.getByRole('button', { name: 'Remove', exact: true }).click();
    const dialog = page.getByRole('alertdialog');
    await expect(dialog).toContainText('Files on the other machine stay.');
    await dialog.getByRole('button', { name: 'Remove', exact: true }).click();
    await expect.poll(() => deletes).toEqual(['rm1']);
    await expect(page.locator('.card.empty', { hasText: 'No remote mounts yet' })).toBeVisible();
  });
}
