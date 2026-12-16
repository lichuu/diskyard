import { test, expect } from '@playwright/test';

// The documentation is built into the console: docs/*.md rendered at build
// time, loaded on first open, with nothing fetched from anywhere else.

async function signIn(page, name = '', password = 'dev-password') {
  await page.goto('/');
  if (name) await page.getByLabel('Name', { exact: true }).fill(name);
  await page.getByLabel('Password', { exact: true }).fill(password);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

// Every request the page makes must stay on this server.
function watchRequests(page) {
  const outside = [];
  const errors = [];
  page.on('request', (r) => {
    const url = new URL(r.url());
    if (!['http:', 'https:'].includes(url.protocol)) return;
    if (url.host !== new URL(page.url() || 'http://127.0.0.1').host && !url.hostname.startsWith('127.')) outside.push(r.url());
  });
  page.on('pageerror', (e) => errors.push(e.message));
  page.on('response', (r) => { if (r.status() >= 400) errors.push(`${r.status()} ${r.url()}`); });
  return { outside, errors };
}

const hash = (page) => page.evaluate(() => window.location.hash);
const scrollWidth = (page) => page.evaluate(() => document.documentElement.scrollWidth);

async function openDocs(page, width) {
  if (width > 780) {
    await page.getByRole('button', { name: 'Docs', exact: true }).click();
  } else {
    await expect(page.getByRole('button', { name: 'Docs', exact: true })).toBeHidden();
    await page.getByRole('button', { name: 'Menu', exact: true }).click();
    await page.getByRole('menuitem', { name: 'Docs', exact: true }).click();
  }
  await expect(page.getByRole('heading', { level: 1, name: 'Documentation' })).toBeVisible();
  expect(await hash(page)).toBe('#/docs');
}

const article = (page) => page.locator('article.doc');

for (const width of [1366, 390]) {
  test(`docs pages, links, anchors and code at ${width}px`, async ({ page, context }, testInfo) => {
    await context.grantPermissions(['clipboard-read', 'clipboard-write']);
    const seen = watchRequests(page);
    await page.setViewportSize({ width, height: 850 });
    await signIn(page);
    await openDocs(page, width);

    // The page list: beside the text on a desktop, the index itself on a phone.
    const nav = page.getByRole('navigation', { name: 'Documentation pages' });
    if (width > 780) {
      await expect(nav.getByRole('link', { name: 'Jobs', exact: true })).toBeVisible();
      await expect(nav.getByRole('link', { name: 'API reference' })).toHaveAttribute('href', '/api/docs');
    } else {
      await expect(nav).toBeHidden();
      await expect(page.getByRole('link', { name: 'API reference' })).toHaveAttribute('href', '/api/docs');
    }

    // A page link in the text, then a link to a heading on another page.
    await article(page).getByRole('link', { name: 'Configuration files', exact: true }).click();
    await expect(page.getByRole('heading', { level: 1, name: 'Configuration files' })).toBeVisible();
    expect(await hash(page)).toBe('#/docs/configuration');
    if (width > 780) await expect(nav.getByRole('link', { name: 'Configuration files' })).toHaveAttribute('aria-current', 'page');
    // A table scrolls inside itself; the page does not.
    await expect(article(page).locator('.doc-table').first()).toBeVisible();
    expect(await scrollWidth(page)).toBeLessThanOrEqual(width);

    await page.goto('/#/docs/jobs/missed-runs');
    await expect(page.getByRole('heading', { name: 'Missed runs' })).toBeInViewport();
    await page.goto('/#/docs/configuration/agentjson');
    await expect(page.getByRole('heading', { name: 'agent.json' })).toBeInViewport();
    // Back returns to the page before.
    await page.goBack();
    await expect(page.getByRole('heading', { name: 'Missed runs' })).toBeInViewport();

    // Every docs page opens with no wider page than the screen.
    await page.goto('/#/docs');
    const slugs = await page.evaluate(() =>
      [...document.querySelectorAll('article.doc a[href^="#/docs/"]')].map((a) => a.getAttribute('href')));
    expect(slugs.length).toBeGreaterThan(10);
    for (const href of slugs) {
      await page.goto('/' + href);
      await expect(article(page).locator('h1')).toBeVisible();
      expect(await scrollWidth(page), href).toBeLessThanOrEqual(width);
    }

    // Code blocks have a copy button.
    await page.goto('/#/docs/install');
    const block = article(page).locator('.code').first();
    const code = (await block.locator('pre').innerText()).trim();
    await block.getByRole('button', { name: 'Copy the code' }).click();
    await expect(block.getByRole('button', { name: 'Copy the code' })).toHaveText('Copied');
    expect((await page.evaluate(() => navigator.clipboard.readText())).trim()).toBe(code);

    // An unknown page says so.
    await page.goto('/#/docs/no-such-page');
    await expect(article(page)).toContainText('There is no page no-such-page.');

    // Screens for review, light and dark.
    for (const scheme of ['light', 'dark']) {
      await page.emulateMedia({ colorScheme: scheme });
      for (const href of ['#/docs', '#/docs/configuration']) {
        await page.goto('/' + href);
        await expect(article(page).locator('h1')).toBeVisible();
        const name = href === '#/docs' ? 'index' : href.split('/').pop();
        await page.screenshot({ path: testInfo.outputPath(`docs-${name}-${width}-${scheme}.png`), fullPage: false });
      }
    }

    expect(seen.outside).toEqual([]);
    expect(seen.errors).toEqual([]);
  });
}

test('Jump to finds docs pages by title and by heading', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 850 });
  await signIn(page);
  await page.keyboard.press('Control+k');
  const palette = page.getByRole('dialog', { name: 'Command palette' });
  // Docs pages stay out of the list until something is typed.
  await expect(palette.getByRole('option', { name: 'Docs', exact: true })).toBeVisible();
  await expect(palette.getByRole('option', { name: /^Docs: / })).toHaveCount(0);

  await page.getByLabel('Search commands').fill('snapraid');
  await expect(palette.getByRole('option', { name: 'Docs: SnapRAID and mergerfs' })).toBeVisible();

  await page.getByLabel('Search commands').fill('missed runs');
  await expect(palette.getByRole('option', { name: 'Docs: Jobs' })).toBeVisible();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('heading', { name: 'Missed runs' })).toBeInViewport();
  expect(await hash(page)).toBe('#/docs/jobs/missed-runs');
});

