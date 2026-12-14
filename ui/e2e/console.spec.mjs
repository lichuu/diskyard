import { test, expect } from '@playwright/test';

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

async function visit(page, name) {
  await page.getByRole('button', { name, exact: true }).click();
  await expect(page.locator('main h1')).toContainText(name);
}

for (const width of [375, 1440]) {
  test(`console navigation and sign-out at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    page.on('response', r => {
      if (r.status() >= 400) errors.push(`${r.status()} ${r.url()}`);
    });
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    for (const name of ['Shares', 'Storage', 'Protection', 'System', 'Overview']) {
      await visit(page, name);
      for (const tab of await page.locator('main button.subtab').all()) {
        await tab.click();
        await expect(tab).toHaveClass(/active/);
        await expect(page.locator('main')).toBeVisible();
        expect(await page.evaluate(() => document.documentElement.scrollWidth), name).toBeLessThanOrEqual(width);
      }
    }
    if (width === 375) await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await page.getByText('Sign out', { exact: true }).filter({ visible: true }).click();
    await expect(page.getByRole('button', { name: 'Sign In', exact: true })).toBeVisible();
    await page.reload();
    await expect(page.getByRole('button', { name: 'Sign In', exact: true })).toBeVisible();
    expect(errors).toEqual([]);
  });
}

test('switching to a viewer clears admin actions', async ({ page }) => {
  await signIn(page);
  const viewer = { name: 'audit_user', password: 'local-test-only', role: 'viewer' };
  await visit(page, 'System');
  await page.getByRole('button', { name: 'Access', exact: true }).click();
  const form = page.locator('form').filter({ hasText: 'New Local Account' });
  await form.getByLabel('Account Name').fill(viewer.name);
  await expect(form.getByRole('combobox')).toHaveValue(viewer.role);
  await form.getByLabel(/^Password/).fill(viewer.password);
  await form.getByLabel('Confirm Password').fill(viewer.password);
  await form.getByRole('button', { name: 'Create Account' }).click();
  await expect(page.getByRole('row').filter({ hasText: viewer.name })).toBeVisible();
  await visit(page, 'Shares');
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  await page.getByLabel('Account Name').fill(viewer.name);
  await page.getByLabel('Password', { exact: true }).fill(viewer.password);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
  await page.keyboard.press('Control+k');
  const palette = page.getByRole('dialog');
  await expect(palette).toBeVisible();
  await expect(palette).not.toContainText('New Share');
  await page.keyboard.press('Escape');
  await visit(page, 'System');
  await expect(page.getByRole('heading', { name: 'My Password' })).toBeVisible();
  await expect(page.getByRole('button', { name: /Create Account|API Keys/ })).toHaveCount(0);
  const replacement = 'updated-local-password';
  await page.getByLabel('Current Password').fill(viewer.password);
  await page.getByLabel(/^New Password/).fill(replacement);
  await page.getByLabel('Confirm New Password').fill(replacement);
  await page.getByRole('button', { name: 'Change My Password' }).click();
  await expect(page.getByText(/Your password was updated/)).toBeVisible();
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  await page.getByLabel('Account Name').fill(viewer.name);
  await page.getByLabel('Password', { exact: true }).fill(replacement);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await visit(page, 'Shares');
  await expect(page.getByText('media', { exact: true }).first()).toBeVisible();
  await expect(page.getByRole('button', { name: /new share/i })).toHaveCount(0);
});

const hash = page => page.evaluate(() => window.location.hash);

async function noOverflow(page, width, what) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth), what).toBeLessThanOrEqual(width);
}

for (const width of [375, 1440]) {
  test(`the address keeps the page and tab at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    expect(await hash(page)).toBe('#/overview');
    await visit(page, 'Shares');
    await page.getByRole('button', { name: /^Share users/ }).click();
    expect(await hash(page)).toBe('#/shares/users');
    await visit(page, 'Storage');
    expect(await hash(page)).toBe('#/storage');

    await page.goBack();
    await expect(page.locator('main h1')).toContainText('Shares');
    await expect(page.getByRole('button', { name: /^Share users/ })).toHaveClass(/active/);
    await page.goBack();
    await expect(page.getByRole('button', { name: /^Shares \(/ })).toHaveClass(/active/);
    await page.goForward();
    await page.goForward();
    await expect(page.locator('main h1')).toContainText('Storage');

    await page.goto('/#/protection/snapshots');
    await expect(page.locator('main h1')).toContainText('Protection');
    await page.reload();
    await expect(page.getByRole('button', { name: /^Snapshots/ })).toHaveClass(/active/);
    await noOverflow(page, width, 'protection snapshots');

    await page.goto('/#/no/such/page');
    await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
    expect(await hash(page)).toBe('#/overview');
  });

  test(`unsaved edits ask before they are lost at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    await visit(page, 'Shares');
    await page.getByRole('button', { name: 'New share' }).click();
    const name = page.getByPlaceholder('projects');
    await name.fill('draft-share');
    await noOverflow(page, width, 'share editor');
    const dialog = page.getByRole('alertdialog');

    // Another page: keep editing, then discard.
    await page.getByRole('button', { name: 'Storage', exact: true }).click();
    await expect(dialog).toContainText('Discard unsaved changes?');
    await expect(dialog).toContainText('the share editor');
    await dialog.getByRole('button', { name: 'Keep Editing' }).click();
    await expect(page.locator('main h1')).toContainText('Shares');
    await expect(name).toHaveValue('draft-share');

    // Another tab, then the browser's Back button.
    await page.getByRole('button', { name: /^Share users/ }).click();
    await dialog.getByRole('button', { name: 'Keep Editing' }).click();
    await expect(name).toHaveValue('draft-share');
    await page.goBack();
    await dialog.getByRole('button', { name: 'Keep Editing' }).click();
    expect(await hash(page)).toBe('#/shares');
    await expect(name).toHaveValue('draft-share');

    // The editor's own Cancel.
    await page.getByRole('button', { name: 'Cancel', exact: true }).click();
    await dialog.getByRole('button', { name: 'Keep Editing' }).click();
    await expect(name).toHaveValue('draft-share');

    // A live refresh (another admin adds a share user) leaves the form alone.
    const before = await page.getByRole('button', { name: /^Share users/ }).textContent();
    const created = await page.request.post('/api/v1/users', { data: { name: `probe${width}`, password: 'probe-password-1' } });
    expect(created.ok()).toBe(true);
    await expect(page.getByRole('button', { name: /^Share users/ })).not.toHaveText(before);
    await expect(name).toHaveValue('draft-share');

    // Closing the browser tab asks too.
    let unload = '';
    page.once('dialog', d => { unload = d.type(); void d.dismiss(); });
    await page.close({ runBeforeUnload: true });
    await expect.poll(() => unload).toBe('beforeunload');
  });

  test(`folders can be browsed below the first level and shares show their address at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    await page.goto('/#/shares/folders');
    const create = page.locator('form').filter({ hasText: 'New folder' });
    for (const p of [`/mnt/tank/family${width}`, `/mnt/tank/family${width}/photos`]) {
      await create.getByLabel('Folder', { exact: true }).fill(p);
      await create.getByRole('button', { name: 'Create folder' }).click();
      await expect(page.locator('.toast').last()).toContainText('created');
    }
    const folder = path => page.locator(`li[data-folder="${path}"]`);
    await folder('/mnt/tank').getByRole('button', { name: 'Open' }).click();
    await folder(`/mnt/tank/family${width}`).getByRole('button', { name: 'Open' }).click();
    await expect(folder(`/mnt/tank/family${width}/photos`)).toBeVisible();
    await noOverflow(page, width, 'folders');

    await page.getByRole('button', { name: /^Shares \(/ }).click();
    await page.getByRole('button', { name: 'New share' }).click();
    await page.getByPlaceholder('projects').fill(`photos${width}`);
    await page.getByRole('button', { name: 'Browse' }).click();
    const picker = page.locator('.folder-picker');
    await picker.getByRole('button', { name: 'Share roots' }).click();
    await picker.getByRole('button', { name: 'tank/' }).click();
    await picker.getByRole('button', { name: `family${width}/` }).click();
    await picker.getByRole('listitem').filter({ hasText: 'photos/' }).getByRole('button', { name: 'Use' }).click();
    await expect(page.getByLabel('Folder', { exact: true })).toHaveValue(`/mnt/tank/family${width}/photos`);
    await noOverflow(page, width, 'share editor with picker');
    await page.getByRole('button', { name: 'Create share' }).click();
    const shareRow = page.locator(`li[data-share="photos${width}"]`).filter({ hasText: '/photos' });
    await expect(shareRow).toContainText(`\\\\127.0.0.1\\photos${width}`);
    await expect(shareRow).toContainText(`smb://127.0.0.1/photos${width}`);
    await noOverflow(page, width, 'shares with addresses');
  });

  test(`the overview answers working, protected and full at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    const hoursAgo = h => new Date(Date.now() - h * 3600e3).toISOString();
    await page.route('**/api/v1/recovery/readiness', route => route.fulfill({
      json: {
        overallStatus: 'at_risk',
        poolHealthSummary: '',
        hasConfigBackup: false,
        shares: [
          { name: 'archive', path: '/srv/archive', snapshotCount: 0, lastBackupAt: hoursAgo(2), status: 'protected' },
          { name: 'media', path: '/srv/media', snapshotCount: 2, lastSnapshotAt: hoursAgo(30), status: 'warning' },
          { name: 'documents', path: '/srv/documents', snapshotCount: 0, status: 'at_risk' },
        ],
      },
    }));
    await signIn(page);
    const status = page.getByRole('status', { name: 'Server status' });
    await expect(status).toContainText('need a look');
    await expect(status).toContainText('2 shares are not fully protected.');
    await expect(status.getByRole('link', { name: 'Open Storage' }).first()).toBeVisible();
    await expect(status.getByRole('link', { name: 'Open Protection' })).toBeVisible();

    // Worst first, whatever order the server lists them in.
    const protection = page.getByRole('region', { name: 'Protection' });
    const lines = protection.getByRole('listitem');
    await expect(lines).toHaveText([
      /documents.*No backup yet.*At risk/,
      /media.*No backup yet, snapshot yesterday.*Needs a look/,
      /archive.*Backed up 2 hours ago.*Protected/,
    ]);
    await expect(protection.getByRole('link', { name: 'Save one' })).toHaveAttribute('href', '#/system/config');

    const space = page.getByRole('region', { name: 'Space' });
    await expect(space.getByRole('meter').first()).toBeVisible();
    await expect(space.getByRole('listitem').first()).toContainText(/ of .* used/);

    const connected = page.getByRole('region', { name: 'Connected now' });
    await expect(connected.getByRole('button', { name: 'Disconnect media' })).toBeVisible();

    // Charts and service names are one click away, not the first thing on screen.
    await expect(page.getByText('Processor', { exact: true })).toBeHidden();
    await page.getByText('Activity', { exact: true }).click();
    await expect(page.getByText('Processor', { exact: true })).toBeVisible();
    await page.getByText('About this server', { exact: true }).click();
    await expect(page.getByRole('link', { name: 'API reference' })).toBeVisible();
    await noOverflow(page, width, 'overview');

    await status.getByRole('link', { name: 'Open Protection' }).click();
    await expect(page.locator('main h1')).toContainText('Protection');
  });

  test(`drift can be fixed from the overview at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    const drifted = async route => {
      const res = await route.fetch();
      const body = await res.json();
      body.host.inSync = false;
      await route.fulfill({ response: res, json: body });
    };
    await page.route('**/api/v1/status', drifted);
    await signIn(page);
    const card = page.getByRole('status', { name: 'Server status' });
    await expect(card).toContainText('need a look');
    await expect(card).toContainText('Shares on this server do not match what is saved here.');
    await noOverflow(page, width, 'drift card');
    await card.getByRole('button', { name: 'Put them back' }).click();
    const dialog = page.getByRole('alertdialog');
    await expect(dialog).toContainText('Changes made by hand to those settings are replaced');
    await page.unroute('**/api/v1/status', drifted);
    const applied = page.waitForResponse(r => r.url().endsWith('/api/v1/shares/apply'));
    await dialog.getByRole('button', { name: 'Put them back' }).click();
    expect((await applied).status()).toBe(200);
    await expect(card).toContainText('Shares put back. They match again.');
    await expect(card.getByRole('button', { name: 'Put them back' })).toHaveCount(0);
    await expect(card).not.toContainText('Shares on this server do not match');
  });
}

