import { test, expect } from '@playwright/test';

// System > Accounts > People: single sign-on users and local password accounts
// in one list. The dev server has no single sign-on users, so the session and
// /api/v1/sso-users are stubbed; local accounts come from the dev server.

const me = 'owner.with.a-long-address@example.com';
const iso = (daysAgo) => new Date(Date.now() - daysAgo * 864e5).toISOString().replace(/\.\d+Z$/, 'Z');

function seed() {
  return [
    { id: 1, name: me, role: 'admin', firstSignIn: iso(40), lastSignIn: iso(0), blocked: false, sessions: 2, apps: 0 },
    { id: 2, name: 'second.admin@example.com', role: 'admin', firstSignIn: iso(30), lastSignIn: iso(3), blocked: false, sessions: 1, apps: 0 },
    { id: 3, name: 'grandpa@example.com', role: 'viewer', firstSignIn: iso(20), lastSignIn: iso(12), blocked: false, sessions: 0, apps: 0 },
    { id: 4, name: 'kid@example.com', role: 'member', firstSignIn: iso(9), lastSignIn: iso(1), blocked: false, sessions: 1, apps: 0 },
    { id: 5, name: 'old.roommate@example.com', role: 'viewer', firstSignIn: iso(90), lastSignIn: iso(45), blocked: true, blockedAt: iso(5), sessions: 0, apps: 0 },
  ];
}

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

// Pretend this browser signed in through Pocket ID, and serve a stateful
// single sign-on list whose actions are recorded.
async function stubSSO(page, { users = seed(), passwordDisabled = false, accounts = null, apps = null, failBlock = false } = {}) {
  const calls = [];
  await page.route('**/api/v1/session', async (route) => {
    const res = await route.fetch();
    const body = await res.json();
    Object.assign(body, { authMethod: 'oidc', actor: me, role: 'admin', oidcEnabled: true, oidcName: 'Pocket ID', passwordDisabled });
    await route.fulfill({ response: res, json: body });
  });
  await page.route('**/api/v1/sso-users**', async (route) => {
    const req = route.request();
    const m = /\/api\/v1\/sso-users\/(\d+)\/(sign-out|block|unblock)$/.exec(new URL(req.url()).pathname);
    if (req.method() === 'GET' && !m) return route.fulfill({ json: { users } });
    if (req.method() !== 'POST' || !m) return route.fallback();
    const [, id, verb] = m;
    calls.push(`${verb} ${id}`);
    if (verb === 'block' && failBlock) {
      return route.fulfill({ status: 500, contentType: 'application/problem+json', json: { title: 'Internal Server Error', status: 500, detail: 'database is locked' } });
    }
    const u = users.find((x) => String(x.id) === id);
    if (verb === 'block') Object.assign(u, { blocked: true, blockedAt: iso(0), sessions: 0 });
    if (verb === 'unblock') Object.assign(u, { blocked: false, blockedAt: undefined });
    if (verb === 'sign-out') u.sessions = u.name === me ? 1 : 0;
    return route.fulfill({ json: { ok: true } });
  });
  if (accounts) {
    await page.route('**/api/v1/accounts', (route) =>
      route.request().method() === 'GET' ? route.fulfill({ json: { accounts } }) : route.fallback());
  }
  if (apps) await page.route('**/api/v1/oauth/apps', (route) => route.fulfill({ json: { apps } }));
  return calls;
}

async function openAccounts(page) {
  await page.goto('/#/system/access');
  await page.reload();
  await expect(page.getByRole('heading', { name: 'People' })).toBeVisible();
}

const person = (page, name) => page.locator(`ul.people > li.row[data-person="${name}"]`);
const dialog = (page) => page.getByRole('alertdialog');