test('each section links to its docs page', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 850 });
  await signIn(page);
  const sections = [['Shares', 'shares'], ['Storage', 'storage'], ['Protection', 'jobs'], ['System', 'accounts']];
  for (const [name, slug] of sections) {
    await page.goto(`/#/${name.toLowerCase()}`);
    await expect(page.locator('main h1')).toContainText(name);
    await page.getByRole('link', { name: `${name} documentation` }).click();
    expect(await hash(page)).toBe(`#/docs/${slug}`);
    await expect(article(page).locator('h1')).toBeVisible();
  }
});

test('a viewer reads the docs on a phone', async ({ page }) => {
  await signIn(page);
  const viewer = { name: 'docs_viewer', password: 'docs-viewer-pass', role: 'viewer' };
  const made = await page.request.post('/api/v1/accounts', { data: viewer });
  expect(made.ok()).toBe(true);
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  await expect(page.getByRole('button', { name: 'Sign In', exact: true })).toBeVisible();

  await page.setViewportSize({ width: 390, height: 850 });
  const seen = watchRequests(page);
  await signIn(page, viewer.name, viewer.password);
  await openDocs(page, 390);
  await article(page).getByRole('link', { name: 'Restoring files', exact: true }).click();
  await expect(page.getByRole('heading', { level: 1, name: 'Restoring files' })).toBeVisible();
  // A shared link to a heading opens there after sign-in too.
  await page.goto('/#/docs/jobs/missed-runs');
  await page.reload();
  await expect(page.getByRole('heading', { name: 'Missed runs' })).toBeInViewport();
  await page.getByRole('link', { name: 'Documentation', exact: true }).click();
  expect(await hash(page)).toBe('#/docs');
  expect(seen.outside).toEqual([]);
  expect(seen.errors).toEqual([]);
});
