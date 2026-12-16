// Takes the README's screenshots from the demo server, after filling it
// through its own API: `make screenshots`. Nothing in them is a real server.
import { spawn } from 'node:child_process';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from '@playwright/test';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const out = process.env.DISKYARD_SHOTS || path.join(root, 'docs/images');
const port = process.env.DISKYARD_E2E_PORT || '18499';
const base = `http://127.0.0.1:${port}`;
const dir = mkdtempSync(path.join(tmpdir(), 'diskyard-shots-'));
const server = spawn(path.join(root, 'bin/diskyard'), ['dev', '--dir', dir, '--listen', `127.0.0.1:${port}`], { stdio: 'ignore' });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function signIn(context) {
  const page = await context.newPage();
  await page.goto(base);
  await page.getByLabel('Password', { exact: true }).fill('dev-password');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await page.getByRole('heading', { name: 'Overview' }).waitFor();
  return page;
}

async function fill(page) {
  const call = (method, url, body) =>
    page.evaluate(
      async ([method, url, body]) => {
        const r = await fetch(url, { method, headers: { 'Content-Type': 'application/json' }, body: body && JSON.stringify(body) });
        const text = await r.text();
        if (!r.ok) throw new Error(`${method} ${url}: ${r.status} ${text}`);
        return text ? JSON.parse(text) : null;
      },
      [method, url, body],
    );
  const smb = (access, users, more = {}) => ({ enabled: true, browseable: true, access, users, recycleBin: false, timeMachine: false, windowsAcls: false, audit: false, ...more });
  const shares = [
    ['photos', smb('private', { alice: 'rw', bob: 'rw' }, { recycleBin: true, recycleRetentionDays: 30 })],
    ['projects', smb('private', { alice: 'rw' })],
    ['mac-backups', smb('private', { bob: 'rw' }, { timeMachine: true, timeMachineMaxGb: 1000 })],
  ];
  for (const [name, s] of shares) {
    await call('POST', '/api/v1/folders', { path: `/srv/${name}`, owner: 'alice', mode: '2770' });
    await call('POST', '/api/v1/shares', { name, path: `/srv/${name}`, smb: s, nfs: { enabled: false } });
  }
  const ids = Object.fromEntries((await call('GET', '/api/v1/shares')).shares.map((s) => [s.name, s.id]));
  for (const [i, name] of ['photos', 'projects', 'media'].entries()) {
    await call('POST', '/api/v1/jobs', {
      name: `Back up ${name}`, kind: 'backup.restic', schedule: `${i * 15} 1 * * *`, enabled: true,
      spec: { repo: 's3:backups.example.com/nas', shareId: ids[name], keepDaily: 7, keepWeekly: 4, keepMonthly: 6 }, secret: 'demo',
    });
  }
  const { jobs } = await call('GET', '/api/v1/jobs');
  for (const j of jobs.filter((j) => j.kind === 'backup.restic')) {
    await call('POST', '/api/v1/jobs', {
      name: `Check: ${j.name}`, kind: 'backup.verify', schedule: '0 12 1 * *', enabled: true,
      spec: { repo: j.spec.repo, readDataSubset: '3%' }, secret: 'demo',
    });
  }
  for (const kind of [/^(backup|mirror|snap|recycle)\.(?!verify)/, /^backup\.verify$|^maint/]) {
    const all = (await call('GET', '/api/v1/jobs')).jobs;
    for (const j of all.filter((j) => kind.test(j.kind))) await call('POST', `/api/v1/jobs/${j.id}/trigger`);
    for (let i = 0; i < 90; i++) {
      const now = (await call('GET', '/api/v1/jobs')).jobs.filter((j) => kind.test(j.kind));
      if (now.every((j) => j.lastRun && j.lastRun.status !== 'running')) break;
      await sleep(1000);
    }
  }
}

const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH || '/usr/bin/chromium' });
try {
  for (let i = 0; ; i++) {
    if (await fetch(base).then((r) => r.ok, () => false)) break;
    if (i > 50) throw new Error('the demo server did not start: run make build');
    await sleep(200);
  }
  let filled = false;
  for (const scheme of ['dark', 'light']) {
    const desktop = await browser.newContext({ viewport: { width: 1280, height: 800 }, colorScheme: scheme, deviceScaleFactor: 1.5 });
    const page = await signIn(desktop);
    if (!filled) await fill(page);
    filled = true;
    const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${scheme}.png`) });
    const open = async (hash) => {
      await page.goto(`${base}/${hash}`);
      await page.reload();
      await sleep(1500);
    };
    await open('#/overview');
    await page.locator('[aria-controls="attention-list"]').click();
    await sleep(300);
    await shot('overview');
    await open('#/storage');
    await shot('storage');
    await page.getByRole('button', { name: 'Create pool', exact: true }).click();
    const form = page.getByRole('dialog', { name: 'Create pool' });
    await form.getByRole('button', { name: /^ZFS/ }).click();
    await form.getByRole('textbox', { name: 'Name', exact: true }).fill('archive');
    await form.getByRole('checkbox', { name: /sdc/ }).check();
    await form.getByRole('checkbox', { name: /sdd/ }).check();
    await form.getByRole('button', { name: 'Continue', exact: true }).click();
    await sleep(1200);
    await shot('plan');
    await open('#/protection');
    await shot('protection');
    await open('#/shares');
    await page.getByRole('button', { name: /photos/ }).first().click();
    await sleep(500);
    await shot('shares');
    await desktop.close();

    const phone = await browser.newContext({ viewport: { width: 390, height: 844 }, colorScheme: scheme, deviceScaleFactor: 2, isMobile: true, hasTouch: true });
    const small = await signIn(phone);
    const views = [];
    for (const hash of ['#/overview', '#/storage', '#/protection']) {
      await small.goto(`${base}/${hash}`);
      await small.reload();
      await sleep(1500);
      views.push((await small.screenshot()).toString('base64'));
    }
    await phone.close();
    // The three phone views side by side, on a transparent background.
    const sheet = await browser.newPage({ viewport: { width: 1280, height: 900 }, deviceScaleFactor: 1.5 });
    const edge = scheme === 'dark' ? '#3a3a40' : '#d0d0d6';
    await sheet.setContent(`<style>body{margin:0;background:none}div{display:flex;gap:32px;width:max-content}img{width:380px;border:1px solid ${edge};border-radius:28px}</style><div>${views.map((v) => `<img src="data:image/png;base64,${v}">`).join('')}</div>`);
    await sheet.locator('div').screenshot({ path: path.join(out, `phone-${scheme}.png`), omitBackground: true });
    await sheet.close();
  }
} finally {
  await browser.close();
  server.kill();
  rmSync(dir, { recursive: true, force: true });
}
