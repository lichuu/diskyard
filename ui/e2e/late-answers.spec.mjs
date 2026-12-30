import { test, expect, holdResponse } from './test.mjs';

// An answer that comes back late must not replace a newer one, or close or
// fill whatever was opened meanwhile.
test.beforeEach(async ({ page }) => {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
});

const discard = (page) => page.getByRole('button', { name: 'Discard Changes' }).click();

test('a lost connection keeps the folder path and the folder list together', async ({ page }) => {
  await page.goto('/#/shares/folders');
  await page.route('**/folders?path=*tank', (route) => route.fulfill({ json: { roots: ['/srv', '/mnt'], folders: [{ path: '/mnt/tank/films' }] } }));
  await page.locator('[data-folder="/mnt/tank"] .folder-link').click();
  const films = page.locator('[data-folder="/mnt/tank/films"]');
  await expect(films).toBeVisible();
  await page.unroute('**/folders?path=*tank');
  await page.route('**/api/v1/folders*', (route) => route.abort());
  const lost = page.waitForEvent('requestfailed', (r) => r.url().includes('/api/v1/folders'));
  await films.locator('.folder-link').click();
  await lost;
  await expect(page.locator('.crumb-here')).toHaveText('/mnt/tank');
  await expect(films).toBeVisible();
  await expect(page.locator('.notice.bad')).toBeVisible();
});

test.afterEach(async ({ page, baseURL }) => removeMounts(page, baseURL));

async function addMount(page, baseURL, name) {
  const res = await page.request.post('/api/v1/remotes', {
    headers: { Origin: baseURL },
    data: { mount: { id: '', name, protocol: 'nfs', source: '192.0.2.50:/srv/' + name, mountpoint: '/mnt/' + name, username: '', mounted: false } },
  });
  expect(res.ok(), await res.text()).toBe(true);
}

async function removeMounts(page, baseURL) {
  const { mounts } = await (await page.request.get('/api/v1/remotes')).json();
  for (const m of mounts ?? []) await page.request.delete('/api/v1/remotes/' + m.id, { headers: { Origin: baseURL } });
}

// Another person's saved settings: the page reads storage again.
async function announce(page, baseURL) {
  const { $schema, ...config } = await (await page.request.get('/api/v1/config')).json();
  const res = await page.request.put('/api/v1/config', { headers: { Origin: baseURL }, data: { config } });
  expect(res.ok(), await res.text()).toBe(true);
}

const mountRow = (page, name) => page.getByRole('button', { name: `Details of ${name}`, exact: true });

test('a slow storage read cannot take a new remote mount off the list', async ({ page, baseURL }) => {
  await page.goto('/#/storage/remotes');
  await expect(page.locator('.live-dot.ok').first()).toBeAttached();
  await expect(page.getByRole('button', { name: 'Add remote mount' })).toBeVisible();
  const old = await holdResponse(page, '**/api/v1/storage');
  await announce(page, baseURL);
  await old.started;
  await page.getByRole('button', { name: 'Add remote mount' }).click();
  await page.getByLabel('Name', { exact: true }).fill('second-nas');
  await page.getByRole('button', { name: /^Connect/ }).click();
  await expect(mountRow(page, 'second-nas')).toBeVisible();
  await old.finish();
  await expect(mountRow(page, 'second-nas')).toBeVisible();
});

test('a change made while storage is being read is shown afterwards', async ({ page, baseURL }) => {
  await page.goto('/#/storage/remotes');
  await expect(page.locator('.live-dot.ok').first()).toBeAttached();
  await expect(page.getByRole('button', { name: 'Add remote mount' })).toBeVisible();
  const old = await holdResponse(page, '**/api/v1/storage');
  await announce(page, baseURL);
  await old.started;
  await addMount(page, baseURL, 'second-nas');
  await announce(page, baseURL);
  // The page is told at most twice a second.
  await page.waitForTimeout(1500);
  await old.finish();
  await expect(mountRow(page, 'second-nas')).toBeVisible();
});

for (const link of [false, true]) {
  test(`${link ? 'an email' : 'a password'} saved late leaves the other user’s form open`, async ({ page }) => {
    await page.goto('/#/shares/users');
    const open = async (name) => {
      await page.getByRole('button', { name: `Actions for ${name}` }).click();
      await page.getByRole('menuitem', { name: link ? 'Link email' : 'Set password' }).click();
      return page.getByLabel(link ? 'SSO email' : 'New password');
    };
    await (await open('bob')).fill(link ? 'bob@example.com' : 'printer-password');
    const held = await holdResponse(page, `**/users/bob/${link ? 'link' : 'password'}`, {});
    await page.getByRole('button', { name: link ? 'Save email' : 'Save password' }).click();
    await held.started;
    const field = await open('alice');
    await field.fill('typed-meanwhile');
    await held.finish();
    await expect(field).toHaveValue('typed-meanwhile');
  });
}
