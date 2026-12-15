import { test, expect } from '@playwright/test';

// Operating saved folder rules from the Folders tab: move, pause, resume,
// drain and detach. The rows here are mocked — the demo machine's own state
// machine cannot produce active or paused rules without real storage — so
// each test proves what the UI sends and how it shows what the server said.
// The demo's honest refusals (it cannot read saved placement rules, and it
// mounts no view) are what the mocked refusals say.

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

function activeRule(over = {}) {
  return {
    id: 'pl_imports',
    revision: 3,
    state: 'active',
    rule: {
      clientPath: '/srv/imports',
      primary: { directories: ['/mnt/tank/imports'], reserveBytes: 16 * 1024 ** 3 },
      secondary: { directories: ['/mnt/disk1/imports'], reserveBytes: 16 * 1024 ** 3 },
      direction: 'to_secondary',
    },
    createdAt: '2026-12-14T00:00:00Z',
    updatedAt: '2026-12-14T01:00:00Z',
    ...over,
  };
}

const SHARES = {
  shares: [
    {
      id: 'sh_imports',
      name: 'imports',
      path: '/srv/imports',
      smb: { enabled: true, browseable: true, access: 'public' },
      nfs: { enabled: true },
    },
    {
      id: 'sh_other',
      name: 'other',
      path: '/srv/other',
      smb: { enabled: false, browseable: false, access: 'private' },
      nfs: { enabled: false },
    },
  ],
};

// Mocks the rule list, the share list, and the plan route: every plan POST
// body is captured, and the handler decides the reply.
async function mockPage(page, rules, planReply) {
  const plans = [];
  const state = { rules };
  await page.route('**/api/v1/storage/folders', (route) =>
    route.request().method() === 'GET'
      ? route.fulfill({ contentType: 'application/json', body: JSON.stringify({ rules: state.rules, budgets: [] }) })
      : route.continue(),
  );
  await page.route('**/api/v1/shares', (route) =>
    route.request().method() === 'GET'
      ? route.fulfill({ contentType: 'application/json', body: JSON.stringify(SHARES) })
      : route.continue(),
  );
  await page.route('**/api/v1/storage/plan', async (route) => {
    const body = route.request().postDataJSON();
    plans.push(body);
    const reply = await planReply(plans.length, plans[plans.length - 1]);
    await route.fulfill({
      status: reply.status ?? 200,
      contentType: 'application/json',
      body: JSON.stringify(reply.body),
    });
  });
  return { plans, state };
}

const refusal = (status, detail) => ({ status, body: { title: 'Refused', status, detail } });

test('an active row offers move, pause, drain and detach, and the move consent gates the plan', async ({ page }) => {
  const errors = [];
  page.on('pageerror', (error) => errors.push(error.message));
  await page.setViewportSize({ width: 1366, height: 900 });
  const { plans } = await mockPage(page, [activeRule()], () =>
    refusal(400, 'this machine cannot read saved placement rules and the storage under them, so it cannot move files'),
  );
  await signIn(page);
  await openFolders(page);

  const r = row(page, '/srv/imports');
  await expect(r).toContainText('Active');
  for (const name of ['Move files', 'Pause', 'Drain', 'Detach', 'Preview']) {
    await expect(r.getByRole('button', { name, exact: true, includeHidden: true })).toHaveCount(1);
  }
  await expect(r.getByRole('button', { name: /^(Activate|Edit|Delete)$/, includeHidden: true })).toHaveCount(0);

  // Move opens the consent panel: it says what the run does, names the
  // shares at or under the folder, and gates the plan behind the ticked box.
  await act(r, 'Move files');
  const consent = page.locator('[data-panel="move"]');
  await expect(consent).toBeVisible();
  await expect(consent).toContainText('The folder is closed while files move');
  await expect(consent).toContainText('Shares that go offline meanwhile');
  await expect(consent.locator('.shares li')).toHaveCount(1);
  await expect(consent.locator('.shares li')).toContainText('imports');
  await expect(consent).toContainText('/srv/imports');
  // The share at the path has NFS on: the extra consent is offered.
  await expect(consent.getByLabel(/Also stop its NFS export/)).toBeVisible();

  const planButton = consent.getByRole('button', { name: 'Continue' });
  await expect(planButton).toBeDisabled();
  await consent.getByLabel('Close this folder while files move').check();
  await expect(planButton).toBeEnabled();
  await planButton.click();
  await expect.poll(() => plans.length).toBe(1);
  expect(plans[0]).toEqual({
    kind: 'placement',
    action: 'move',
    placement: { ruleId: 'pl_imports', revision: 3, disconnectClients: true },
  });
  // The machine refuses the plan honestly and the refusal is shown as-is.
  await expect(page.getByRole('alert')).toContainText('cannot move files');

  // With the NFS box ticked, the plan asks for the export to stop too.
  await act(r, 'Move files');
  await consent.getByLabel('Close this folder while files move').check();
  await consent.getByLabel(/Also stop its NFS export/).check();
  await planButton.click();
  await expect.poll(() => plans.length).toBe(2);
  expect(plans[1].placement.stopNfsv3Exports).toBe(true);
  expect(plans[1].placement.disconnectClients).toBe(true);

  expect(errors).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(1366);
});

