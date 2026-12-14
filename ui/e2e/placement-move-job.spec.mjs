import { test, expect } from '@playwright/test';

// A scheduled move of a folder's finished files, from the new-job flow:
// asked for under Keep things healthy, the folder picked from the saved
// rules that have fast and slow storage, the age behind a reveal, and the
// same fields when the job is edited. The demo machine has no folder rules,
// so the rule list and the job's own writes are answered here; everything
// else is the demo server's.

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
}

const RULES = [
  { id: 'pl_media', revision: 3, state: 'active', rule: { clientPath: '/srv/media', direction: 'to_secondary', primary: { directories: ['/mnt/fast/media'], reserveBytes: 1 }, secondary: { directories: ['/mnt/slow/media'], reserveBytes: 1 } } },
  { id: 'pl_photos', revision: 2, state: 'paused', rule: { clientPath: '/srv/photos', direction: 'to_secondary', primary: { directories: ['/mnt/fast/photos'], reserveBytes: 1 }, secondary: { directories: ['/mnt/slow/photos'], reserveBytes: 1 } } },
  { id: 'pl_draft', revision: 1, state: 'draft', rule: { clientPath: '/srv/draft', direction: 'to_secondary', primary: { directories: ['/mnt/fast/draft'], reserveBytes: 1 }, secondary: { directories: ['/mnt/slow/draft'], reserveBytes: 1 } } },
];

async function mockRulesAndJob(page, rules) {
  const sent = { created: null, updated: null };
  let job = null;
  await page.route('**/api/v1/storage/folders', (route) =>
    route.request().method() === 'GET'
      ? route.fulfill({ contentType: 'application/json', body: JSON.stringify({ rules, budgets: [] }) })
      : route.continue(),
  );
  // The demo share on /srv/media gets an NFS export, so that folder asks
  // about stopping it and /srv/photos does not.
  await page.route('**/api/v1/shares', async (route) => {
    if (route.request().method() !== 'GET') return route.continue();
    const res = await route.fetch();
    const body = await res.json();
    for (const s of body.shares ?? []) if (s.path === '/srv/media') s.nfs = { ...(s.nfs ?? {}), enabled: true };
    return route.fulfill({ response: res, body: JSON.stringify(body) });
  });
  await page.route('**/api/v1/jobs', async (route) => {
    const req = route.request();
    if (req.method() === 'POST') {
      sent.created = req.postDataJSON();
      const at = new Date().toISOString();
      job = { id: 'job-move-test', ...sent.created, createdAt: at, updatedAt: at };
      return route.fulfill({ contentType: 'application/json', body: JSON.stringify(job) });
    }
    const res = await route.fetch();
    const body = await res.json();
    if (job) body.jobs = [...(body.jobs ?? []), job];
    return route.fulfill({ response: res, body: JSON.stringify(body) });
  });
  await page.route('**/api/v1/jobs/job-move-test', async (route) => {
    if (route.request().method() !== 'PUT') return route.continue();
    sent.updated = route.request().postDataJSON();
    job = { ...job, ...sent.updated, updatedAt: new Date().toISOString() };
    return route.fulfill({ contentType: 'application/json', body: JSON.stringify(job) });
  });
  return sent;
}