for (const width of [390, 1440]) {
  test(`People lists single sign-on users and password accounts at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    // Other specs add password accounts to the shared dev server; list just its own.
    await stubSSO(page, { accounts: [{ name: 'admin', role: 'admin', createdAt: iso(100), updatedAt: iso(100) }] });
    await openAccounts(page);

    const rows = page.locator('ul.people > li.row');
    // You first, the blocked last, the password account "admin" among them.
    await expect(rows).toHaveCount(6);
    await expect(rows.first().locator('.row-title')).toHaveText(`${me}you`);
    await expect(rows.last().locator('.row-title')).toHaveText('old.roommate@example.com');
    await expect(person(page, 'admin')).toContainText('Password');
    await expect(person(page, 'grandpa@example.com')).toContainText('Viewer');
    await expect(person(page, 'grandpa@example.com')).toContainText('Pocket ID');
    await expect(person(page, 'kid@example.com')).toContainText('Member');
    await expect(page.locator('ul.people .badge', { hasText: 'Blocked' })).toHaveCount(1);
    await expect(person(page, 'old.roommate@example.com').getByText('Blocked', { exact: true })).toBeVisible();
    await expect(page.getByText('No accounts yet')).toHaveCount(0);
    // The signed-in admin's own password card is gone: there is no password here.
    await expect(page.getByRole('heading', { name: 'Your password' })).toHaveCount(0);
    // Password sign-in is on, so a local account can still be made.
    await expect(page.getByRole('button', { name: 'New account', exact: true })).toBeVisible();

    // The whole address stays readable on a phone.
    const title = rows.first().locator('.row-title');
    expect(await title.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);

    // Opened: first sign-in, browsers and apps.
    await page.getByRole('button', { name: 'Open second.admin@example.com' }).click();
    const detail = person(page, 'second.admin@example.com').locator('.row-detail');
    await expect(detail).toContainText('First sign-in');
    await expect(detail).toContainText('1 signed in now');
    // The role is on the line already: the opened row does not say it again or explain it.
    await expect(detail).not.toContainText('Role');
    await expect(detail).not.toContainText('can change everything');
    await expect(detail).not.toContainText('Set by the');
  });
}

test('block asks first, calls the server and shows the badge; unblock takes it away', async ({ page }) => {
  await signIn(page);
  const calls = await stubSSO(page);
  await openAccounts(page);
  const row = person(page, 'second.admin@example.com');
  await expect(row.locator('.badge')).toHaveCount(0);

  await row.getByRole('button', { name: 'Actions for second.admin@example.com' }).click();
  const menu = page.getByRole('menu');
  await expect(menu.getByRole('menuitem')).toHaveText(['Sign out everywhere', 'Block']);
  await menu.getByRole('menuitem', { name: 'Block' }).click();
  await expect(dialog(page)).toContainText('Block second.admin@example.com?');
  await expect(dialog(page)).toContainText('this server only');
  await expect(dialog(page)).toContainText('does not remove them from Pocket ID');
  // Cancel does nothing.
  await dialog(page).getByRole('button', { name: 'Cancel' }).click();
  expect(calls).toEqual([]);

  await row.getByRole('button', { name: 'Actions for second.admin@example.com' }).click();
  await page.getByRole('menuitem', { name: 'Block' }).click();
  await dialog(page).getByRole('button', { name: 'Block', exact: true }).click();
  await expect(row.getByText('Blocked', { exact: true })).toBeVisible();
  expect(calls).toEqual(['block 2']);
  await expect(page.locator('.toast').last()).toContainText('Blocked second.admin@example.com.');
  // The blocked sort last.
  await expect(page.locator('ul.people > li.row').last()).toHaveAttribute('data-person', 'second.admin@example.com');

  await row.getByRole('button', { name: 'Actions for second.admin@example.com' }).click();
  await expect(page.getByRole('menu').getByRole('menuitem')).toHaveText(['Unblock']);
  await page.getByRole('menuitem', { name: 'Unblock' }).click();
  await expect(dialog(page)).toContainText('They can sign in with Pocket ID again');
  await dialog(page).getByRole('button', { name: 'Unblock' }).click();
  await expect(row.locator('.badge')).toHaveCount(0);
  expect(calls).toEqual(['block 2', 'unblock 2']);

  // Sign out everywhere: not red, plain words, the list refreshes.
  await row.getByRole('button', { name: 'Actions for second.admin@example.com' }).click();
  await page.getByRole('menuitem', { name: 'Sign out everywhere' }).click();
  await expect(dialog(page)).toContainText('can sign in again with Pocket ID');
  await dialog(page).getByRole('button', { name: 'Sign out', exact: true }).click();
  await expect(page.locator('.toast').last()).toContainText('Signed out second.admin@example.com everywhere.');
  expect(calls).toEqual(['block 2', 'unblock 2', 'sign-out 2']);
});

test('your own row offers only signing out your other browsers, never Block', async ({ page }) => {
  await signIn(page);
  const calls = await stubSSO(page);
  await openAccounts(page);
  const row = person(page, me);
  await expect(row.locator('.you')).toHaveText('you');
  await row.getByRole('button', { name: `Actions for ${me}` }).click();
  await expect(page.getByRole('menu').getByRole('menuitem')).toHaveText(['Sign out other browsers']);
  await page.getByRole('menuitem', { name: 'Sign out other browsers' }).click();
  const d = dialog(page);
  await expect(d).toContainText('assistants you approved are disconnected');
  await expect(d).toContainText('alerts stop');
  await expect(d).toContainText('This browser stays signed in');
  await d.getByRole('button', { name: 'Sign out other browsers' }).click();
  await expect(page.locator('.toast').last()).toContainText('Signed out your other browsers.');
  expect(calls).toEqual(['sign-out 1']);
  // Still here.
  await expect(page.getByRole('heading', { name: 'People' })).toBeVisible();
});

test('a failed block shows the error and leaves the row as it was', async ({ page }) => {
  await signIn(page);
  const calls = await stubSSO(page, { failBlock: true });
  await openAccounts(page);
  const row = person(page, 'grandpa@example.com');
  await row.getByRole('button', { name: 'Actions for grandpa@example.com' }).click();
  await page.getByRole('menuitem', { name: 'Block' }).click();
  await dialog(page).getByRole('button', { name: 'Block', exact: true }).click();
  await expect(page.getByRole('alert').filter({ hasText: 'database is locked' })).toBeVisible();
  expect(calls).toEqual(['block 3']);
  await expect(row.locator('.badge')).toHaveCount(0);
});

for (const width of [390, 1440]) {
  test(`password sign-in off: you are listed, no note, no New account at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await signIn(page);
    await stubSSO(page, { users: [seed()[0]], passwordDisabled: true, accounts: [], apps: [] });
    await openAccounts(page);
    await expect(page.locator('ul.people > li.row')).toHaveCount(1);
    await expect(person(page, me)).toContainText('Admin');
    await expect(person(page, me)).toContainText('Pocket ID');
    await expect(page.getByText(/People sign in with/)).toHaveCount(0);
    await expect(page.getByText('No accounts yet')).toHaveCount(0);
    await expect(page.getByText(/Password sign-in is off\. Only single sign-on/)).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'New account' })).toHaveCount(0);
    await expect(page.locator('.notice')).toHaveCount(0);
    // Connected apps: one word, no box.
    await expect(page.getByRole('region', { name: 'Connected apps' })).toContainText('None.');
    await expect(page.getByText(/Apps you approve/)).toHaveCount(0);
    await expect(page.locator('.card.empty')).toHaveCount(0);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  });
}