test('a share list that cannot be read blocks the move consent until it loads', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  const { plans } = await mockPage(page, [activeRule()], () => refusal(400, 'refused'));
  // Registered last, so it answers first: the share list fails once.
  let fail = true;
  await page.route('**/api/v1/shares', (route) =>
    route.request().method() === 'GET' && fail
      ? route.fulfill({
          status: 500,
          contentType: 'application/problem+json',
          body: JSON.stringify({ title: 'Internal Server Error', status: 500, detail: 'the database is locked' }),
        })
      : route.fallback(),
  );
  await signIn(page);
  await openFolders(page);
  await act(row(page, '/srv/imports'), 'Move files');

  // Without the list the panel cannot say which shares go offline, so it
  // says that instead and nobody can consent.
  const consent = page.locator('[data-panel="move"]');
  await expect(consent.getByRole('alert')).toContainText('Could not check which shares use this folder');
  await expect(consent.getByRole('alert')).toContainText('the database is locked');
  await expect(consent.getByLabel('Close this folder while files move')).toBeDisabled();
  await expect(consent.getByRole('button', { name: 'Continue' })).toBeDisabled();
  expect(plans.length).toBe(0);

  fail = false;
  await consent.getByRole('button', { name: 'Try again' }).click();
  await expect(consent.getByRole('alert')).toHaveCount(0);
  await expect(consent.locator('.shares li')).toContainText('imports');
  await consent.getByLabel('Close this folder while files move').check();
  await expect(consent.getByRole('button', { name: 'Continue' })).toBeEnabled();
});

test('the drain picker names the directories and the plan carries the chosen tier', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  const { plans } = await mockPage(page, [activeRule({ state: 'paused' })], () =>
    refusal(400, 'rule pl_imports is recorded paused but no view is mounted at /srv/imports: bring the view back before changing it'),
  );
  await signIn(page);
  await openFolders(page);

  const r = row(page, '/srv/imports');
  await expect(r).toContainText('Paused');
  // A paused rule is resumed, not moved: no Move or Pause button.
  await expect(r.getByRole('button', { name: 'Resume' })).toBeVisible();
  await expect(r.getByRole('button', { name: /^(Move files|Pause)$/, includeHidden: true })).toHaveCount(0);

  await act(r, 'Drain');
  const picker = page.locator('[data-panel="drain"]');
  await expect(picker).toBeVisible();
  await expect(picker).toContainText('Nothing moves');
  const radios = picker.getByRole('radio');
  await expect(radios).toHaveCount(2);
  await expect(radios.nth(0)).toBeChecked();
  await expect(radios.nth(0)).toHaveAttribute('value', 'primary');
  await expect(radios.nth(1)).toHaveAttribute('value', 'secondary');
  // Each choice names the directories it keeps.
  await expect(picker).toContainText('/mnt/tank/imports');
  await expect(picker).toContainText('/mnt/disk1/imports');

  await radios.nth(1).check();
  await picker.getByRole('button', { name: 'Continue' }).click();
  await expect.poll(() => plans.length).toBe(1);
  expect(plans[0]).toEqual({
    kind: 'placement',
    action: 'drain',
    placement: { ruleId: 'pl_imports', revision: 3, keepTier: 'secondary' },
  });
  await expect(page.getByRole('alert')).toContainText('no view is mounted at /srv/imports');
});

