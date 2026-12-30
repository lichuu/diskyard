import { test, expect, holdResponse } from './test.mjs';

// The Snapshots tab of Protection reads one list per share. Only that tab
// asks for them, and what it shows follows every change.

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

const isList = (url) => /^\/api\/v1\/shares\/[^/]+\/snapshots$/.test(url.pathname);
const tab = (page, name) => page.locator('.subtab').filter({ hasText: name });
const cards = (page, share) => page.getByRole('region', { name: `Snapshots of ${share}`, exact: true }).locator('li[data-snapshot]');
const snap = (share, name, day) => ({ name, share, backend: 'zfs', dataset: `tank/${share}`, createdAt: `2026-12-${day}T03:00:00Z`, usedBytes: 1 << 20 });

// A host with the snapshots in `state`, and the lists asked for so far.
// Lists wait while `state.gate` is set; `state.report` stands in for the report.
async function fakeHost(page, state) {
  const seen = { lists: 0, now: 0, most: 0 };
  await page.route('**/api/v1/shares', async (route) => {
    if (route.request().method() !== 'GET') return route.fallback();
    const res = await route.fetch();
    const body = await res.json();
    const shares = Object.keys(state.snaps).map((name, i) => ({ ...body.shares[0], id: `sh_test${i}`, name, path: `/srv/${name}` }));
    await route.fulfill({ response: res, json: { ...body, shares } });
  });
  await page.route('**/api/v1/recovery/readiness', async (route) => {
    if (state.report) return state.report(route);
    const shares = Object.entries(state.snaps).map(([name, list]) => ({ name, path: `/srv/${name}`, snapshotCount: list.length, status: 'warning', backedUp: false }));
    await route.fulfill({ json: { overallStatus: 'warning', poolHealthSummary: '', hasConfigBackup: true, shares } });
  });
  await page.route(isList, async (route) => {
    if (route.request().method() !== 'GET') return route.fallback();
    const list = state.snaps[decodeURIComponent(new URL(route.request().url()).pathname.split('/')[4])];
    seen.lists += 1;
    seen.most = Math.max(seen.most, ++seen.now);
    if (state.drop) await route.abort();
    else {
      await state.gate;
      await route.fulfill(list ? { json: { snapshots: list } } : { status: 404, json: { detail: 'share not found' } });
    }
    seen.now -= 1;
  });
  return seen;
}

// A live "jobs" event, and everything the page reads after it but the lists
// and the report.
let events = 0;
async function liveEvent(page) {
  const name = `manual_20261202-${String(++events).padStart(6, '0')}`;
  const read = Promise.all(['jobs', 'shares', 'cloud/remotes', 'storage', 'storage/folders'].map((path) =>
    page.waitForResponse((r) => r.url().endsWith(`/api/v1/${path}`) && r.request().method() === 'GET')));
  expect((await page.request.post('/api/v1/shares/documents/snapshots', { data: { snapName: name } })).ok()).toBe(true);
  await read;
  await page.request.delete(`/api/v1/shares/documents/snapshots/${name}`);
}

test('only the Snapshots tab asks for the lists', async ({ page }) => {
  const state = { snaps: { alpha: [snap('alpha', 'a1', '01'), snap('alpha', 'a2', '02')], beta: [snap('beta', 'b1', '03')] } };
  await signIn(page);
  const seen = await fakeHost(page, state);
  await page.goto('/#/protection');
  await expect(tab(page, 'Snapshots')).toHaveText('Snapshots (3)');
  state.snaps.beta = [];
  await liveEvent(page);
  await expect(tab(page, 'Snapshots')).toHaveText('Snapshots (2)');
  await tab(page, 'Cloud storage').click();
  state.snaps.beta = [snap('beta', 'b2', '04')];
  await liveEvent(page);
  await expect(tab(page, 'Snapshots')).toHaveText('Snapshots (3)');
  expect(seen.lists).toBe(0);

  // A click reads each list once, and says nothing about them before that.
  let open;
  state.gate = new Promise((r) => (open = r));
  await tab(page, 'Snapshots').click();
  await expect(page.locator('main').getByText('Loading…')).toBeVisible();
  await expect(page.getByText('No snapshots.')).toHaveCount(0);
  open();
  await expect(cards(page, 'alpha')).toHaveCount(2);
  await expect(cards(page, 'beta')).toHaveCount(1);
  expect(seen.lists).toBe(2);

  // Back again with nothing changed: no new request. With a change: the new list.
  await tab(page, 'Jobs').click();
  await tab(page, 'Snapshots').click();
  await expect(cards(page, 'alpha')).toHaveCount(2);
  expect(seen.lists).toBe(2);
  await tab(page, 'Jobs').click();
  state.snaps.alpha = [snap('alpha', 'a3', '05')];
  await liveEvent(page);
  await expect(tab(page, 'Snapshots')).toHaveText('Snapshots (2)');
  await tab(page, 'Snapshots').click();
  await expect(cards(page, 'alpha')).toHaveCount(1);
  await expect(cards(page, 'alpha')).toHaveAttribute('data-snapshot', 'a3');

  // A link or a reload opens on the lists too.
  await page.reload();
  await expect(cards(page, 'alpha')).toHaveCount(1);
  await expect(cards(page, 'beta')).toHaveCount(1);
  await expect(tab(page, 'Snapshots')).toHaveText('Snapshots (2)');
});

