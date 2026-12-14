import { test, expect } from '@playwright/test';

// Activating a saved folder rule from the Folders tab: the dialog plans the
// saved rule itself (the UI never sends a rule body), always takes the typed
// phrase even though nothing is destroyed, and the operation runs on the
// demo machine, which honestly cannot mount anything — so the run ends in
// failure and the rule stays a draft. Rules created here are cleaned up so
// other specs see an untouched demo.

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

// Both branches live on demo-machine storage the activation plan can resolve:
// /mnt/tank is the ZFS pool, /mnt/disk1 a mergerfs member.
const ruleBody = {
  clientPath: '/srv/imports',
  primary: { directories: ['/mnt/tank/imports'], reserveBytes: 16 * 1024 ** 3 },
  secondary: { directories: ['/mnt/disk1/imports'], reserveBytes: 16 * 1024 ** 3 },
  direction: 'to_secondary',
};

test('a draft folder rule activates from the Folders tab at 1366px', async ({ page }) => {
  const errors = [];
  page.on('pageerror', (error) => errors.push(error.message));
  await page.setViewportSize({ width: 1366, height: 900 });
  await signIn(page);
  const created = await page.request.post('/api/v1/storage/folders', { data: ruleBody });
  expect(created.ok()).toBe(true);
  const record = await created.json();

  await openFolders(page);
  const r = row(page, '/srv/imports');
  await expect(r).toContainText('Draft');

  // The draft row offers Activate; the dialog plans the saved rule itself.
  await act(r, 'Activate');
  const dialog = page.getByRole('dialog');
  await expect(dialog).toBeVisible();
  // Activation erases nothing: a plain dialog (not an alertdialog) that
  // says what it does in one sentence, with no phrase to type. The exact
  // steps and paths are one click away, not in the way.
  await expect(dialog).toContainText('Start using fast and slow storage for /srv/imports');
  await expect(dialog.getByText('Erases data')).toHaveCount(0);
  await expect(dialog.getByRole('textbox')).toHaveCount(0);
  await dialog.getByText(/Show the \d+ steps/).click();
  await expect(dialog).toContainText('/mnt/tank/imports');
  await expect(dialog).toContainText('/mnt/disk1/imports');
  const execute = dialog.getByRole('button', { name: 'Go ahead' });
  await expect(execute).toBeEnabled();

  // Executing starts the operation; the dialog follows it on the server.
  await execute.click();
  await expect(
    dialog.getByText(/Working on it|This did not finish|Done/).first(),
  ).toBeVisible();
  // The demo machine mounts nothing, so the activation honestly fails…
  await expect(dialog).toContainText('the demo machine mounts nothing', { timeout: 20000 });
  // …and the rule is still a draft: nothing was recorded active.
  await dialog.getByRole('button', { name: 'Close' }).click();
  await expect(r).toContainText('Draft');
  await expect(r.getByRole('button', { name: 'Activate' })).toBeVisible();

  expect(errors).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(1366);

  const url = `/api/v1/storage/folders/${record.id}?revision=${record.revision}`;
  expect((await page.request.delete(url)).ok()).toBe(true);
});

test('the activation dialog stays usable at 390px', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 850 });
  await signIn(page);
  await page.getByRole('button', { name: 'Menu', exact: true }).click();
  const created = await page.request.post('/api/v1/storage/folders', { data: ruleBody });
  expect(created.ok()).toBe(true);
  const record = await created.json();

  await openFolders(page);
  await act(row(page, '/srv/imports'), 'Activate');
  const dialog = page.getByRole('dialog');
  await expect(dialog).toBeVisible();
  expect(
    await page.evaluate(() => document.documentElement.scrollWidth),
    'dialog',
  ).toBeLessThanOrEqual(390);

  await expect(dialog.getByRole('button', { name: 'Go ahead' })).toBeVisible();
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(dialog).toHaveCount(0);

  const url = `/api/v1/storage/folders/${record.id}?revision=${record.revision}`;
  expect((await page.request.delete(url)).ok()).toBe(true);
});