test('password sign-in off: a password account says so on its line, once', async ({ page }) => {
  await signIn(page);
  await stubSSO(page, { users: [seed()[0]], passwordDisabled: true });
  await openAccounts(page);
  const admin = person(page, 'admin');
  await expect(admin).toContainText('Password, turned off');
  await expect(page.getByText(/cannot sign in/)).toHaveCount(0);
  // Nothing more to say about it than its line: no chevron.
  await expect(admin.locator('.row-toggle')).toHaveCount(0);
});

test('before the server recorded your sign-in, you are still listed', async ({ page }) => {
  await signIn(page);
  await stubSSO(page, { users: [], passwordDisabled: true, accounts: [], apps: [] });
  await openAccounts(page);
  const row = person(page, me);
  await expect(row).toContainText('Admin');
  await expect(row).toContainText('Signed in now');
  await expect(page.getByText('No accounts yet')).toHaveCount(0);
  // No record, so nothing to open and nothing to act on.
  await expect(row.locator('.row-toggle')).toHaveCount(0);
  await expect(row.getByRole('button', { name: `Actions for ${me}` })).toHaveCount(0);
});

test('a viewer sees no People list and never asks for single sign-on users', async ({ page }) => {
  await signIn(page);
  const viewer = { name: 'people_viewer', password: 'people-viewer-pass', role: 'viewer' };
  expect((await page.request.post('/api/v1/accounts', { data: viewer })).ok()).toBe(true);
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  const asked = [];
  page.on('request', (r) => { if (r.url().includes('/api/v1/sso-users')) asked.push(r.url()); });
  await page.getByLabel('Name', { exact: true }).fill(viewer.name);
  await page.getByLabel('Password', { exact: true }).fill(viewer.password);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
  await page.goto('/#/system/access');
  await expect(page.getByRole('heading', { name: 'Your password' })).toBeVisible();
  await expect(page.getByRole('heading', { name: 'People' })).toHaveCount(0);
  await expect(page.getByRole('heading', { name: 'Connected apps' })).toHaveCount(0);
  await expect(page.getByRole('button', { name: /Actions for/ })).toHaveCount(0);
  await page.reload();
  await expect(page.getByRole('heading', { name: 'Your password' })).toBeVisible();
  expect(asked).toEqual([]);
});
