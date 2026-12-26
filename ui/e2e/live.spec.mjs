import { test, expect } from './test.mjs';

// The live connection: what changes on the server reaches a page that was
// hidden, cut off or signed out in the meantime. A test page always counts as
// visible, so hiding it is done by hand.

async function signIn(page) {
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.locator('.live-dot.ok').first()).toBeAttached();
}

async function open(page, hash) {
  await page.addInitScript(() => {
    let hidden = false;
    Object.defineProperty(document, 'hidden', { get: () => hidden });
    window.look = (visible) => {
      hidden = !visible;
      document.dispatchEvent(new Event('visibilitychange'));
    };
    window.live = [];
    const Real = window.EventSource;
    window.EventSource = class extends Real {
      constructor(...args) {
        super(...args);
        window.live.push(this);
      }
    };
  });
  await page.goto(hash);
  await signIn(page);
}

const openConnections = (page) => page.evaluate(() => window.live.filter((s) => s.readyState !== 2).length);
const look = (page, visible) => page.evaluate((v) => window.look(v), visible);
const shareRow = (page, name) => page.locator(`li[data-share="${name}"]`);

// Opens the editor of a share and returns its Description field.
async function editDescription(page) {
  await page.getByRole('button', { name: 'Actions for media', exact: true }).click();
  await page.getByRole('menuitem', { name: 'Edit', exact: true }).click();
  await page.locator('form details.section summary').filter({ hasText: 'Advanced' }).click();
  return page.getByLabel('Description', { exact: true });
}

// Another person's change, made past this page.
async function addShare(page, baseURL, name) {
  const headers = { Origin: baseURL };
  const { shares } = await (await page.request.get('/api/v1/shares')).json();
  const { path, smb } = shares.find((s) => s.name === 'media');
  const res = await page.request.post('/api/v1/shares', { headers, data: { name, path, comment: '', smb, nfs: { enabled: false } } });
  expect(res.ok(), await res.text()).toBe(true);
}

async function removeShare(page, baseURL, name) {
  await page.request.delete(`/api/v1/shares/${name}`, { headers: { Origin: baseURL } });
}

test('a hidden page holds no connection and is up to date again when shown', async ({ page, baseURL }) => {
  await open(page, '/#/shares');
  await expect(shareRow(page, 'media')).toBeVisible();
  expect(await openConnections(page)).toBe(1);

  const comment = await editDescription(page);
  await comment.fill('typed before leaving');
  await page.evaluate(() => window.scrollTo(0, 120));
  const scrolled = await page.evaluate(() => window.scrollY);

  await look(page, false);
  expect(await openConnections(page)).toBe(0);
  await addShare(page, baseURL, 'while-hidden');
  try {
    await look(page, true);
    await expect(shareRow(page, 'while-hidden')).toBeAttached();
    expect(await openConnections(page)).toBe(1);
    await expect(comment).toHaveValue('typed before leaving');
    await expect(comment).toBeFocused();
    expect(await page.evaluate(() => window.scrollY)).toBe(scrolled);
  } finally {
    await removeShare(page, baseURL, 'while-hidden');
  }
});

test('a change made while the connection was lost shows once it is back', async ({ page, baseURL }) => {
  // The first connection ends right after it opened; the browser tries again.
  let first = true;
  await page.route('**/api/v1/events', async (route) => {
    if (!first) return route.continue();
    first = false;
    await addShare(page, baseURL, 'while-lost');
    await route.fulfill({ contentType: 'text/event-stream', body: 'retry: 1000\nevent: hello\ndata: {}\n\n' });
  });
  // What the page loads by itself is from before the change.
  let before = null;
  await page.route('**/api/v1/shares', async (route) => {
    if (route.request().method() !== 'GET' || before) return route.continue();
    before = await route.fetch();
    const body = await before.json();
    await route.fulfill({ response: before, json: { ...body, shares: body.shares.filter((s) => s.name !== 'while-lost') } });
  });
  try {
    await open(page, '/#/shares');
    await expect(shareRow(page, 'media')).toBeVisible();
    await expect(shareRow(page, 'while-lost')).toBeVisible();
  } finally {
    await removeShare(page, baseURL, 'while-lost');
  }
});

test('a page signed out elsewhere asks to sign in when shown, and goes on where it was', async ({ page, baseURL }) => {
  await open(page, '/#/storage/folders');
  await look(page, false);
  await page.request.post('/api/v1/auth/logout', { headers: { Origin: baseURL } });
  await look(page, true);
  await expect(page.getByRole('button', { name: 'Sign In', exact: true })).toBeVisible();
  await signIn(page);
  await expect(page).toHaveURL(/#\/storage\/folders$/);
});

test('unsaved edits stay when the page was signed out elsewhere', async ({ page, baseURL }) => {
  await open(page, '/#/shares');
  const comment = await editDescription(page);
  await comment.fill('not saved yet');
  await look(page, false);
  await page.request.post('/api/v1/auth/logout', { headers: { Origin: baseURL } });
  const asked = page.waitForResponse('**/api/v1/session');
  await look(page, true);
  await asked;
  await expect(page.locator('.live-dot.warn').first()).toBeAttached();
  await expect(comment).toHaveValue('not saved yet');

  // Signed in again in another tab: this one goes on by itself.
  await page.request.post('/api/v1/auth/login', { headers: { Origin: baseURL }, data: { name: 'admin', password: 'dev-password' } });
  await expect(page.locator('.live-dot.ok').first()).toBeAttached({ timeout: 10_000 });
  await expect(comment).toHaveValue('not saved yet');
});
