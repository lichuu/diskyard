import { test, expect } from '@playwright/test';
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

  await page.getByRole('button', { name: 'Unraid config folder' }).click();
  await panel.getByLabel('Unraid config folder').fill(fx.dir);
  await panel.getByLabel('Imported folders live under').fill(fx.root);
  await panel.getByRole('button', { name: 'Load shares' }).click();

  await expect(panel.locator('li[data-import="films"]')).toBeVisible();
  await expect(panel.locator('li[data-import="papers"]')).toBeVisible();
  await expect(panel).toContainText('Share users: ann (password kept), sam (password kept)');

  await panel.getByRole('button', { name: /^Import all/ }).click();
  await page.getByRole('alertdialog').getByRole('button', { name: 'Import', exact: true }).click();

  await expect(panel).toBeHidden();
  await expect(page.locator('li[data-share="films"]')).toBeVisible();
  await expect(page.locator('li[data-share="papers"]')).toBeVisible();

  // The share users were created with their Unraid passwords.
  await page.goto('/#/shares/users');
  await expect(page.locator('li[data-user="ann"]')).toBeVisible();
  await expect(page.locator('li[data-user="sam"]')).toBeVisible();
});