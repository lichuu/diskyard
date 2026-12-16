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
    if (width === 375) {
      await page.getByRole('button', { name: 'Menu', exact: true }).click();
      // The sidebar shows the server's name; on a phone the menu does.
      await expect(page.getByRole('menu', { name: 'Menu' }).locator('.nav-menu-host')).toHaveText(/\S+/);
    }
    await page.getByRole('button', { name: 'Sign out', exact: true }).or(page.getByRole('menuitem', { name: 'Sign out', exact: true })).filter({ visible: true }).click();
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
  await page.getByRole('button', { name: 'Accounts', exact: true }).click();
  await page.getByRole('button', { name: 'New account', exact: true }).click();
  const form = page.locator('form').filter({ hasText: 'Create account' });
  await form.getByLabel('Name', { exact: true }).fill(viewer.name);
  await expect(form.getByRole('radio', { name: 'Viewer', exact: true })).toBeChecked();
  await expect(form.getByRole('radio', { name: 'Viewer', exact: true })).toHaveValue(viewer.role);
  await form.getByLabel(/^Password/).fill(viewer.password);
  await form.getByLabel('Confirm password').fill(viewer.password);
  await form.getByRole('button', { name: 'Create account' }).click();
  await expect(page.getByRole('listitem').filter({ hasText: viewer.name })).toContainText('Viewer');
  await visit(page, 'Shares');
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  await page.getByLabel('Name', { exact: true }).fill(viewer.name);
  await page.getByLabel('Password', { exact: true }).fill(viewer.password);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
  await page.keyboard.press('Control+k');
  const palette = page.getByRole('dialog');
  await expect(palette).toBeVisible();
  await expect(palette).not.toContainText('New share');
  await page.keyboard.press('Escape');
  await visit(page, 'System');
  await expect(page.getByRole('heading', { name: 'Your password' })).toBeVisible();
  await expect(page.getByRole('button', { name: /New account|API keys|Make admin|Set password|Actions for/, includeHidden: true })).toHaveCount(0);
  await expect(page.getByRole('heading', { name: 'Connected apps' })).toHaveCount(0);
  const replacement = 'updated-local-password';
  await page.getByRole('button', { name: 'Change password', exact: true }).click();
  await page.getByLabel('Current password').fill(viewer.password);
  await page.getByLabel(/^New password/).fill(replacement);
  await page.getByLabel('Confirm new password').fill(replacement);
  await page.getByRole('button', { name: 'Save password' }).click();
  await expect(page.locator('.toast').last()).toContainText('Password saved');
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  await page.getByLabel('Name', { exact: true }).fill(viewer.name);
  await page.getByLabel('Password', { exact: true }).fill(replacement);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await visit(page, 'Shares');
  await expect(page.getByText('media', { exact: true }).first()).toBeVisible();
  await expect(page.getByRole('button', { name: /new share/i })).toHaveCount(0);
});

const hash = page => page.evaluate(() => window.location.hash);

