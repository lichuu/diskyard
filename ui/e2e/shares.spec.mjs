import { test, expect, holdResponse } from './test.mjs';

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

async function noOverflow(page, width, what) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth), what).toBeLessThanOrEqual(width);
}

const shareRow = (page, name) => page.locator(`li[data-share="${name}"]`);
const pageMore = (page) => page.getByRole('button', { name: 'More', exact: true });

// Opens a row by clicking its line (not a control) and waits for it to say so.
async function openRow(row) {
  const toggle = row.locator('.row-toggle');
  if ((await toggle.getAttribute('aria-expanded')) !== 'true') await row.locator('.row-title').click();
  await expect(toggle).toHaveAttribute('aria-expanded', 'true');
}

// Picks an item from a row's "…" menu.
async function pick(page, label, item) {
  await page.getByRole('button', { name: label, exact: true }).click();
  await page.getByRole('menuitem', { name: item, exact: true }).click();
}

for (const width of [390, 1366]) {
  test(`nothing on the Shares screen scrolls sideways at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    await page.goto('/#/shares');
    const media = shareRow(page, 'media');
    await expect(media).toBeVisible();
    await noOverflow(page, width, 'share list');

    await pageMore(page).click();
    await expect(page.getByRole('menuitem', { name: 'Import existing shares' })).toBeVisible();
    await noOverflow(page, width, 'page menu');
    await page.keyboard.press('Escape');

    await page.getByRole('button', { name: 'Actions for media' }).click();
    await expect(page.getByRole('menuitem', { name: 'Delete' })).toBeVisible();
    await noOverflow(page, width, 'share menu');
    await page.keyboard.press('Escape');
    await openRow(media);
    await noOverflow(page, width, 'open share');

    await pick(page, 'Actions for media', 'Edit');
    for (const s of await page.locator('form details.section summary').all()) await s.click();
    await noOverflow(page, width, 'share editor, every section open');
    await page.getByRole('button', { name: 'Cancel', exact: true }).click();

    await pageMore(page).click();
    await page.getByRole('menuitem', { name: 'Import existing shares' }).click();
    await expect(page.locator('li[data-import="scans"]')).toBeVisible();
    await noOverflow(page, width, 'import');

    await page.goto('/#/shares/users');
    await openRow(page.locator('li[data-user="alice"]'));
    await noOverflow(page, width, 'share users');

    await page.goto('/#/shares/folders');
    await page.locator('li[data-folder="/mnt/tank"] .row-toggle').click();
    await page.locator('summary', { hasText: /^Mode / }).click();
    await noOverflow(page, width, 'folder permissions');
  });
}

test('a share is one line, opens in place with its addresses, and keeps its actions in its menu', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  const media = shareRow(page, 'media');
  const line = media.locator('.row-line');
  const toggle = media.locator('.row-toggle');
  await expect(line).toContainText('/srv/media');
  await expect(line).toContainText('SMB, NFS');
  await expect(line).toContainText('Named people write');
  // The line holds no action buttons: only the toggle and the menu.
  await expect(line.getByRole('button')).toHaveCount(2);
  await expect(toggle).toHaveAttribute('aria-expanded', 'false');
  await expect(media.getByText('smb://127.0.0.1/media', { exact: true })).toHaveCount(0);

  // A click anywhere on the line that is not a control opens it; another closes it.
  await line.getByText('/srv/media', { exact: true }).click();
  await expect(toggle).toHaveAttribute('aria-expanded', 'true');
  await expect(media.getByText('smb://127.0.0.1/media', { exact: true })).toBeVisible();
  await expect(media.getByText('\\\\127.0.0.1\\media', { exact: true })).toBeVisible();
  await expect(media.getByText('127.0.0.1:/srv/media', { exact: true })).toBeVisible();
  await expect(media.getByRole('button', { name: 'Copy Mac / Linux address for media' })).toBeVisible();
  await expect(media.locator('.row-detail')).toContainText('alice can change');
  await expect(media.locator('.row-detail')).toContainText('192.0.2.0/24 (read only)');
  await expect(media.locator('.row-detail')).toContainText('Recycle bin, 30 days');
  await line.click({ position: { x: 300, y: 10 } });
  await expect(toggle).toHaveAttribute('aria-expanded', 'false');
  await toggle.press('Enter');
  await expect(toggle).toHaveAttribute('aria-expanded', 'true');

  // The menu: Edit, History, the backup mark, then Delete last and marked as dangerous.
  await page.getByRole('button', { name: 'Actions for media' }).click();
  const items = page.getByRole('menuitem');
  await expect(items).toHaveText(['Edit', 'History', 'No backup needed', 'Delete']);
  await expect(items.last()).toHaveClass(/danger/);
  await page.keyboard.press('Escape');
  await expect(items).toHaveCount(0);

  // It works by keyboard, and History opens inside the row.
  await page.getByRole('button', { name: 'Actions for media' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('menuitem', { name: 'Edit' })).toBeFocused();
  await page.keyboard.press('ArrowDown');
  await page.keyboard.press('Enter');
  const history = media.getByRole('region', { name: 'History of media' });
  await expect(history.getByRole('cell', { name: 'Version 1' })).toBeVisible();
  await expect(history.getByRole('button', { name: 'Restore' })).toBeVisible();
});

test('the share editor opens in the row, leads with name, folder and who can use it, and saves per-person access', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  await pick(page, 'Actions for media', 'Edit');
  const form = shareRow(page, 'media').locator('form.editor');
  await expect(form.getByLabel('Name', { exact: true })).toHaveValue('media');
  await expect(form.getByLabel('Folder', { exact: true })).toHaveValue('/srv/media');
  await expect(form.getByRole('radio', { name: /Everyone reads, named people write/ })).toBeChecked();
  // Every section is closed and says what it holds.
  await expect(form.locator('details.section[open]')).toHaveCount(0);
  await expect(form.locator('details.section', { hasText: 'Recycle bin' }).locator('summary')).toContainText('On, emptied after 30 days');
  await expect(form.locator('details.section', { has: page.locator('.sec-name', { hasText: /^NFS$/ }) }).locator('summary')).toContainText('On for 192.0.2.0/24 (read only)');

  await form.getByRole('radiogroup', { name: 'Access for bob' }).getByText('Read and write').click();
  let sent = null;
  await page.route('**/api/v1/shares/media', async (route) => {
    if (route.request().method() !== 'PUT') return route.fallback();
    sent = route.request().postDataJSON();
    await route.fulfill({ status: 409, contentType: 'application/problem+json', body: JSON.stringify({ title: 'Conflict', detail: 'probe: not saved' }) });
  });
  await form.getByRole('button', { name: 'Save changes' }).click();
  await expect(form.locator('.notice.bad')).toContainText('probe: not saved');
  expect(sent.smb.users).toEqual({ alice: 'rw', bob: 'rw' });
  expect(sent.smb.access).toBe('secure');
  expect(sent.nfs.clients).toEqual([expect.objectContaining({ host: '192.0.2.0/24', readOnly: true })]);

  // Closing the row with unsaved edits asks first.
  await shareRow(page, 'media').locator('.row-toggle').click();
  const dialog = page.getByRole('alertdialog');
  await expect(dialog).toContainText('Discard unsaved changes?');
  await dialog.getByRole('button', { name: 'Keep Editing' }).click();
  await expect(form).toBeVisible();
});

test('a limit kept on a share is named on its line, in the open row, and in the editor', async ({ page }) => {
  await page.route('**/api/v1/shares', async (route) => {
    if (route.request().method() !== 'GET') return route.fallback();
    const res = await route.fetch();
    const body = await res.json();
    for (const s of body.shares) if (s.name === 'media') s.smb.hostsAllow = ['192.0.2.7'];
    await route.fulfill({ response: res, json: body });
  });
  await signIn(page);
  await page.goto('/#/shares');
  const media = shareRow(page, 'media');
  await expect(media.locator('.row-line')).toContainText('Extra limits');
  await expect(shareRow(page, 'documents').locator('.row-line')).not.toContainText('Extra limits');
  await openRow(media);
  await expect(media.locator('.row-detail')).toContainText('Hosts allow: 192.0.2.7');
  await pick(page, 'Actions for media', 'Edit');
  const advanced = page.locator('form.editor details.section', { hasText: 'Advanced' });
  await expect(advanced).not.toHaveAttribute('open');
  await expect(advanced.locator('summary')).toContainText('Limits kept: Hosts allow');
});

test('the generated Samba and NFS files wait in the page menu', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  const files = page.getByRole('region', { name: 'Generated Samba and NFS files' });
  await expect(files).toHaveCount(0);
  await pageMore(page).click();
  await page.getByRole('menuitem', { name: 'Show the generated Samba and NFS files' }).click();
  await expect(files).toContainText('[media]');
  await files.getByRole('button', { name: 'Close' }).click();
  await expect(files).toHaveCount(0);
});

test('importing a share that loses limits needs its own tick', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  await pageMore(page).click();
  await page.getByRole('menuitem', { name: 'Import existing shares' }).click();
  const panel = page.getByRole('region', { name: 'Import existing shares' });
  const scans = panel.locator('li[data-import="scans"]');
  await expect(scans).toContainText('Will lose these limits');
  await expect(scans).toContainText('hosts allow');
  await expect(panel.locator('li[data-import="homes"]').getByRole('button', { name: 'Import' })).toHaveCount(0);
  await expect(scans.getByRole('button', { name: 'Import', exact: true })).toBeDisabled();
  await expect(panel.getByRole('button', { name: /^Import all/ })).toBeDisabled();
  await expect(panel.locator('li[data-import="legacy-archive"]').getByRole('button', { name: 'Import', exact: true })).toBeEnabled();
  await scans.getByLabel('Import without these limits').check();
  await expect(scans.getByRole('button', { name: 'Import', exact: true })).toBeEnabled();
  await expect(panel.getByRole('button', { name: /^Import all/ })).toBeEnabled();
});

test('a share user row keeps its actions in its menu, and their forms open in the row', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares/users');
  const bob = page.locator('li[data-user="bob"]');
  await expect(bob.locator('.row-line')).toContainText('documents');
  await expect(bob.locator('.row-line').getByRole('button')).toHaveCount(2);
  await openRow(bob);
  await expect(bob.locator('.row-detail')).toContainText('documents (read)');

  await page.getByRole('button', { name: 'Actions for bob' }).click();
  await expect(page.getByRole('menuitem')).toHaveText(['Set password', 'Link email', 'Delete']);
  await page.getByRole('menuitem', { name: 'Set password' }).click();
  await expect(bob.getByLabel('New password')).toBeVisible();
  await bob.getByRole('button', { name: 'Cancel' }).click();
  await pick(page, 'Actions for bob', 'Link email');
  await expect(bob.getByLabel('SSO email')).toBeVisible();
});

test('adding a share user starts from the page header', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares/users');
  await expect(page.getByLabel('Password', { exact: true })).toHaveCount(0);
  await page.getByRole('button', { name: 'Add user', exact: true }).click();
  const form = page.locator('form').filter({ hasText: 'Add a share user' });
  await form.getByLabel('Name').fill('printer');
  await form.getByLabel('Password', { exact: true }).fill('printer-password');
  await form.getByRole('button', { name: 'Add user' }).click();
  await expect(page.locator('li[data-user="printer"]')).toBeVisible();
  await expect(form).toHaveCount(0);
});

test('folder permissions open in the folder row and offer plain choices in front of the mode', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares/folders');
  await expect(page.locator('li[data-folder="/srv/media"] .row-line')).toContainText('Group can write');
  const tank = page.locator('li[data-folder="/mnt/tank"]');
  await tank.locator('.row-line').click({ position: { x: 600, y: 10 } });
  await expect(tank.locator('.row-toggle')).toHaveAttribute('aria-expanded', 'true');
  const form = tank.locator('form.perms');
  await expect(form.getByRole('radio', { name: 'Everyone can read' })).toBeChecked();
  await form.getByRole('radio', { name: 'Only the owner' }).check();
  await form.locator('summary', { hasText: /^Mode / }).click();
  await expect(form.getByLabel('Mode', { exact: true })).toHaveValue('0700');
});

test('Delete in a share menu asks first, with the focus in the question', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  await pick(page, 'Actions for media', 'Delete');
  const dialog = page.getByRole('alertdialog');
  await expect(dialog).toContainText('Remove share "media"?');
  await expect(dialog.getByRole('button', { name: 'Cancel' })).toBeFocused();
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(shareRow(page, 'media')).toBeVisible();
});

test('folder permissions stay on the last folder picked when the first reply comes late', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares/folders');
  const first = await holdResponse(page, '**/api/v1/folders/perms?*');
  await page.locator('li[data-folder="/mnt/tank"] .row-toggle').click();
  await first.started;
  const media = page.locator('li[data-folder="/srv/media"]');
  await media.locator('.row-toggle').click();
  await media.getByLabel('Owner', { exact: true }).fill('alice');
  await first.finish();
  await expect(media.getByLabel('Owner', { exact: true })).toHaveValue('alice');
});

test('folder permissions never apply unfinished access entries to another folder', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares/folders');
  await page.route('**/api/v1/folders/perms?*', (route) => route.fulfill({ json: {
    path: new URL(route.request().url()).searchParams.get('path'),
    aclSupport: true, owner: 'root', group: 'users', mode: '0755',
  } }));
  await page.locator('li[data-folder="/mnt/tank"] .row-toggle').click();
  await page.locator('form.perms summary').click();
  await page.getByLabel('Name', { exact: true }).fill('alice');
  await page.getByLabel('Name for new files').fill('bob');
  const media = page.locator('li[data-folder="/srv/media"]');
  await media.locator('.row-toggle').click();
  await page.getByRole('button', { name: 'Discard Changes' }).click();
  await page.route('**/api/v1/folders/perms', (route) => route.abort());
  const sent = page.waitForRequest('**/api/v1/folders/perms');
  await media.getByRole('button', { name: 'Apply' }).click();
  // Lists that were empty and stay empty are left out.
  const body = (await sent).postDataJSON();
  expect(body.path).toBe('/srv/media');
  expect([body.acl, body.defaultAcl]).toEqual([undefined, undefined]);
});

test('a late history cannot offer another share’s versions for restore', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  const history = (actor) => ({ entries: [{ actor, createdAt: '2026-12-01', id: 7, revision: 1 }] });
  const first = await holdResponse(page, '**/shares/media/history', history('first-user'));
  await page.route('**/shares/documents/history', (route) => route.fulfill({ json: history('second-user') }));
  await pick(page, 'Actions for media', 'History');
  await first.started;
  await pick(page, 'Actions for documents', 'History');
  const panel = page.getByRole('region', { name: 'History of documents' });
  await expect(panel).toContainText('second-user');
  await first.finish();
  await expect(panel).toContainText('second-user');
});

test('saving a share once keeps its original size limit', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  await pick(page, 'Actions for media', 'Edit');
  const form = shareRow(page, 'media').locator('form.editor');
  await form.locator('summary').filter({ hasText: 'Advanced' }).click();
  const limit = form.getByPlaceholder('unchanged');
  await limit.fill('15');
  const saves = [];
  await page.route('**/api/v1/shares/media', (route) => {
    saves.push(route.request().method());
    return route.abort();
  });
  const held = await holdResponse(page, '**/api/v1/shares/media', { share: { revision: 2 } });
  await page.route('**/api/v1/shares/media/quota', (route) => route.fulfill({ json: {} }));
  await form.getByText('Save changes').dblclick();
  await held.started;
  await limit.focus();
  await page.keyboard.type('27');
  const quota = page.waitForRequest('**/api/v1/shares/media/quota');
  await held.finish();
  expect((await quota).postDataJSON().quotaGb).toBe(15);
  expect(saves).toHaveLength(0);
  await expect(form).toHaveCount(0);
});

test('the folder list follows the last path opened', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares/folders');
  const first = await holdResponse(page, '**/folders?path=*tank', { folders: [{ path: '/mnt/tank/old' }] });
  await page.route('**/folders?path=*media', (route) => route.fulfill({ json: { folders: [{ path: '/srv/media/new' }] } }));
  await page.locator('[data-folder="/mnt/tank"] .folder-link').click();
  await first.started;
  await page.locator('[data-folder="/srv/media"] .folder-link').click();
  const selected = page.locator('[data-folder="/srv/media/new"]');
  await expect(selected).toBeVisible();
  await first.finish();
  await expect(selected).toBeVisible();
});

test('the folder picker follows the last path opened', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  await expect(shareRow(page, 'media')).toBeVisible();
  await page.getByText('New share', { exact: true }).click();
  const picker = page.locator('.folder-picker');
  await page.route('**/api/v1/folders*', (route) => route.fulfill({ json: { folders: [
    { name: 'first', path: '/srv/first' }, { name: 'last', path: '/srv/last' },
  ] } }));
  await page.getByText('Browse', { exact: true }).click();
  const first = await holdResponse(page, '**/folders?path=*first', { folders: [] });
  await page.route('**/folders?path=*last', (route) => route.fulfill({ json: { folders: [] } }));
  await picker.getByText('first/').click();
  await first.started;
  await picker.getByText('last/').click();
  await expect(picker).toContainText('No folders inside /srv/last');
  await first.finish();
  await picker.getByText('Use this folder').click();
  await expect(page.getByLabel('Folder', { exact: true })).toHaveValue('/srv/last');
});

test('a delayed config preview cannot appear under another share', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  const preview = await holdResponse(page, '**/shares/preview', { smbText: 'old preview', nfsText: '' });
  await pick(page, 'Actions for media', 'Edit');
  const form = page.locator('form.editor');
  await form.locator('summary').filter({ hasText: 'Advanced' }).click();
  await form.getByText('Show the config files').click();
  await preview.started;
  await pick(page, 'Actions for documents', 'Edit');
  await form.locator('summary').filter({ hasText: 'Advanced' }).click();
  await preview.finish();
  await expect(form.locator('pre')).toHaveCount(0);
});