test('detach goes straight to the plan and shows the machine’s refusal', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  const { plans } = await mockPage(page, [activeRule()], () =>
    refusal(400, 'rule pl_imports is recorded active but no view is mounted at /srv/imports: bring the view back before changing it'),
  );
  await signIn(page);
  await openFolders(page);

  const r = row(page, '/srv/imports');
  await act(r, 'Detach');
  // No intermediate panel: the refusal is the whole conversation, and it
  // offers no way round it.
  await expect(page.getByRole('alert')).toContainText('no view is mounted at /srv/imports');
  await expect(page.locator('[data-panel]')).toHaveCount(0);
  await expect.poll(() => plans.length).toBe(1);
  expect(plans[0]).toEqual({
    kind: 'placement',
    action: 'detach',
    placement: { ruleId: 'pl_imports', revision: 3 },
  });
  // The rule is untouched: the row still offers its actions.
  await expect(r).toContainText('Active');
});

test('a stale revision is reported and the list reloads', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  let listCalls = 0;
  await page.route('**/api/v1/storage/folders', (route) =>
    route.request().method() === 'GET'
      ? route.fulfill({
          contentType: 'application/json',
          body: JSON.stringify({
            // The second read returns the newer revision: the reload after
            // the 409 picked up the rule as it stands.
            rules: [activeRule({ revision: ++listCalls === 1 ? 3 : 4 })],
            budgets: [],
          }),
        })
      : route.continue(),
  );
  await page.route('**/api/v1/storage/plan', (route) =>
    route.fulfill({
      status: 409,
      contentType: 'application/json',
      body: JSON.stringify({
        title: 'Conflict',
        status: 409,
        detail: 'this folder rule changed since you read it; reload the list and try again',
      }),
    }),
  );
  await signIn(page);
  await openFolders(page);

  await act(row(page, '/srv/imports'), 'Detach');
  await expect(page.getByRole('alert')).toContainText('changed since you read it');
  // The 409 reloaded the list, so the row is the current one.
  await expect.poll(() => listCalls).toBeGreaterThanOrEqual(2);
});

test('pause and resume are confirmed state changes, never plans', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  const state = { rules: [activeRule()] };
  const calls = { pause: [], resume: [], plan: 0 };
  await page.route('**/api/v1/storage/folders', (route) =>
    route.request().method() === 'GET'
      ? route.fulfill({ contentType: 'application/json', body: JSON.stringify({ rules: state.rules, budgets: [] }) })
      : route.continue(),
  );
  for (const action of ['pause', 'resume']) {
    await page.route(new RegExp(`/api/v1/storage/folders/[^/]+/${action}(\\?.*)?$`), (route) => {
      calls[action].push(new URL(route.request().url()).searchParams.get('revision'));
      const rec = state.rules[0];
      state.rules = [{ ...rec, state: action === 'pause' ? 'paused' : 'active', revision: rec.revision + 1 }];
      return route.fulfill({ contentType: 'application/json', body: JSON.stringify(state.rules[0]) });
    });
  }
  await page.route('**/api/v1/storage/plan', (route) => {
    calls.plan += 1;
    return route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ detail: 'a plan was requested' }) });
  });
  await signIn(page);
  await openFolders(page);

  const r = row(page, '/srv/imports');
  await act(r, 'Pause');
  const dialog = page.getByRole('alertdialog');
  await expect(dialog).toContainText('Pause this folder rule?');
  await expect(dialog).toContainText('Nothing on disk changes.');
  await act(dialog, 'Pause');
  await expect.poll(() => calls.pause).toEqual(['3']);
  await expect(r).toContainText('Paused');
  await expect(r.getByRole('button', { name: 'Resume' })).toBeVisible();
  await expect(r.getByRole('button', { name: 'Move files', exact: true, includeHidden: true })).toHaveCount(0);

  await act(r, 'Resume');
  await act(page.getByRole('alertdialog'), 'Resume');
  await expect.poll(() => calls.resume).toEqual(['4']);
  await expect(r).toContainText('Active');
  await expect(r.getByRole('button', { name: 'Move files' })).toBeVisible();

  // Neither was a storage plan.
  expect(calls.plan).toBe(0);
});

test('a draining row says which tier keeps new files', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  await mockPage(page, [activeRule({ state: 'draining', keepTier: 'secondary' })], () => refusal(400, 'x'));
  await signIn(page);
  await openFolders(page);

  const r = row(page, '/srv/imports');
  await expect(r).toContainText('Draining');
  await expect(r).toContainText('New files land here');
  // A draining rule can only be detached or previewed.
  await expect(r.getByRole('button', { name: /^(Detach|Preview)$/, includeHidden: true })).toHaveCount(2);
  await expect(r.getByRole('button', { name: /^(Move files|Pause|Resume|Drain)$/, includeHidden: true })).toHaveCount(0);
});