test('the number of snapshots is left out while it is not known', async ({ page }) => {
  let answer;
  const held = new Promise((r) => (answer = r));
  const state = { snaps: { alpha: [snap('alpha', 'a1', '01')] } };
  state.report = async (route) => {
    await held;
    await route.fulfill({ status: 500, json: { detail: 'database is locked' } });
  };
  await signIn(page);
  await fakeHost(page, state);
  await page.goto('/#/protection/snapshots');
  await expect(cards(page, 'alpha')).toHaveCount(1);
  await expect(tab(page, 'Snapshots')).toHaveText('Snapshots');
  const failed = page.waitForResponse((r) => r.url().endsWith('/api/v1/recovery/readiness') && r.status() === 500);
  answer();
  await failed;
  await expect(tab(page, 'Snapshots')).toHaveText('Snapshots');
  await tab(page, 'Jobs').click();
  await expect(tab(page, 'Snapshots')).toHaveText('Snapshots');
  state.report = null;
  await liveEvent(page);
  await expect(tab(page, 'Snapshots')).toHaveText('Snapshots (1)');
});

test('events during a reading of the lists make it read once more, and the newest wins', async ({ page }) => {
  const state = { snaps: { alpha: [snap('alpha', 'a1', '01')], beta: [], gone: [snap('gone', 'g1', '01')] } };
  await signIn(page);
  const seen = await fakeHost(page, state);
  await page.goto('/#/protection/snapshots');
  await expect(cards(page, 'alpha')).toHaveCount(1);
  await expect(cards(page, 'gone')).toHaveCount(1);
  await expect.poll(() => seen.now).toBe(0);
  seen.lists = seen.most = 0;

  let open;
  state.gate = new Promise((r) => (open = r));
  for (let i = 0; i < 4; i++) await liveEvent(page);
  await expect.poll(() => seen.now).toBeGreaterThan(0);
  // A share goes, one comes, and one gets a snapshot, all while the first reading waits.
  delete state.snaps.gone;
  state.snaps.fresh = [snap('fresh', 'f1', '06')];
  state.snaps.alpha = [snap('alpha', 'a1', '01'), snap('alpha', 'a2', '07')];
  await liveEvent(page);
  await expect(page.getByRole('region', { name: 'Snapshots of fresh' })).toBeVisible();
  open();
  await expect(cards(page, 'alpha')).toHaveCount(2);
  await expect(cards(page, 'fresh')).toHaveCount(1);
  await expect(page.getByRole('region', { name: 'Snapshots of gone' })).toHaveCount(0);
  await expect(tab(page, 'Snapshots')).toHaveText('Snapshots (3)');
  await expect.poll(() => seen.now).toBe(0);
  expect(seen.most).toBe(3);
  expect(seen.lists).toBe(6);

  // A dropped connection keeps the lists, and the next event reads them again.
  state.drop = true;
  seen.lists = 0;
  await liveEvent(page);
  await expect.poll(() => seen.lists).toBe(3);
  await expect.poll(() => seen.now).toBe(0);
  await expect(cards(page, 'alpha')).toHaveCount(2);
  await tab(page, 'Jobs').click();
  await liveEvent(page);
  await tab(page, 'Snapshots').click();
  await expect.poll(() => seen.lists).toBe(6);
  await expect(cards(page, 'alpha')).toHaveCount(2);
  state.drop = false;
  state.snaps.alpha = [];
  await liveEvent(page);
  await expect(cards(page, 'alpha')).toHaveCount(0);
});

test('the lists of many shares are read a few at a time', async ({ page }) => {
  const names = Array.from({ length: 60 }, (_, i) => `share-${i}`);
  await signIn(page);
  const seen = await fakeHost(page, { snaps: Object.fromEntries(names.map((n) => [n, [snap(n, 's1', '01')]])) });
  await page.goto('/#/protection/snapshots');
  await expect(page.locator('li[data-snapshot]')).toHaveCount(60);
  expect(seen.lists).toBe(60);
  expect(seen.most).toBeLessThanOrEqual(25);
});

