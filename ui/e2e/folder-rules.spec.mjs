import { test, expect } from '@playwright/test';

// Saved folder placement rules are drafts: saving, editing, previewing, and
// deleting them must never look like storage changed. Rules created here are
// cleaned up so other specs see an untouched demo.

const row = (page, path) => page.locator('[data-rule]').filter({ hasText: path });

// A card leads with one action; the rest sit in its More menu.
async function act(card, name) {
  const b = card.getByRole('button', { name, exact: true });
  if (!(await b.isVisible())) await card.locator('summary').click();
  await b.click();
}

async function signIn(page) {
  await page.goto('/');
  if (await page.getByLabel('Password', { exact: true }).count()) {
    await page.getByLabel('Password', { exact: true }).fill('dev-password');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  }
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

async function openFolders(page) {
  await page.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
  await page.getByRole('tab', { name: 'Folders', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Folder rules' })).toBeVisible();
}

async function createRule(page, clientPath) {
  await page.getByRole('button', { name: 'New folder rule' }).click();
  await page.getByLabel('Folder', { exact: true }).fill(clientPath);
  await page.getByLabel('Move to slow storage when finished').check();
  await page.getByLabel('Fast folder', { exact: true }).fill('/mnt/fast/imports');
  await page.getByLabel('Slow folder', { exact: true }).fill('/mnt/archive/imports');
  await page.getByRole('button', { name: 'Save draft' }).click();
  await expect(row(page, clientPath)).toBeVisible();
}

async function deleteRule(page, clientPath) {
  await act(row(page, clientPath), 'Delete');
  const dialog = page.getByRole('alertdialog');
  await expect(dialog).toBeVisible();
  await act(dialog, 'Delete');
  await expect(row(page, clientPath)).toHaveCount(0);
}

const ruleBody = {
  clientPath: '/srv/imports',
  primary: { directories: ['/mnt/fast/imports'], reserveBytes: 16 * 1024 ** 3 },
  secondary: { directories: ['/mnt/archive/imports'], reserveBytes: 16 * 1024 ** 3 },
  direction: 'to_secondary',
};

test('a draft folder rule saves, edits, previews, conflicts, and deletes at 1366px', async ({ page }) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.setViewportSize({ width: 1366, height: 900 });
  await signIn(page);
  await openFolders(page);

  await createRule(page, '/srv/imports');
  const r = row(page, '/srv/imports');
  await expect(r).toContainText('when finished');
  await expect(r).toContainText('Draft');
  await expect(r).toContainText('keeps 16 GiB free');

  // A second tab opens the edit form while the rule is still at its first
  // revision; this tab's save then leaves that form one revision behind.
  const page2 = await page.context().newPage();
  await page2.setViewportSize({ width: 1366, height: 900 });
  await signIn(page2);
  await openFolders(page2);
  await act(row(page2, '/srv/imports'), 'Edit');

  // Editing reads the saved rule back into the form.
  await act(r, 'Edit');
  await expect(page.getByLabel('Folder', { exact: true })).toHaveValue('/srv/imports');
  await expect(page.locator('form').getByText('/mnt/fast/imports')).toBeVisible();
  await page.getByLabel('Keep free on fast').fill('8');
  await page.getByRole('button', { name: 'Save draft' }).click();
  await expect(page.getByText(/updated/i).first()).toBeVisible();
  await expect(row(page, '/srv/imports')).toContainText('keeps 8.0 GiB free');

  // Preview opens the existing preview form prefilled; in the demo it honestly
  // says it cannot scan, and nothing on disk changed.
  await act(row(page, '/srv/imports'), 'Preview');
  await expect(page.getByLabel('Client path')).toHaveValue('/srv/imports');
  await page.getByRole('button', { name: 'Run preview' }).click();
  await expect(page.getByText(/Demo mode cannot scan/)).toBeVisible();

  // The stale form gets a plain explanation, not a silent overwrite.
  await page2.getByRole('button', { name: 'Save draft' }).click();
  await expect(page2.getByRole('alert').first()).toContainText('changed since you read it');
  await page2.close();

  await deleteRule(page, '/srv/imports');
  expect(errors).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(1366);
});

for (const width of [390]) {
  test(`draft folder rules stay usable at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await openFolders(page);

    await createRule(page, '/srv/imports');
    await expect(row(page, '/srv/imports')).toContainText('Draft');
    expect(await page.evaluate(() => document.documentElement.scrollWidth), 'table').toBeLessThanOrEqual(width);

    await act(row(page, '/srv/imports'), 'Edit');
    expect(await page.evaluate(() => document.documentElement.scrollWidth), 'form').toBeLessThanOrEqual(width);
    await page.getByRole('button', { name: 'Cancel' }).click();

    await deleteRule(page, '/srv/imports');
  });
}

test('a viewer reads folder rules without any actions', async ({ page, browser }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  await signIn(page);
  const viewer = { name: 'folders_viewer', password: 'folders-viewer-pass', role: 'viewer' };
  expect((await page.request.post('/api/v1/accounts', { data: viewer })).ok()).toBe(true);
  const created = await page.request.post('/api/v1/storage/folders', { data: ruleBody });
  expect(created.ok()).toBe(true);
  const record = await created.json();

  const context = await browser.newContext({ viewport: { width: 1366, height: 900 } });
  const v = await context.newPage();
  await v.goto('/');
  await v.getByLabel('Account Name').fill(viewer.name);
  await v.getByLabel('Password', { exact: true }).fill(viewer.password);
  await v.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(v.getByRole('heading', { name: 'Overview' })).toBeVisible();
  await openFolders(v);
  await expect(row(v, '/srv/imports')).toContainText('Draft');
  await expect(v.getByRole('button', { name: 'New folder rule' })).toHaveCount(0);
  await expect(v.getByRole('button', { name: /^(Edit|Delete|Preview|Activate)$/, includeHidden: true })).toHaveCount(0);
  await context.close();

  const url = `/api/v1/storage/folders/${record.id}?revision=${record.revision}`;
  expect((await page.request.delete(url)).ok()).toBe(true);
});

// The cards read each side's fullness from a preview plan of the saved rule:
// the only place the machine reports free space under a side's directories.
// The demo machine cannot scan, so these rows are mocked — one active rule
// with both sides scanned and one waiting, one draft whose preview found
// nothing, which must show no meter rather than a zero.
const fullnessRule = {
  id: 'pl_imports',
  revision: 3,
  state: 'active',
  rule: {
    clientPath: '/srv/imports',
    primary: { directories: ['/mnt/fast/imports'], reserveBytes: 16 * 1024 ** 3 },
    secondary: { directories: ['/mnt/archive/imports'], reserveBytes: 16 * 1024 ** 3 },
    direction: 'to_secondary',
  },
  createdAt: '2026-12-14T00:00:00Z',
  updatedAt: '2026-12-14T01:00:00Z',
};

const draftRule = {
  id: 'pl_photos',
  revision: 1,
  state: 'draft',
  rule: {
    clientPath: '/srv/photos',
    primary: { directories: ['/mnt/fast/photos'], reserveBytes: 8 * 1024 ** 3 },
    direction: 'off',
  },
  createdAt: '2026-12-14T00:00:00Z',
  updatedAt: '2026-12-14T00:00:00Z',
};

const GiB = 1024 ** 3;
const previewsByPath = {
  '/srv/imports': {
    complete: true,
    nextWrite: 'secondary',
    eligibleFiles: 340,
    eligibleBytes: 12 * GiB,
    emptyDirectories: 0,
    blockers: [],
    skipped: [],
    branches: [
      { directory: '/mnt/fast/imports', tier: 'primary', identity: 'uuid:fast', redundancy: 'unknown', freeBytes: 410 * GiB, files: 1200, logicalBytes: 520 * GiB },
      { directory: '/mnt/archive/imports', tier: 'secondary', identity: 'uuid:slow', redundancy: 'unknown', freeBytes: 10 * GiB, files: 800, logicalBytes: 200 * GiB },
    ],
  },
  '/srv/photos': {
    complete: true,
    nextWrite: 'blocked',
    eligibleFiles: 0,
    eligibleBytes: 0,
    emptyDirectories: 0,
    blockers: [{ code: 'demo_no_filesystem', count: 1, examples: [] }],
    skipped: [],
    branches: [],
  },
};

for (const width of [390, 1366]) {
  test(`folder cards show how full each side is at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await page.route('**/api/v1/storage/folders', (route) =>
      route.request().method() === 'GET'
        ? route.fulfill({ contentType: 'application/json', body: JSON.stringify({ rules: [fullnessRule, draftRule], budgets: [] }) })
        : route.continue(),
    );
    await page.route('**/api/v1/storage/plan', (route) => {
      const body = route.request().postDataJSON();
      const placement = previewsByPath[body?.placement?.proposed?.clientPath] ?? previewsByPath['/srv/photos'];
      return route.fulfill({ contentType: 'application/json', body: JSON.stringify({ placement }) });
    });
    await signIn(page);
    if (width < 600) await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await openFolders(page);

    const r = row(page, '/srv/imports');
    // One meter per side: the fast side is well clear of its keep-free
    // amount, the slow side is below its own and reads red.
    await expect(r.locator('.meter')).toHaveCount(2);
    await expect(r.locator('.meter.bad')).toHaveCount(1);
    await expect(r.locator('[role="meter"]').first()).toHaveAttribute('aria-valuenow', '56');
    await expect(r).toContainText('410 GiB free of 930 GiB');
    await expect(r).toContainText('10 GiB free of 210 GiB');
    // The preview says 12 GiB is waiting to move; the arrow says so.
    await expect(r.locator('.arrow')).toContainText('12 GiB waiting');

    // The draft's preview scanned nothing: no meter, no zero.
    const d = row(page, '/srv/photos');
    await expect(d.locator('.meter')).toHaveCount(0);
    await expect(d).not.toContainText('free of');

    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  });
}
