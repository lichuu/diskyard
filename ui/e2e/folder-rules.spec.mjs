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
  await expect(page.getByRole('heading', { name: 'Recovery Readiness' })).toBeVisible();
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
  await expect(v.getByRole('heading', { name: 'Recovery Readiness' })).toBeVisible();
  await openFolders(v);
  await expect(row(v, '/srv/imports')).toContainText('Draft');
  await expect(v.getByRole('button', { name: 'New folder rule' })).toHaveCount(0);
  await expect(v.getByRole('button', { name: /^(Edit|Delete|Preview|Activate)$/, includeHidden: true })).toHaveCount(0);
  await context.close();

  const url = `/api/v1/storage/folders/${record.id}?revision=${record.revision}`;
  expect((await page.request.delete(url)).ok()).toBe(true);
});
