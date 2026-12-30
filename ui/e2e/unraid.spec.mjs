import { test, expect, holdResponse } from './test.mjs';
import { mkdirSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

// A small Unraid config folder in the dev server's own directory, with the
// share folders it names existing under a root the server may use.
function writeUnraidFixture() {
  const base = process.env.DISKYARD_TEST_DIR;
  const dir = join(base, 'unraid');
  mkdirSync(join(dir, 'shares'), { recursive: true });
  mkdirSync(join(base, 'user', 'films'), { recursive: true });
  mkdirSync(join(base, 'user', 'papers'), { recursive: true });
  writeFileSync(join(dir, 'ident.cfg'), 'NAME="tower"\n');
  writeFileSync(
    join(dir, 'shares', 'films.cfg'),
    ['shareCachePool=""', 'shareExport="e"', 'shareExportNFS="-"', 'shareID="10"', 'shareSecurity="public"', 'shareUseCache="no"'].join('\n') + '\n',
  );
  writeFileSync(
    join(dir, 'shares', 'papers.cfg'),
    ['shareCachePool=""', 'shareExport="e"', 'shareExportNFS="-"', 'shareID="11"', 'shareSecurity="private"', 'shareReadList="sam"', 'shareWriteList="ann"', 'shareUseCache="no"'].join('\n') + '\n',
  );
  writeFileSync(join(dir, 'passwd'), 'ann:x:1000:1000::/mnt/user/ann:/bin/false\nsam:x:1001:1001::/mnt/user/sam:/bin/false\n');
  writeFileSync(
    join(dir, 'smbpasswd'),
    [
      'ann:1000:CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC:DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD:[U          ]:LCT-00000000:',
      'sam:1001:EEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEE:FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF:[U          ]:LCT-00000000:',
    ].join('\n') + '\n',
  );
  return { dir, root: join(base, 'user') };
}

test('an Unraid config folder imports through the console', async ({ page }) => {
  const fx = writeUnraidFixture();
  await signIn(page);
  // Widen the dev server's share roots to the fixture's parent, so the
  // folders sit inside a root the way /mnt/user would. Keep the seeded
  // roots: shares already live under them.
  const cfg = await (await page.request.get('/api/v1/config')).json();
  cfg.shareRoots = [...cfg.shareRoots, fx.root];
  const put = await page.request.put('/api/v1/config', { data: { config: cfg } });
  expect(put.ok()).toBeTruthy();
  // The mock host only knows folders created through the API.
  for (const name of ['films', 'papers']) {
    const made = await page.request.post('/api/v1/folders', { data: { path: `${fx.root}/${name}` } });
    expect(made.ok()).toBeTruthy();
  }
  await page.goto('/#/shares');
  await page.getByRole('button', { name: 'More', exact: true }).click();
  await page.getByRole('menuitem', { name: 'Import existing shares' }).click();
  const panel = page.getByRole('region', { name: 'Import existing shares' });

  await page.getByRole('button', { name: 'Unraid', exact: true }).click();
  await panel.getByLabel('Unraid config folder').fill(fx.dir);
  await panel.getByLabel('Share root').fill(fx.root);
  await panel.getByRole('button', { name: 'Load shares' }).click();

  await expect(panel.locator('li[data-import="films"]')).toBeVisible();
  await expect(panel.locator('li[data-import="papers"]')).toBeVisible();
  await expect(panel).toContainText('Share users: ann (password kept), sam (password kept)');

  // New files belong to whoever connects unless Unraid's ownership is kept;
  // keeping it waits for the account for user 99 to be confirmed.
  const owner = panel.getByRole('group', { name: 'New files over SMB' });
  await expect(owner).toContainText('New files over SMB: Connecting user');
  await owner.getByLabel('Keep Unraid ownership').check();
  await expect(owner).toContainText('unraid-nobody:users (99:100), files 0666, folders 0777');
  await expect(panel.getByRole('button', { name: /^Import all/ })).toBeDisabled();
  await owner.getByLabel('Create account unraid-nobody (99)').check();

  await panel.getByRole('button', { name: /^Import all/ }).click();
  await page.getByRole('alertdialog').getByRole('button', { name: 'Import', exact: true }).click();

  await expect(panel).toBeHidden();
  await expect(page.locator('li[data-share="films"]')).toBeVisible();
  await expect(page.locator('li[data-share="papers"]')).toBeVisible();
  const shares = await (await page.request.get('/api/v1/shares')).json();
  const films = (shares.shares ?? shares).find((sh) => sh.name === 'films');
  expect(films.smb).toMatchObject({ forceUser: 'unraid-nobody', forceGroup: 'users', forceCreateMode: '0666', forceDirectoryMode: '0777' });

  // The share users were created with their Unraid passwords.
  await page.goto('/#/shares/users');
  await expect(page.locator('li[data-user="ann"]')).toBeVisible();
  await expect(page.locator('li[data-user="sam"]')).toBeVisible();
});
test('an import preview belongs to the selected source and folder', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/shares');
  await page.getByRole('button', { name: 'More', exact: true }).click();
  await page.getByRole('menuitem', { name: 'Import existing shares' }).click();
  const panel = page.getByRole('region', { name: 'Import existing shares' });
  const unraid = panel.getByRole('button', { name: 'Unraid', exact: true });
  await unraid.click();
  const folder = panel.getByLabel('Unraid config folder');
  await folder.fill('/one');
  const preview = { importable: [{ share: { name: 'first', path: '/one/first', smb: {}, nfs: {} } }] };
  const url = '**/api/v1/shares/import/unraid/preview';
  await page.route(url, (route) => route.fulfill({ json: preview }));
  await panel.getByText('Load shares').click();
  const first = panel.locator('[data-import="first"]');
  await expect(first).toBeVisible();
  await folder.fill('/two');
  await expect.soft(first).toHaveCount(0);
  const held = await holdResponse(page, url, preview);
  await panel.getByText('Load shares').click();
  await held.started;
  await panel.getByText('Samba and NFS files').click();
  await expect(panel.locator('[data-import="scans"]')).toBeVisible();
  await held.finish();
  await expect(panel.locator('[data-import="scans"]')).toBeVisible();
});