for (const width of [390, 1366]) {
  test(`a scheduled folder move is made and edited at ${width}px`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    page.on('response', (r) => {
      if (r.status() >= 400) errors.push(`${r.status()} ${r.url()}`);
    });
    await page.setViewportSize({ width, height: 900 });
    const sent = await mockRulesAndJob(page, RULES);
    await signIn(page);
    await page.goto('/#/protection');
    await expect(page.locator('main h1')).toHaveText('Protection');

    await page.getByRole('button', { name: 'New job' }).click();
    const form = page.getByRole('dialog', { name: 'New job' });
    await form.getByRole('button', { name: /^Keep things healthy/ }).click();
    const pick = form.getByRole('button', { name: /^Move finished files to slow storage/ });
    await expect(pick).toContainText('For a folder with fast and slow storage');
    await pick.click();
    await expect(form.getByRole('heading', { name: 'Move finished files to slow storage' })).toBeVisible();
    await expect(form.getByLabel('Name', { exact: true })).toHaveValue('Move Finished Files');

    // The saved two-tier rules are cards, the first one picked; a draft is not offered.
    await expect(form.getByRole('radio', { name: /^\/srv\/media/ })).toBeChecked();
    await expect(form.getByRole('radio', { name: /^\/srv\/photos/ })).toBeVisible();
    await expect(form.getByRole('radio', { name: /^\/srv\/draft/ })).toHaveCount(0);
    await expect(form.getByLabel('Share', { exact: true })).toHaveCount(0);
    await form.getByRole('radio', { name: /^\/srv\/photos/ }).check();

    // The age waits behind a reveal that says what it is now.
    const hours = form.getByLabel('Only move files unchanged for (hours)');
    await expect(hours).toBeHidden();
    await form.locator('summary', { hasText: 'Every finished file' }).click();
    await hours.fill('48');
    await expect(form.locator('summary')).toContainText(['Only files unchanged for 48 hours']);

    // Closing the folder is one tick that says what it costs; a folder
    // without an NFS export asks nothing about NFS.
    const close = form.getByRole('checkbox', { name: /^Close the folder while files move/ });
    await expect(close).not.toBeChecked();
    await expect(form.getByText('People are disconnected for a few minutes. Without this, files only move when nobody is using the folder.')).toBeVisible();
    await close.check();
    await expect(form.getByRole('checkbox', { name: 'Also stop its NFS export meanwhile' })).toHaveCount(0);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);

    await form.getByRole('button', { name: 'Create job' }).click();
    await expect(form).toHaveCount(0);
    expect(sent.created).toMatchObject({ kind: 'placement.move', name: 'Move Finished Files', schedule: '0 2 * * *' });
    expect(sent.created.spec).toEqual({ ruleId: 'pl_photos', minAgeHours: 48, closeFolder: true });

    // The card names the folder, where its files go and how, under Upkeep.
    const card = page.getByRole('region', { name: 'Upkeep', exact: true }).locator('li[data-job="job-move-test"]');
    await expect(card).toContainText('Moves finished files in /srv/photos to slow storage, closing the folder while it works');

    // Edit shows the same picker; a cleared age is left out of the spec.
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'Edit', exact: true }).click();
    const edit = card.getByRole('region', { name: 'Edit Move Finished Files' });
    await expect(edit.getByRole('radio', { name: /^\/srv\/photos/ })).toBeChecked();
    await expect(edit.getByLabel('Only move files unchanged for (hours)')).toHaveValue('48');
    await edit.getByRole('radio', { name: /^\/srv\/media/ }).check();
    await edit.getByLabel('Only move files unchanged for (hours)').fill('0');
    // /srv/media has an NFS export, so the second tick shows.
    await expect(edit.getByRole('checkbox', { name: /^Close the folder while files move/ })).toBeChecked();
    await edit.getByRole('checkbox', { name: 'Also stop its NFS export meanwhile' }).check();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    await edit.getByRole('button', { name: 'Save changes' }).click();
    await expect.poll(() => sent.updated).not.toBeNull();
    expect(sent.updated.spec).toEqual({ ruleId: 'pl_media', closeFolder: true, stopNfsV3: true });
    await expect(card).toContainText('Moves finished files in /srv/media to slow storage, closing the folder while it works');

    // Without the tick, the card says the files move only when nobody uses the folder.
    sent.updated = null;
    await card.locator('summary', { hasText: 'More' }).click();
    await card.getByRole('button', { name: 'Edit', exact: true }).click();
    await edit.getByRole('checkbox', { name: /^Close the folder while files move/ }).uncheck();
    await expect(edit.getByRole('checkbox', { name: 'Also stop its NFS export meanwhile' })).toHaveCount(0);
    await edit.getByRole('button', { name: 'Save changes' }).click();
    await expect.poll(() => sent.updated).not.toBeNull();
    expect(sent.updated.spec).toEqual({ ruleId: 'pl_media' });
    await expect(card).toContainText('Moves finished files in /srv/media to slow storage when nobody is using it');
    expect(errors).toEqual([]);
  });
}

test('with no folder that has fast and slow storage, the flow says where to set one up', async ({ page }) => {
  await mockRulesAndJob(page, [RULES[2]]);
  await signIn(page);
  await page.goto('/#/protection');
  await page.getByRole('button', { name: 'New job' }).click();
  const form = page.getByRole('dialog', { name: 'New job' });
  await form.getByRole('button', { name: /^Keep things healthy/ }).click();
  await form.getByRole('button', { name: /^Move finished files to slow storage/ }).click();
  await expect(form).toContainText('No folder has fast and slow storage yet. Set one up under Storage, Folders.');
  await form.getByRole('button', { name: 'Create job' }).click();
  await expect(form.getByRole('alert')).toContainText('Pick the folder whose files move.');
});