test('taking, restoring from and deleting a snapshot keep the list and its number right', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/protection/snapshots');
  const media = cards(page, 'media');
  await expect(media.first()).toBeVisible();
  const before = await media.count();
  const total = async () => Number(/\((\d+)\)/.exec(await tab(page, 'Snapshots').textContent())?.[1] ?? -1);
  await expect.poll(total).toBe(await page.locator('li[data-snapshot]').count());
  const all = await total();

  await page.getByRole('button', { name: 'Take snapshot' }).click();
  const form = page.locator('form').filter({ hasText: 'Take a snapshot' });
  await form.getByRole('combobox').selectOption('media');
  await form.locator('summary').click();
  await form.getByLabel('Snapshot name').fill('manual_20261203-000001');
  await form.getByRole('button', { name: 'Take snapshot' }).click();
  await expect(media).toHaveCount(before + 1);
  await expect.poll(total).toBe(all + 1);

  const mine = page.locator('li[data-snapshot="manual_20261203-000001"]');
  await mine.getByRole('button', { name: 'Browse files' }).click();
  const files = page.getByRole('region', { name: 'Files in the snapshot' });
  await files.getByRole('button', { name: 'Restore', exact: true }).first().click();
  await page.getByRole('alertdialog').getByRole('button', { name: 'Restore', exact: true }).click();
  await expect(files.locator('.notice.ok')).toBeVisible();
  await expect(media).toHaveCount(before + 1);

  // The server sends no event for a deleted snapshot.
  await mine.locator('.more > summary').click();
  await mine.getByRole('button', { name: 'Delete', exact: true }).click();
  await page.getByRole('alertdialog').getByRole('button', { name: 'Delete', exact: true }).click();
  await expect(media).toHaveCount(before);
  await expect(files).toHaveCount(0);
  await expect.poll(total).toBe(all);
});

test('a late file list cannot change which snapshot Restore uses', async ({ page }) => {
  await signIn(page);
  await fakeHost(page, { snaps: { alpha: [snap('alpha', 'a1', '01')], beta: [snap('beta', 'b1', '02')] } });
  const listing = (name) => ({ files: [{ name, path: name, isDir: false, sizeBytes: 1 }] });
  const first = await holdResponse(page, '**/alpha/snapshots/a1/files', listing('first.txt'));
  await page.route('**/beta/snapshots/b1/files', (route) => route.fulfill({ json: listing('second.txt') }));
  await page.goto('/#/protection/snapshots');
  await cards(page, 'alpha').getByText('Browse files').click();
  await first.started;
  await cards(page, 'beta').getByText('Browse files').click();
  const files = page.getByRole('region', { name: 'Files in the snapshot' });
  await expect(files).toContainText('second.txt');
  await first.finish();
  await page.route('**/snapshots/*/restore', (route) => route.abort());
  await files.getByRole('button', { name: 'Restore', exact: true }).click();
  const sent = page.waitForRequest('**/snapshots/*/restore');
  await page.getByRole('alertdialog').getByRole('button', { name: 'Restore' }).click();
  const request = await sent;
  expect(new URL(request.url()).pathname).toBe('/api/v1/shares/beta/snapshots/b1/restore');
  expect(request.postDataJSON().path).toBe('second.txt');
});

for (const job of [false, true]) {
  test(`a live change cannot switch a new ${job ? 'job' : 'snapshot'} to another share`, async ({ page }) => {
    await signIn(page);
    const state = { snaps: { alpha: [], beta: [] } };
    await fakeHost(page, state);
    await page.goto(job ? '/#/protection' : '/#/protection/snapshots');
    await page.getByRole('button', { name: job ? 'New job' : 'Take snapshot' }).click();
    if (job) {
      const dialog = page.getByRole('dialog');
      await dialog.getByRole('button', { name: 'Snapshots', exact: true }).click();
      await dialog.getByRole('button', { name: /^Snapshot a share/ }).click();
    }
    const share = page.locator('form').getByRole('combobox', { name: 'Share' });
    await share.selectOption('beta');
    delete state.snaps.beta;
    await liveEvent(page);
    await expect(share.locator('option')).toHaveCount(1);
    await expect(share).toHaveValue('');
  });
}

test('refreshing the cloud accounts cannot redirect a new mirror', async ({ page }) => {
  await signIn(page);
  const remotes = [{ name: 'first', provider: 'b2' }, { name: 'second', provider: 'b2' }];
  await page.route('**/api/v1/cloud/remotes', (route) => route.fulfill({ json: { remotes } }));
  await page.goto('/#/protection');
  await page.getByRole('button', { name: 'New job' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByRole('button', { name: 'Backup', exact: true }).click();
  await dialog.getByRole('button', { name: /^Copy a share to cloud/ }).click();
  const remote = dialog.getByRole('combobox', { name: 'Cloud storage' });
  await remote.selectOption('second');
  remotes.pop();
  await liveEvent(page);
  await expect(remote.locator('option')).toHaveCount(1);
  await expect(remote).toHaveValue('');
});
