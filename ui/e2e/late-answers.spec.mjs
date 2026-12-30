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

test('a slow account list cannot bring a removed account back', async ({ page }) => {
  const account = (name) => ({ name, role: 'viewer', createdAt: '2026-01-01T00:00:00Z' });
  const url = '**/api/v1/accounts';
  let names = ['admin', 'gone'];
  await page.route(url, (route) => route.fulfill({ json: { accounts: names.map(account) } }));
  await page.goto('/#/system/access');
  await expect(page.getByText('gone', { exact: true })).toBeVisible();
  const old = await holdResponse(page, url, { accounts: names.map(account) });
  const refresh = page.getByRole('button', { name: 'Refresh', exact: true }).first();
  await refresh.click();
  await old.started;
  names = ['admin'];
  await refresh.click();
  await expect(page.getByText('gone', { exact: true })).toHaveCount(0);
  await old.finish();
  await page.waitForTimeout(500);
  await expect(page.getByText('gone', { exact: true })).toHaveCount(0);
});

test('a job saved late leaves the other job open in the editor', async ({ page }) => {
  await page.goto('/#/protection');
  const edit = async (id) => {
    const card = page.locator(`[data-job="${id}"]`);
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'Edit', exact: true }).click();
    return card;
  };
  const first = await edit('job-backup-docs');
  const { jobs } = await (await page.request.get('/api/v1/jobs')).json();
  const held = await holdResponse(page, '**/api/v1/jobs/job-backup-docs', jobs.find((j) => j.id === 'job-backup-docs'));
  await first.getByLabel('Name', { exact: true }).fill('renamed');
  await first.getByRole('button', { name: /^Save/ }).click();
  await held.started;
  const other = await edit('job-snap-media');
  await discard(page);
  const name = other.getByLabel('Name', { exact: true });
  await name.fill('typed meanwhile');
  await held.finish();
  await expect(name).toHaveValue('typed meanwhile');
  // Still counted as unsaved: leaving asks first.
  await page.getByRole('button', { name: 'Overview', exact: true }).filter({ visible: true }).click();
  await expect(page.getByRole('button', { name: 'Discard Changes' })).toBeVisible();
});

test('a restore started late leaves the other restore panel open', async ({ page }) => {
  const { jobs } = await (await page.request.get('/api/v1/jobs')).json();
  const docs = jobs.find((j) => j.id === 'job-backup-docs');
  await page.route('**/api/v1/jobs', (route) => route.fulfill({ json: { jobs: [docs, { ...docs, id: 'job-two', name: 'Second backup' }], runs: [] } }));
  await page.route('**/api/v1/jobs/*/backups', (route) => route.fulfill({ json: { snapshots: [{ id: 'abc123', time: '2026-01-01T00:00:00Z', paths: ['/srv/documents'], tags: [] }] } }));
  await page.route('**/api/v1/jobs/*/backups/abc123/files?*', (route) => route.fulfill({ json: { path: '/', files: [] } }));
  await page.goto('/#/protection');
  const restore = async (id) => {
    const card = page.locator(`[data-job="${id}"]`);
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'Restore', exact: true }).click();
    return card;
  };
  const first = await restore('job-backup-docs');
  await first.getByRole('button', { name: 'Browse' }).click();
  await first.getByRole('button', { name: 'Restore everything…' }).click();
  const run = { id: 'r1', jobId: 'job-backup-docs', status: 'ok', startedAt: '2026-01-01T00:00:00Z', trigger: 'manual' };
  const held = await holdResponse(page, '**/backups/abc123/restore', { run, targetDir: '/srv/restored' });
  await first.locator('form button[type="submit"]').click();
  await held.started;
  const other = await restore('job-two');
  const panel = other.getByRole('region', { name: 'Restore from Second backup' });
  await expect(panel).toBeVisible();
  await held.finish();
  await expect(panel).toBeVisible();
});

test('a password set late leaves the other account’s form open', async ({ page }) => {
  const account = (name) => ({ name, role: 'viewer', createdAt: '2026-01-01T00:00:00Z' });
  await page.route('**/api/v1/accounts', (route) => route.fulfill({ json: { accounts: ['admin', 'ann', 'ben'].map(account) } }));
  await page.goto('/#/system/access');
  const open = async (name) => {
    await page.getByRole('button', { name: `Actions for ${name}`, exact: true }).click();
    await page.getByRole('menuitem', { name: /password/i }).click();
    return page.getByRole('form', { name: `Set a password for ${name}` });
  };
  const ann = await open('ann');
  await ann.locator('input[type="password"]').first().fill('long-password-1');
  await ann.locator('input[type="password"]').last().fill('long-password-1');
  const held = await holdResponse(page, '**/accounts/ann/password', {});
  await ann.getByRole('button', { name: 'Save password' }).click();
  await page.getByRole('button', { name: 'Set password', exact: true }).click();
  await held.started;
  const ben = await open('ben');
  await discard(page);
  const field = ben.locator('input[type="password"]').first();
  await field.fill('typed-meanwhile');
  await held.finish();
  await expect(field).toHaveValue('typed-meanwhile');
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

test('a destination saved late leaves the other destination’s form open', async ({ page }) => {
  const route = (id) => ({ id, name: id, kind: 'ntfy', enabled: true, endpoint: 'https://example.com/' + id, minLevel: 'warning', hasSecret: false });
  await page.route('**/api/v1/alerts', (r) => r.fulfill({ json: { active: [], routes: [route('one'), route('two')], settings: { remindHours: 24, limits: {} } } }));
  await page.goto('/#/system/alerts');
  const edit = async (name) => {
    const card = page.locator('li.card').filter({ has: page.locator('.card-title', { hasText: new RegExp(`^${name}$`) }) });
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'Edit', exact: true }).click();
  };
  await edit('one');
  const field = page.getByLabel('Name', { exact: true });
  await field.fill('first');
  const held = await holdResponse(page, '**/api/v1/alerts/routes', {});
  await page.getByText('Save destination').click();
  await held.started;
  await edit('two');
  await discard(page);
  await expect(field).toHaveValue('two');
  await held.finish();
  await expect(field).toHaveValue('two');
});