// A card's main button is on the card; the rest are in its closed More menu.
async function act(card, name) {
  const b = card.getByRole('button', { name, exact: true });
  if (!(await b.isVisible())) await card.locator('summary').click();
  await b.click();
}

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
      await page.getByRole('button', { name: 'New folder', exact: true }).click();
      await create.getByLabel('Folder', { exact: true }).fill(p);
      await create.getByRole('button', { name: 'Create folder' }).click();
      await expect(page.locator('.toast').last()).toContainText('created');
    }
    const folder = path => page.locator(`li[data-folder="${path}"]`);
    // The folder's name opens it; its menu says Open folder too.
    await folder('/mnt/tank').getByRole('button', { name: '/mnt/tank', exact: true }).click();
    await page.getByRole('button', { name: `Actions for /mnt/tank/family${width}` }).click();
    await page.getByRole('menuitem', { name: 'Open folder' }).click();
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
    // The new share opens, with its addresses ready to copy.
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
          { name: 'archive', path: '/srv/archive', snapshotCount: 0, lastBackupAt: hoursAgo(2), status: 'protected', backedUp: true },
          { name: 'scratch', path: '/srv/scratch', snapshotCount: 0, status: 'not_needed', backedUp: false },
          { name: 'media', path: '/srv/media', snapshotCount: 2, lastSnapshotAt: hoursAgo(30), status: 'warning', backedUp: false },
          { name: 'documents', path: '/srv/documents', snapshotCount: 0, status: 'at_risk', backedUp: false },
          { name: 'photos', path: '/srv/photos', snapshotCount: 0, lastBackupAt: hoursAgo(3), status: 'warning', backedUp: true },
        ],
      },
    }));
    await signIn(page);
    const status = page.getByRole('status', { name: 'Server status' });
    await expect(status).toContainText('need a look');
    // The headline opens its list in place; the bell's panel stays shut.
    const toggle = status.getByRole('button', { name: /need a look$/ });
    const notices = status.getByRole('list', { name: 'Needs a look' });
    await expect(toggle).toHaveAttribute('aria-expanded', 'false');
    await expect(notices).toBeHidden();
    if (process.env.DISKYARD_SHOT) await status.screenshot({ path: `${process.env.DISKYARD_SHOT}-shut-${width}.png` });
    await toggle.click();
    await expect(toggle).toHaveAttribute('aria-expanded', 'true');
    await expect(toggle.locator('svg')).toHaveCSS('transform', 'matrix(-1, 0, 0, -1, 0, 0)');
    await expect(page.getByRole('dialog', { name: 'Notifications' })).toHaveCount(0);
    await expect(notices).toContainText('2 shares are not backed up.');
    await expect(notices).toContainText('The backup of "photos" has not been checked.');
    await expect(notices).not.toContainText('scratch');
    await expect(notices.locator('a[href="#/storage"]').first()).toBeVisible();
    await expect(notices.getByRole('link', { name: '2 shares are not backed up.' })).toHaveAttribute('href', '#/protection');
    await noOverflow(page, width, 'what needs a look');
    if (process.env.DISKYARD_SHOT) await page.screenshot({ path: `${process.env.DISKYARD_SHOT}-${width}.png` });
    await toggle.click();
    await expect(notices).toBeHidden();
    await expect(page.getByRole('button', { name: /^Notifications, \d+ need a look$/ })).toBeVisible();

    // Worst first, whatever order the server lists them in.
    const protection = page.getByRole('region', { name: 'Protection' });
    const lines = protection.getByRole('listitem');
    await expect(lines).toHaveText([
      /No backup yet.*documents.*At risk/,
      /No backup yet, snapshot yesterday.*media.*Needs a look/,
      /Backed up 3 hours ago.*photos.*Needs a look/,
      /Backed up.*archive.*Backed up/,
      /No backup needed.*scratch.*Not needed/,
    ]);
    await expect(protection.getByRole('link', { name: 'Back up now' })).toHaveAttribute('href', '#/system/config');

    const space = page.getByRole('region', { name: 'Space' });
    await expect(space.getByRole('meter').first()).toBeVisible();
    await expect(space.getByRole('listitem').first()).toContainText(/ of .* used/);

    const connected = page.getByRole('region', { name: 'Connected now' });
    await expect(connected.getByRole('button', { name: 'Disconnect media' })).toBeVisible();

    // Charts are near the top. The page ends with its last block: no footer
    // of hostname, counts or running services, and no links to the API (those
    // are on System, API keys).
    await expect(page.getByRole('region', { name: 'Activity' }).getByText('Processor', { exact: true })).toBeVisible();
    await expect(page.locator('main footer')).toHaveCount(0);
    await expect(page.getByRole('link', { name: 'API reference' })).toHaveCount(0);
    await expect(page.getByRole('link', { name: 'Prometheus metrics' })).toHaveCount(0);
    await expect(page.getByText(/sharing running/)).toHaveCount(0);
    await expect(page.getByText(/\d+ (shares?|pools?|disks?), /)).toHaveCount(0);
    await noOverflow(page, width, 'overview');
    // Room under the last block, as every page has.
    const gap = await page.evaluate(() => {
      const bottoms = [...document.querySelectorAll('main .cols > section')].map(el => el.getBoundingClientRect().bottom + window.scrollY);
      return document.documentElement.scrollHeight - Math.max(...bottoms);
    });
    expect(gap).toBeGreaterThanOrEqual(14);

    await page.getByRole('button', { name: /^Notifications/ }).click();
    const panel = page.getByRole('dialog', { name: 'Notifications' });
    await panel.getByRole('link', { name: '2 shares are not backed up.' }).click();
    await expect(panel).toBeHidden();
    await expect(page.locator('main h1')).toContainText('Protection');
  });

  test(`each pool charts its space used over time at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    // Three days of readings in which tank took 100 GiB and storage stayed put;
    // then only the last half hour, as on a server just set up.
    const now = Date.now() / 1000;
    const GiB = 1024 ** 3;
    let start = now - 3 * 86400;
    const tank = t => 3.12e12 - ((now - t) / (3 * 86400)) * 100 * GiB;
    const tier = (step, since) => {
      const pts = [];
      for (let t = Math.ceil(Math.max(start, since) / step) * step; t < now; t += step) pts.push(t);
      const mid = t => t + Math.min(step, now - t) / 2;
      return {
        'pool_used_bytes:zfs:tank': pts.map(t => ({ ts: t, mean: tank(mid(t)), max: tank(mid(t)) })),
        'pool_used_bytes:mergerfs:storage': pts.map(t => ({ ts: t, mean: 3.15e12, max: 3.15e12 })),
      };
    };
    await page.route(u => u.pathname === '/api/v1/metrics/history' && u.searchParams.get('prefix') === 'pool_used_', route => {
      const range = new URL(route.request().url()).searchParams.get('range');
      const series = range === '24h' ? tier(300, now - 86400) : range === '7d' ? tier(3600, now - 7 * 86400) : tier(86400, now - 365 * 86400);
      return route.fulfill({ json: { range, series } });
    });
    // The server's estimate of when tank is full, the one its alert uses.
    await page.route(u => u.pathname === '/api/v1/storage', async route => {
      const res = await route.fetch();
      const body = await res.json();
      for (const p of body.pools) if (p.name === 'tank') p.fullInSeconds = 12 * 86400;
      await route.fulfill({ response: res, json: body });
    });
    await signIn(page);
    const space = page.getByRole('region', { name: 'Space' });
    // Ranges the history covers, the longest picked.
    await expect(space.getByRole('radio', { name: '7d' })).toHaveAttribute('aria-checked', 'true');
    await expect(space.getByRole('radio', { name: '24h' })).toHaveAttribute('aria-checked', 'false');
    await expect(space.getByRole('radio', { name: '30d' })).toHaveCount(0);
    const chart = space.getByRole('slider', { name: 'Space used in tank over time' });
    const row = space.getByRole('listitem').filter({ has: page.getByRole('slider', { name: 'Space used in tank over time' }) });
    await expect(row).toContainText(/\+\d[\d.]* GiB since /);
    const flat = space.getByRole('listitem').filter({ has: page.getByRole('slider', { name: 'Space used in storage over time' }) });
    await expect(row).toContainText('Full in about 12 days at this rate.');
    await expect(flat).toContainText('No change since');
    await expect(flat).not.toContainText('Full in');
    await noOverflow(page, width, 'space charts');

    // The keyboard reads the line out, oldest first with Home.
    await chart.focus();
    await page.keyboard.press('Home');
    await expect(row).toContainText(/TiB used on /);
    await expect(chart).toHaveAttribute('aria-valuetext', /TiB used on /);
    await page.keyboard.press('End');
    await expect(chart).toHaveAttribute('aria-valuetext', /TiB used /);
    await page.keyboard.press('Escape');
    await expect(row).toContainText(/ since /);
    if (width > 600) {
      const box = await chart.boundingBox();
      await page.mouse.move(box.x + 4, box.y + box.height / 2);
      await expect(row).toContainText(/TiB used on /);
      await page.mouse.move(0, 0);
      await expect(row).toContainText(/ since /);
    }

    // The range picked is kept.
    await space.getByRole('radio', { name: '24h' }).click();
    await expect(row).toContainText(/\+\d[\d.]* GiB in 24 hours/);
    await page.reload();
    await expect(page.getByRole('region', { name: 'Space' }).getByRole('radio', { name: '24h' })).toHaveAttribute('aria-checked', 'true');

    start = now - 30 * 60;
    await page.reload();
    const fresh = page.getByRole('region', { name: 'Space' });
    // No chart yet, and no sentence saying when one will come.
    await expect(fresh.getByRole('meter').first()).toBeVisible();
    await expect(fresh).not.toContainText(/shows? here from/);
    await expect(fresh.getByRole('slider')).toHaveCount(0);
    await expect(fresh.getByRole('radio')).toHaveCount(0);
  });

  test(`a stopped sharing service is raised once, not in a footer, at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await page.route('**/api/v1/status', async route => {
      const res = await route.fetch();
      const body = await res.json();
      body.host.smb.active = false;
      body.host.nfs.active = false;
      await route.fulfill({ response: res, json: body });
    });
    await signIn(page);
    const status = page.getByRole('status', { name: 'Server status' });
    await expect(status).toContainText('need a look');
    await status.getByRole('button', { name: /need a look$/ }).click();
    const notices = status.getByRole('list', { name: 'Needs a look' });
    await expect(notices).toContainText('Windows and Mac sharing (SMB) is stopped.');
    await expect(notices).toContainText('Linux sharing (NFS) is stopped.');
    await expect(page.locator('main footer')).toHaveCount(0);
    await expect(page.getByText(/sharing (running|stopped)/)).toHaveCount(0);
    await noOverflow(page, width, 'overview with stopped services');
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

for (const width of [390, 1366]) {
  test(`system pages are cards with one main action at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    const dialog = page.getByRole('alertdialog');
    const card = name => page.locator('li.card').filter({ has: page.locator('.card-title', { hasText: name }) });

    // Settings: the rare fields wait behind reveals.
    await page.goto('/#/system/config');
    await expect(page.getByRole('button', { name: 'Settings', exact: true })).toHaveClass(/active/);
    await expect(page.getByLabel('Server address for shares')).toBeVisible();
    await expect(page.getByLabel('Samba settings file')).toBeHidden();
    await page.getByText('Advanced', { exact: true }).click();
    await expect(page.getByLabel('Samba settings file')).toBeVisible();
    await expect(page.getByLabel('Issuer URL')).toHaveCount(0);
    await page.getByText('Single sign-on: off', { exact: true }).click();
    await page.getByLabel('Single sign-on (OIDC)').check();
    await expect(page.getByLabel('Issuer URL')).toBeVisible();
    await expect(page.getByLabel('Admins: groups')).toBeVisible();
    await expect(page.getByText('Not saved', { exact: true })).toBeVisible();
    await noOverflow(page, width, 'settings');
    await expect(page.getByRole('button', { name: 'Download backup' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Restore', exact: true })).toBeHidden();
    await page.getByRole('button', { name: 'Accounts', exact: true }).click();
    await dialog.getByRole('button', { name: 'Discard Changes' }).click();

    // Accounts: a row per person in People; everything you can do is in its "…" menu.
    expect(await hash(page)).toBe('#/system/access');
    const name = `fam${width}`;
    await page.getByRole('button', { name: 'New account', exact: true }).click();
    const form = page.locator('form').filter({ hasText: 'Create account' });
    await form.getByLabel('Name', { exact: true }).fill(name);
    await form.getByText('Admin', { exact: true }).click();
    await expect(form.getByRole('radio', { name: 'Admin', exact: true })).toBeChecked();
    await form.getByLabel(/^Password/).fill('family-password');
    await form.getByLabel('Confirm password').fill('family-password');
    await form.getByRole('button', { name: 'Create account' }).click();
    const person = page.locator('ul.people > li.row').filter({ has: page.locator('.row-title', { hasText: name }) });
    const personMenu = async (item) => {
      await person.getByRole('button', { name: `Actions for ${name}` }).click();
      await page.getByRole('menuitem', { name: item, exact: true }).click();
    };
    await expect(person).toContainText('Admin');
    await expect(person).toContainText('Password');
    await expect(page.getByRole('menuitem', { name: 'Make viewer' })).toHaveCount(0);
    await personMenu('Make viewer');
    await dialog.getByRole('button', { name: 'Make viewer' }).click();
    await expect(person).toContainText('Viewer');
    // The last admin keeps its rule: the dev admin can no longer be made a viewer or deleted.
    await page.locator('ul.people > li.row[data-person="admin"]').getByRole('button', { name: 'Actions for admin' }).click();
    await expect(page.getByRole('menu').getByRole('menuitem')).toHaveText(['Set password']);
    await page.keyboard.press('Escape');
    await personMenu('Set password');
    await person.getByLabel(/^New password/).fill('family-password-2');
    await person.getByLabel('Confirm new password').fill('family-password-2');
    await noOverflow(page, width, 'set password');
    await person.getByRole('button', { name: 'Save password' }).click();
    await dialog.getByRole('button', { name: 'Set password' }).click();
    await expect(page.locator('.toast').last()).toContainText(`New password set for "${name}"`);
    await expect(person.getByRole('button', { name: 'Save password' })).toHaveCount(0);
    await noOverflow(page, width, 'accounts');
    await personMenu('Delete');
    await dialog.getByRole('button', { name: 'Delete account' }).click();
    await expect(person).toHaveCount(0);

    // API keys: Read or Read and write, Revoke in More.
    await page.getByRole('button', { name: 'API keys', exact: true }).click();
    await expect(page.getByRole('link', { name: 'API reference' })).toHaveAttribute('href', '/api/docs');
    await expect(page.getByRole('link', { name: 'Prometheus metrics' })).toHaveAttribute('href', '/metrics');
    await page.getByRole('button', { name: 'New API key', exact: true }).click();
    await page.getByLabel('Name', { exact: true }).fill(`script${width}`);
    await expect(page.getByRole('radio', { name: 'Read', exact: true })).toBeChecked();
    await page.getByText('Read and write', { exact: true }).click();
    await expect(page.getByRole('radio', { name: 'Read and write', exact: true })).toBeChecked();
    const minted = page.waitForRequest(r => r.url().endsWith('/api/v1/keys') && r.method() === 'POST');
    await page.getByRole('button', { name: 'Create key' }).click();
    expect((await minted).postDataJSON()).toEqual({ name: `script${width}`, scopes: ['admin'] });
    await expect(page.getByText('It is shown once')).toBeVisible();
    const key = card(`script${width}`);
    await expect(key).toContainText('Read and write');
    await expect(key.getByRole('button', { name: 'Revoke', includeHidden: true })).toBeHidden();
    await noOverflow(page, width, 'keys');
    await act(key, 'Revoke');
    await dialog.getByRole('button', { name: 'Revoke' }).click();
    await expect(key).toHaveCount(0);

    // Alerts: this device and each destination, "Send a test" up front.
    await page.getByRole('button', { name: /^Alerts/ }).click();
    await expect(card('This device')).toBeVisible();
    await page.getByRole('button', { name: 'Add destination' }).click();
    await page.getByLabel('Name', { exact: true }).fill(`hook${width}`);
    await page.getByRole('radio', { name: 'Webhook' }).check();
    await page.getByLabel('Address', { exact: true }).fill('http://127.0.0.1:9/hook');
    await noOverflow(page, width, 'destination form');
    await page.getByRole('button', { name: 'Save destination' }).click();
    const dest = card(`hook${width}`);
    await expect(dest).toContainText('Webhook');
    await expect(dest).toContainText('Not used yet');
    const tested = page.waitForRequest(r => /\/api\/v1\/alerts\/routes\/[^/]+\/test$/.test(r.url()) && r.method() === 'POST');
    await dest.getByRole('button', { name: 'Send a test' }).click();
    await tested;
    await act(dest, 'Edit');
    await expect(page.getByRole('heading', { name: `Edit hook${width}` })).toBeVisible();
    // The saved address is secret: it stays on the server unless a new one is typed.
    await expect(page.getByLabel('Address', { exact: true })).toHaveValue('');
    await expect(page.getByLabel('Address', { exact: true })).toHaveAttribute('placeholder', 'Saved');
    await page.getByLabel('Name', { exact: true }).fill(`renamed${width}`);
    const saved = page.waitForRequest(r => r.url().endsWith('/api/v1/alerts/routes') && r.method() === 'POST');
    await page.getByRole('button', { name: 'Save destination' }).click();
    const body = (await saved).postDataJSON();
    expect(body.route.id).not.toBe('');
    expect(body.route).toMatchObject({ name: `renamed${width}`, kind: 'webhook', enabled: true, minLevel: 'warning' });
    const renamed = card(`renamed${width}`);
    await expect(renamed).toContainText('http://127.0.0.1:9/…');
    await expect(dest).toHaveCount(0);
    await noOverflow(page, width, 'alerts');
    await act(renamed, 'Delete');
    await dialog.getByRole('button', { name: 'Delete' }).click();
    await expect(renamed).toHaveCount(0);

    // History: a row per entry, the whole line opens it in place.
    await page.getByRole('button', { name: 'History', exact: true }).click();
    const entry = page.getByRole('list', { name: 'History' }).getByRole('listitem').filter({ hasText: 'alert.route.update' }).first();
    await expect(entry).toBeVisible();
    await expect(page.locator('main table')).toHaveCount(0);
    await expect(entry).not.toContainText('Time');
    await entry.locator('.row-line').click({ position: { x: 60, y: 10 } });
    await expect(entry.getByRole('button', { name: /^Close alert\.route\.update/ })).toHaveAttribute('aria-expanded', 'true');
    await expect(entry.locator('.row-detail')).toContainText('Time');
    await expect(entry.locator('.row-detail')).toContainText(`renamed${width}`);
    await noOverflow(page, width, 'history');
    await entry.locator('.row-line').click({ position: { x: 60, y: 10 } });
    await expect(entry.locator('.row-detail')).toHaveCount(0);
  });
}

test('a viewer sees drift without the fix and lands on an allowed tab', async ({ page }) => {
  await signIn(page);
  const viewer = { name: 'route_viewer', password: 'route-viewer-pass', role: 'viewer' };
  const made = await page.request.post('/api/v1/accounts', { data: viewer });
  expect(made.ok()).toBe(true);
  await page.goto('/#/system/keys');
  await expect(page.getByRole('button', { name: /^API keys/ })).toHaveClass(/active/);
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
  await page.getByLabel('Name', { exact: true }).fill(viewer.name);
  await page.getByLabel('Password', { exact: true }).fill(viewer.password);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Your password' })).toBeVisible();
  expect(await hash(page)).toBe('#/system/access');
  await expect(page.getByRole('button', { name: /API keys/ })).toHaveCount(0);
  // Without the API keys tab, a viewer finds the two links on the tab they land on.
  await expect(page.getByRole('link', { name: 'API reference' })).toHaveAttribute('href', '/api/docs');
  await expect(page.getByRole('link', { name: 'Prometheus metrics' })).toHaveAttribute('href', '/metrics');

  await visit(page, 'Overview');
  const card = page.getByRole('status', { name: 'Server status' });
  await expect(card).toContainText('Shares on this server do not match what is saved here.');
  await expect(card).not.toContainText('administrator');
  await expect(card.getByRole('button', { name: 'Put them back' })).toHaveCount(0);
});

test('menu entries are one label, with no second line under them', async ({ page }) => {
  await signIn(page);
  const oneLine = async (items) => {
    const texts = await items.evaluateAll((els) => els.map((el) => el.innerText.trim()));
    expect(texts.length).toBeGreaterThan(0);
    for (const t of texts) expect(t, t).not.toContain('\n');
    expect(await items.locator('.muted, .small').count()).toBe(0);
  };
  await visit(page, 'Storage');
  await page.getByRole('button', { name: 'Actions for tank', exact: true }).click();
  await oneLine(page.getByRole('menuitem'));
  await page.keyboard.press('Escape');
  await visit(page, 'Protection');
  await page.locator('main details.more > summary').first().click();
  await oneLine(page.locator('main details.more[open] .menu-item'));
});
