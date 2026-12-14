import { test, expect } from '@playwright/test';

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Recovery Readiness' })).toBeVisible();
}

async function noOverflow(page, width, what) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth), what).toBeLessThanOrEqual(width);
}

const shareCard = (page, name) => page.locator(`li[data-share="${name}"]`);
const hidden = (scope, name) => scope.getByRole('button', { name, exact: true, includeHidden: true });

for (const width of [390, 1366]) {
  test(`nothing on the Shares screen scrolls sideways at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    await page.goto('/#/shares');
    const media = shareCard(page, 'media');
    await expect(media).toBeVisible();
    await noOverflow(page, width, 'share list');

    await page.locator('.head summary').click();
    await expect(page.getByRole('button', { name: 'Import existing shares' })).toBeVisible();
    await noOverflow(page, width, 'page menu');
    await page.keyboard.press('Escape');

    await media.locator('summary', { hasText: 'More' }).click();
    await expect(media.getByRole('button', { name: 'Delete' })).toBeVisible();
    await noOverflow(page, width, 'share menu');
    await page.keyboard.press('Escape');
    await media.locator('summary', { hasText: 'Other addresses' }).click();
    await noOverflow(page, width, 'other addresses');

    await media.getByRole('button', { name: 'Edit', exact: true }).click();
    for (const s of await page.locator('form details.section summary').all()) await s.click();
    await noOverflow(page, width, 'share editor, every section open');
    await page.getByRole('button', { name: 'Cancel', exact: true }).click();

    await page.locator('.head summary').click();
    await page.getByRole('button', { name: 'Import existing shares' }).click();
    await expect(page.locator('li[data-import="scans"]')).toBeVisible();
    await noOverflow(page, width, 'import');

    await page.goto('/#/shares/users');
    const alice = page.locator('li[data-user="alice"]');
    await alice.locator('summary').click();
    await noOverflow(page, width, 'share users');

    await page.goto('/#/shares/folders');
    await page.locator('li[data-folder="/mnt/tank"]').getByRole('button', { name: 'Permissions' }).click();
    await page.locator('summary', { hasText: 'Exact permissions' }).click();
    await noOverflow(page, width, 'folder permissions');
  });
}

test('a share card has one main button, its address ready to copy, and the rest in More', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  const media = shareCard(page, 'media');
  await expect(media.locator('.pills')).toContainText('Windows & Mac');
  await expect(media.locator('.pills')).toContainText('NFS');
  await expect(media.locator('.pills')).toContainText('Named people change');
  await expect(media.locator('.btn.primary')).toHaveCount(1);
  await expect(media.locator('.btn.primary')).toHaveText('Edit');
  // History and Delete sit in the closed menu, not on the card.
  await expect(media.getByRole('button', { name: 'Delete', exact: true })).toBeHidden();
  await expect(hidden(media, 'Delete')).toHaveCount(1);
  await expect(hidden(media, 'History')).toHaveCount(1);
  // This browser is not on Windows: the smb:// address comes first, the others wait behind a reveal.
  await expect(media.getByText('smb://127.0.0.1/media', { exact: true })).toBeVisible();
  await expect(media.getByText('\\\\127.0.0.1\\media', { exact: true })).toBeHidden();
  await media.locator('summary', { hasText: 'Other addresses' }).click();
  await expect(media.getByText('\\\\127.0.0.1\\media', { exact: true })).toBeVisible();
  await expect(media.getByText('127.0.0.1:/srv/media', { exact: true })).toBeVisible();

  await media.locator('summary', { hasText: 'More' }).click();
  await media.getByRole('button', { name: 'History' }).click();
  const history = page.getByRole('region', { name: 'History of media' });
  await expect(history.getByRole('cell', { name: 'Version 1' })).toBeVisible();
  await expect(history.getByRole('button', { name: 'Restore' })).toBeVisible();
});

test('the share editor leads with name, folder and who can use it, and saves per-person access', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  await shareCard(page, 'media').getByRole('button', { name: 'Edit', exact: true }).click();
  const form = page.locator('form.editor');
  await expect(form.getByLabel('Name', { exact: true })).toHaveValue('media');
  await expect(form.getByLabel('Folder', { exact: true })).toHaveValue('/srv/media');
  await expect(form.getByRole('radio', { name: /Everyone reads, named people change/ })).toBeChecked();
  // Every section is closed and says what it holds.
  await expect(form.locator('details.section[open]')).toHaveCount(0);
  await expect(form.locator('details.section', { hasText: 'Recycle bin' }).locator('summary')).toContainText('On, emptied after 30 days');
  await expect(form.locator('details.section', { hasText: 'Linux and NFS' }).locator('summary')).toContainText('On for 192.0.2.0/24 (read only)');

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
});

test('a limit kept on a share is named even with its section closed', async ({ page }) => {
  await page.route('**/api/v1/shares', async (route) => {
    if (route.request().method() !== 'GET') return route.fallback();
    const res = await route.fetch();
    const body = await res.json();
    for (const s of body.shares) if (s.name === 'media') s.smb.hostsAllow = ['192.0.2.7'];
    await route.fulfill({ response: res, json: body });
  });
  await signIn(page);
  await page.goto('/#/shares');
  const media = shareCard(page, 'media');
  await expect(media.locator('.pills')).toContainText('Extra limits');
  await media.getByRole('button', { name: 'Edit', exact: true }).click();
  const advanced = page.locator('form.editor details.section', { hasText: 'Advanced' });
  await expect(advanced).not.toHaveAttribute('open');
  await expect(advanced.locator('summary')).toContainText('Limits kept: Hosts allow');
});

test('importing a share that loses limits needs its own tick', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  await page.locator('.head summary').click();
  await page.getByRole('button', { name: 'Import existing shares' }).click();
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

test('a share user card offers Set password, with the rest in More', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares/users');
  const bob = page.locator('li[data-user="bob"]');
  await expect(bob).toContainText('documents');
  await expect(bob.locator('.btn.primary')).toHaveText('Set password');
  await expect(bob.getByRole('button', { name: 'Delete', exact: true })).toBeHidden();
  await expect(hidden(bob, 'Delete')).toHaveCount(1);
  await expect(hidden(bob, 'Link email')).toHaveCount(1);
  await bob.getByRole('button', { name: 'Set password' }).click();
  await expect(bob.getByLabel('New password')).toBeVisible();
  await bob.getByRole('button', { name: 'Cancel' }).click();
  await bob.locator('summary').click();
  await bob.getByRole('button', { name: 'Link email' }).click();
  await expect(bob.getByLabel('Their sign-in email')).toBeVisible();
});

test('folder permissions offer plain choices in front of the mode', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares/folders');
  await expect(page.locator('li[data-folder="/srv/media"]')).toContainText('Group can write');
  await page.locator('li[data-folder="/mnt/tank"]').getByRole('button', { name: 'Permissions' }).click();
  const form = page.locator('form').filter({ hasText: 'Permissions for' });
  await expect(form.getByRole('radio', { name: 'Everyone can read' })).toBeChecked();
  await form.getByRole('radio', { name: 'Only the owner' }).check();
  await form.locator('summary', { hasText: 'Exact permissions' }).click();
  await expect(form.getByLabel('Mode (octal)')).toHaveValue('0700');
});