test('a late stop does not put the old operation into the next plan', async ({ page }) => {
  await page.goto('/#/storage');
  const scrub = async () => {
    await page.locator('li[data-pool="tank"]').getByRole('button', { name: /^Actions for/ }).click();
    await page.getByRole('menuitem', { name: /^Scrub/ }).click();
    return page.getByRole('dialog');
  };
  const operation = { id: 'op-old', status: 'running', summary: 'Old scrub', stepIndex: 1, stepCount: 1 };
  await page.route('**/api/v1/storage/execute', (route) => route.fulfill({ json: { operation } }));
  await page.route('**/api/v1/storage/operations/op-old', (route) => route.fulfill({ json: operation }));
  const dialog = await scrub();
  await dialog.getByRole('button', { name: 'Go ahead' }).click();
  const held = await holdResponse(page, '**/storage/operations/op-old/stop', { ...operation, status: 'stopped' });
  await dialog.getByRole('button', { name: 'Stop', exact: true }).click();
  await held.started;
  await dialog.getByRole('button', { name: 'Close', exact: true }).click();
  await scrub();
  await expect(dialog.getByRole('button', { name: 'Go ahead' })).toBeVisible();
  await held.finish();
  await expect(dialog.getByRole('button', { name: 'Go ahead' })).toBeVisible();
});

test('a late stop of a folder move does not reach the next plan', async ({ page }) => {
  const rule = (id, path) => ({ id, revision: 1, state: 'draft', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T00:00:00Z',
    rule: { clientPath: path, primary: { directories: ['/mnt/fast' + path], reserveBytes: 0 }, direction: 'off' } });
  await page.route('**/api/v1/storage/folders', (route) => route.fulfill({ json: { rules: [rule('pl_a', '/srv/aaa')], budgets: [] } }));
  const operation = { id: 'op-old', status: 'running', summary: 'Old move', stepIndex: 1, stepCount: 1 };
  await page.route('**/api/v1/storage/plan', (route) => route.fulfill({ json: { planId: 'p1', summary: 'Start the rule', steps: [], confirmPhrase: 'GO', expiresAt: '2099-01-01T00:00:00Z', destructive: false } }));
  await page.route('**/api/v1/storage/execute', (route) => route.fulfill({ json: { operation } }));
  await page.route('**/api/v1/storage/operations/op-old', (route) => route.fulfill({ json: operation }));
  await page.goto('/#/storage/folders');
  const activate = async () => {
    const card = page.locator('[data-rule]').filter({ hasText: '/srv/aaa' });
    await card.getByRole('button', { name: 'Activate', exact: true }).click();
    return page.getByRole('dialog');
  };
  const dialog = await activate();
  await dialog.getByRole('button', { name: 'Go ahead' }).click();
  const held = await holdResponse(page, '**/storage/operations/op-old/stop', { ...operation, status: 'stopped' });
  await dialog.getByRole('button', { name: 'Stop', exact: true }).click();
  await held.started;
  await dialog.getByRole('button', { name: 'Close', exact: true }).click();
  await activate();
  await expect(dialog.getByRole('button', { name: 'Go ahead' })).toBeVisible();
  await held.finish();
  await expect(dialog.getByRole('button', { name: 'Go ahead' })).toBeVisible();
});

test('a folder rule saved late leaves the next new rule open', async ({ page }) => {
  const release = Promise.withResolvers();
  const sent = Promise.withResolvers();
  await page.route('**/api/v1/storage/folders', async (route) => {
    if (route.request().method() !== 'POST') return route.fallback();
    sent.resolve(route.request());
    await release.promise;
    await route.fulfill({ json: { id: 'pl_x' } });
  });
  await page.goto('/#/storage/folders');
  const errors = [];
  page.on('pageerror', (e) => errors.push(e.message));
  const open = page.getByRole('button', { name: 'New folder rule' });
  await open.click();
  const folder = page.getByLabel('Folder', { exact: true });
  await folder.fill('/srv/one');
  await page.getByLabel('Fast folder', { exact: true }).fill('/mnt/fast/one');
  await page.getByRole('button', { name: 'Save draft' }).click();
  const request = await sent.promise;
  await page.locator('form').getByText('Cancel', { exact: true }).click();
  await discard(page);
  await open.click();
  await expect(folder).toBeVisible();
  const done = page.waitForResponse((r) => r.request() === request);
  release.resolve();
  await done;
  await expect(page.getByText('Draft saved for /srv/one')).toBeVisible();
  await expect(folder).toBeEnabled();
  await expect(folder).toHaveValue('');
  expect(errors).toEqual([]);
});
