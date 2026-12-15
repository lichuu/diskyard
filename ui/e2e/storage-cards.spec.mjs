import { test, expect } from '@playwright/test';

// The Disks & Pools and Remote mounts tabs: one row per pool, disk and
// remote mount, details when a row is opened, what can be done in its "…"
// menu. Create pool is a step dialog: the goal first, then the kind, then
// only that kind's fields.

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

// Opens the row's "…" menu and lists its entries; the menu stays open.
async function menuEntries(page, row) {
  await row.getByRole('button', { name: /^Actions for/ }).click();
  const menu = page.getByRole('menu');
  await expect(menu).toBeVisible();
  return menu.locator('.menu-label').allTextContents();
}

async function closeMenu(page) {
  await page.keyboard.press('Escape');
  await expect(page.getByRole('menu')).toHaveCount(0);
}

const item = (page, name) => page.getByRole('menuitem', { name: new RegExp(`^${name}`) });

for (const width of [390, 1366]) {
  test(`pools and disks are rows with one menu each at ${width}px`, async ({ page }) => {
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

    // One primary button in the header; the rest under More.
    await expect(page.locator('.head .btn.primary')).toHaveText(['Create pool']);
    await page.getByRole('button', { name: 'More', exact: true }).click();
    await expect(page.getByRole('menu').locator('.menu-label')).toHaveText(['Rescan', 'Import ZFS pool']);
    await closeMenu(page);

    // Pools: a healthy pool is quiet; how full it is; its disks when opened.
    const tank = page.locator('li[data-pool="tank"]');
    await expect(tank.locator('.badge')).toHaveCount(0);
    await expect(tank).toContainText('Mirror of 2 disks');
    await expect(tank).toContainText('of 7.3 TiB');
    await expect(tank.getByRole('meter')).toBeVisible();
    await expect(tank.locator('.row-end > .btn')).toHaveCount(0);
    await expect(tank.getByText('WD Red Plus 8TB (sda)')).toHaveCount(0);
    await tank.getByRole('button', { name: 'Details of tank' }).click();
    await expect(tank.getByRole('button', { name: 'Details of tank' })).toHaveAttribute('aria-expanded', 'true');
    await expect(tank.locator('.members li')).toHaveText(['WD Red Plus 8TB (sda)', 'WD Red Plus 8TB (sdb)']);
    await expect(tank).toContainText('/mnt/tank');
    expect(await menuEntries(page, tank)).toEqual(['Scrub', 'Add disk', 'Attach disk', 'Replace disk', 'Export', 'Destroy']);
    // Destroy is last, red, after a line.
    await expect(page.getByRole('menu').locator('.menu-item.danger .menu-label')).toHaveText(['Destroy']);
    await expect(page.getByRole('menu').getByRole('separator')).toHaveCount(1);
    await noOverflow(page, width, 'tank menu open');
    await item(page, 'Export').click();
    await expect.poll(() => plans.length).toBe(1);
    expect(plans[0]).toMatchObject({ action: 'export_pool', kind: 'zfs', pool: 'tank' });

    const snap = page.locator('li[data-pool="snapraid"]');
    await expect(snap).toContainText('Protects 2 disks with 1 parity disk');
    expect(await menuEntries(page, snap)).toEqual(['Sync', 'Scrub', 'Repair', 'Add disk', 'Replace disk']);
    await closeMenu(page);
    // The menu works from the keyboard: open it, move down, pick.
    await snap.getByRole('button', { name: /^Actions for/ }).focus();
    await page.keyboard.press('Enter');
    await expect(item(page, 'Sync')).toBeFocused();
    await page.keyboard.press('ArrowDown');
    await expect(item(page, 'Scrub')).toBeFocused();
    await page.keyboard.press('Enter');
    await expect.poll(() => plans.length).toBe(2);
    expect(plans[1]).toMatchObject({ action: 'scrub_pool', kind: 'snapraid', pool: 'snapraid' });

    const merged = page.locator('li[data-pool="storage"]');
    await expect(merged).toContainText('Joins disk1 and disk2');
    expect(await menuEntries(page, merged)).toEqual(['Add disk', 'Remove a folder', 'Remove pool']);
    await expect(page.getByRole('menu').locator('.menu-item.danger')).toHaveCount(0);
    await closeMenu(page);

    // Disks say what they are for in plain words, files first, the system disk last.
    await expect(page.locator('.group-h')).toHaveText(['Your files', 'Parity', 'Not in use', 'System']);
    await expect(page.locator('li[data-disk="sde"]')).toContainText('disk1, part of storage, protected by parity');
    await expect(page.locator('li[data-disk="sdg"]')).toContainText('Parity');

    // Problems: one banner naming the disk, pointing at its row.
    const banner = page.getByRole('alert', { name: 'Problems' });
    await expect(banner).toContainText('Disk sdb (WD Red Plus 8TB) is wearing out.');
    await expect(banner).not.toContainText('reallocated');
    const sdb = page.locator('li[data-disk="sdb"]');
    await expect(sdb.getByText('8 reallocated sectors', { exact: false })).toHaveCount(0);
    await banner.getByRole('button', { name: 'Show disk sdb' }).click();
    await expect(sdb).toBeFocused();
    await expect(sdb.locator('.badge.state')).toHaveText('Wearing out');
    await expect(sdb).toContainText('Part of tank');
    // Showing it opens it: the SMART details are there.
    await expect(sdb.getByText('8 reallocated sectors', { exact: false })).toBeVisible();
    await expect(sdb).toContainText('VDG102');
    await sdb.getByRole('button', { name: /^Details of/ }).click();
    await expect(sdb.getByText('8 reallocated sectors', { exact: false })).toHaveCount(0);

    // A healthy disk is quiet: no badge.
    await expect(page.locator('li[data-disk="sda"] .badge')).toHaveCount(0);

    // The system disk offers nothing but its details.
    const os = page.locator('li[data-disk="nvme0n1"]');
    await expect(os).toContainText('System disk');
    await expect(os.getByRole('button')).toHaveText(['']);
    await expect(os.getByRole('button', { name: /^Actions for/ })).toHaveCount(0);

    // An unused disk: no button in the row, Use in a pool and Wipe (red) in its menu.
    const sdc = page.locator('li[data-disk="sdc"]');
    await expect(sdc).toContainText('Empty');
    await expect(sdc.locator('.row-end > .btn')).toHaveCount(0);
    expect(await menuEntries(page, sdc)).toEqual(['Use in a pool', 'Wipe']);
    await expect(page.getByRole('menu').locator('.menu-item.danger .menu-label')).toHaveText(['Wipe']);
    await item(page, 'Wipe').click();
    await expect.poll(() => plans.length).toBe(3);
    expect(plans[2]).toEqual({ action: 'wipe_disk', kind: 'disk', devices: ['/dev/sdc'] });
    await noOverflow(page, width, 'rows');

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
    await sdc.getByRole('button', { name: /^Actions for/ }).click();
    await item(page, 'Use in a pool').click();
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
    await expect.poll(() => plans.length).toBe(4);
    expect(plans[3]).toMatchObject({ action: 'create_pool', kind: 'zfs', pool: 'archive', layout: 'mirror', devices: ['/dev/sdc', '/dev/sdd'] });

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

  test(`remote mounts are rows at ${width}px`, async ({ page }) => {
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
    const empty = page.locator('.empty', { hasText: 'No remote mounts yet' });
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
    await expect(card).toContainText('//192.0.2.50/archive');
    await expect(card).not.toContainText('host unreachable');
    await card.getByRole('button', { name: 'Details of nas2' }).click();
    await expect(card).toContainText('host unreachable');
    await expect(card.locator('.row-end > .btn')).toHaveCount(0);
    await noOverflow(page, width, 'remote mount row');
    expect(await menuEntries(page, card)).toEqual(['Remove']);
    await item(page, 'Remove').click();
    const dialog = page.getByRole('alertdialog');
    await expect(dialog).toContainText('Files on the other machine stay.');
    await dialog.getByRole('button', { name: 'Remove', exact: true }).click();
    await expect.poll(() => deletes).toEqual(['rm1']);
    await expect(page.locator('.empty', { hasText: 'No remote mounts yet' })).toBeVisible();
  });
}