test('a planned move runs through the dialog at 390px without overflowing', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 850 });
  const plan = {
    planId: 'plan_1',
    action: 'move',
    kind: 'placement',
    summary: 'Move finished files of /srv/imports from the primary tier to the secondary tier',
    destructive: false,
    confirmPhrase: 'move /srv/imports',
    warnings: ['The folder is closed for the length of the run.'],
    steps: [
      {
        description: 'Move finished files of /srv/imports from the primary tier to the secondary tier',
        op: 'placement.move',
        file: 'pl_imports',
        text: '{}',
      },
    ],
  };
  const { plans } = await mockPage(page, [activeRule()], () => ({ body: plan }));
  await page.route('**/api/v1/storage/execute', (route) =>
    route.fulfill({
      contentType: 'application/json',
      body: JSON.stringify({
        operation: {
          id: 'op_1',
          status: 'running',
          summary: plan.summary,
          startedAt: '2026-12-14T02:00:00Z',
        },
      }),
    }),
  );
  await page.route('**/api/v1/storage/operations/op_1', (route) =>
    route.fulfill({
      contentType: 'application/json',
      body: JSON.stringify({
        id: 'op_1',
        status: 'ok',
        summary: plan.summary,
        result: 'the move completed',
        startedAt: '2026-12-14T02:00:00Z',
        finishedAt: '2026-12-14T02:01:00Z',
      }),
    }),
  );
  await signIn(page);
  await page.getByRole('button', { name: 'Menu', exact: true }).click();
  await openFolders(page);

  const r = row(page, '/srv/imports');
  await act(r, 'Move files');
  const consent = page.locator('[data-panel="move"]');
  await consent.getByLabel('Close this folder while files move').check();
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
  await consent.getByRole('button', { name: 'Continue' }).click();

  const dialog = page.getByRole('dialog');
  await expect(dialog).toBeVisible();
  await expect(dialog).toContainText('Move finished files');
  expect(plans[0].placement).toEqual({ ruleId: 'pl_imports', revision: 3, disconnectClients: true });

  // Consent was the ticked box: the dialog takes one button, no phrase.
  await expect(dialog.getByRole('textbox')).toHaveCount(0);
  const execute = dialog.getByRole('button', { name: 'Go ahead' });
  await expect(execute).toBeEnabled();
  await execute.click();
  await expect(
    dialog.getByText(/Working on it|This did not finish|Done/).first(),
  ).toBeVisible();
  // The run ended: the dialog shows the result and the table reloaded.
  await expect(dialog.getByRole('heading', { name: /Done|This did not finish/ })).toBeVisible({ timeout: 10000 });
  await expect(dialog).toContainText('the move completed');
  await dialog.getByRole('button', { name: 'Close' }).click();
  await expect(r).toContainText('Active');
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
});

test('a viewer sees the states but no actions, even on an active rule', async ({ page, browser }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  await signIn(page);
  const viewer = { name: 'actions_viewer', password: 'actions-viewer-pass', role: 'viewer' };
  expect((await page.request.post('/api/v1/accounts', { data: viewer })).ok()).toBe(true);

  const context = await browser.newContext({ viewport: { width: 1366, height: 900 } });
  const v = await context.newPage();
  await v.route('**/api/v1/storage/folders', (route) =>
    route.request().method() === 'GET'
      ? route.fulfill({ contentType: 'application/json', body: JSON.stringify({ rules: [activeRule()], budgets: [] }) })
      : route.continue(),
  );
  await v.goto('/');
  await v.getByLabel('Name', { exact: true }).fill(viewer.name);
  await v.getByLabel('Password', { exact: true }).fill(viewer.password);
  await v.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(v.getByRole('heading', { name: 'Overview' })).toBeVisible();
  await v.getByRole('button', { name: 'Storage', exact: true }).filter({ visible: true }).click();
  await v.getByRole('tab', { name: 'Folders', exact: true }).click();
  await expect(v.getByRole('heading', { name: 'Folder rules' })).toBeVisible();

  const r = row(v, '/srv/imports');
  await expect(r).toContainText('Active');
  await expect(r.getByRole('button', { name: /^(Move files|Pause|Resume|Drain|Detach|Activate|Edit|Delete)$/, includeHidden: true })).toHaveCount(0);
  await expect(v.getByRole('button', { name: 'New folder rule' })).toHaveCount(0);
  await context.close();
});