test('a viewer sees drift without the fix and lands on an allowed tab', async ({ page }) => {
  await signIn(page);
  const viewer = { name: 'route_viewer', password: 'route-viewer-pass', role: 'viewer' };
  const made = await page.request.post('/api/v1/accounts', { data: viewer });
  expect(made.ok()).toBe(true);
  await page.goto('/#/system/keys');
  await expect(page.getByRole('button', { name: /^API Keys/ })).toHaveClass(/active/);
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  await expect(page.getByRole('button', { name: 'Sign In', exact: true })).toBeVisible();
  expect(await hash(page)).toBe('');

  // A shared link to an admin-only tab.
  await page.goto('/#/system/keys');
  await page.route('**/api/v1/status', async route => {
    const res = await route.fetch();
    const body = await res.json();
    body.host.inSync = false;
    await route.fulfill({ response: res, json: body });
  });
  await page.getByLabel('Account Name').fill(viewer.name);
  await page.getByLabel('Password', { exact: true }).fill(viewer.password);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'My Password' })).toBeVisible();
  expect(await hash(page)).toBe('#/system/access');
  await expect(page.getByRole('button', { name: /API Keys/ })).toHaveCount(0);

  await visit(page, 'Overview');
  const card = page.getByRole('status', { name: 'Server status' });
  await expect(card).toContainText('An administrator can put them back');
  await expect(card.getByRole('button')).toHaveCount(0);
});
