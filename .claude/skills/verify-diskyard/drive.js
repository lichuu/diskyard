// Browser steps for the diskyard verification skill. Run through ./verify browser.
// One invocation is one fresh browser session; steps run in the order given.
//
//   verify browser [--phone] [--dark] --run <name> <step>...
//
// Steps (names are exact accessible names):
//   signin                 sign in with the dev password
//   click=<role>|<name>    click by ARIA role and name, e.g. click=button|Users
//   row=<share name>       open a share from the list
//   fill=<label>|<value>   fill the field with that label
//   select=<label>|<option label>
//   toggle=<label>         click a checkbox or radio
//   press=<key>
//   manifest               fail unless the page has a web app manifest that parses without errors
//   offline                wait for the service worker, cut the network, reload
//   see=<text>             wait until the text is visible (fails after 5 s)
//   gone=<text>            wait until the text is not visible
//   shot=<name>            screenshot to the evidence directory
//   aria=<name>            ARIA snapshot of the page (or open dialog) to the evidence directory
const fs = require('fs');
const path = require('path');
const { chromium } = require('playwright-core');

(async () => {
  const args = process.argv.slice(2);
  let phone = false;
  let dark = false;
  // Folding phone: its outer display, and its inner display held landscape.
  let size = null;
  let run = 'run';
  const steps = [];
  for (let i = 0; i < args.length; i++) {
    if (args[i] === "--phone") phone = true;
    else if (args[i] === "--dark") dark = true;
    else if (args[i] === "--fold-closed") size = { width: 383, height: 678 };
    else if (args[i] === "--fold-open") size = { width: 890, height: 626 };
    else if (args[i] === '--run') run = args[++i];
    else steps.push(args[i]);
  }
  const dir = path.join(process.env.DISKYARD_EVIDENCE, run);
  fs.mkdirSync(dir, { recursive: true });
  const log = [];
  const note = (line) => { log.push(line); console.log(line); };

  const browser = await chromium.launch({
    executablePath: process.env.DISKYARD_CHROMIUM || undefined,
    args: ['--no-sandbox'],
  });
  const page = await browser.newPage({ viewport: size || (phone ? { width: 390, height: 844 } : { width: 1360, height: 860 }), colorScheme: dark ? 'dark' : 'light' });
  page.setDefaultTimeout(5000);
  const requests = [];
  page.on('response', (r) => {
    const u = new URL(r.url());
    if (u.pathname.startsWith('/api/') && r.request().method() !== 'GET') requests.push(`${r.request().method()} ${u.pathname} -> ${r.status()}`);
  });
  page.on('pageerror', (e) => note(`PAGE ERROR ${e.message}`));

  // While the share editor or a confirmation is open, steps act inside it.
  const scope = async () => ((await page.locator('dialog[open]').count()) ? page.locator('dialog[open]').last() : page);
  let failed = null;
  try {
    await page.goto(process.env.DISKYARD_URL);
    for (const step of steps) {
      const eq = step.indexOf('=');
      const verb = eq < 0 ? step : step.slice(0, eq);
      const rest = eq < 0 ? '' : step.slice(eq + 1);
      const bar = rest.indexOf('|');
      const a = bar < 0 ? rest : rest.slice(0, bar);
      const b = bar < 0 ? '' : rest.slice(bar + 1);
      const root = await scope();
      if (verb === 'signin') {
        await page.getByLabel('Admin password', { exact: true }).fill(process.env.DISKYARD_DEV_PASSWORD);
        await page.getByRole('button', { name: 'Sign in', exact: true }).click();
        await page.getByRole('navigation', { name: 'Sections' }).waitFor();
      } else if (verb === 'click') await root.getByRole(a, { name: b, exact: true }).first().click();
      else if (verb === 'row') await page.getByRole('button', { name: new RegExp('^' + a.replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + ' ') }).click();
      else if (verb === 'fill') await root.getByLabel(a, { exact: true }).fill(b);
      else if (verb === 'select') await root.getByLabel(a, { exact: true }).selectOption({ label: b });
      else if (verb === 'toggle') await root.getByLabel(a, { exact: true }).click();
      else if (verb === 'offline') { await page.evaluate(() => navigator.serviceWorker.ready); await page.context().setOffline(true); await page.reload(); }
      else if (verb === 'manifest') {
        const cdp = await page.context().newCDPSession(page);
        const m = await cdp.send('Page.getAppManifest');
        if (!m.url || m.errors.length) throw new Error('manifest: ' + JSON.stringify(m.errors));
        note(`     manifest ${m.url}`);
      }
      else if (verb === 'press') await page.keyboard.press(a);
      else if (verb === 'see') await page.getByText(a).first().waitFor({ state: 'visible' });
      else if (verb === 'gone') await page.getByText(a).first().waitFor({ state: 'hidden' });
      else if (verb === 'shot') await page.screenshot({ path: path.join(dir, `${a}.png`) });
      else if (verb === 'aria') fs.writeFileSync(path.join(dir, `${a}.aria.txt`), await (await scope()).locator(':scope').ariaSnapshot().catch(() => page.locator('body').ariaSnapshot()));
      else throw new Error(`unknown step ${verb}`);
      note(`ok   ${step}`);
    }
  } catch (err) {
    failed = err;
    note(`FAIL ${String(err.message).split('\n')[0]}`);
    await page.screenshot({ path: path.join(dir, 'failure.png') }).catch(() => {});
  }
  requests.forEach((r) => note(`api  ${r}`));
  fs.writeFileSync(path.join(dir, 'steps.log'), log.join('\n') + '\n');
  console.log(`evidence: ${dir}`);
  await browser.close();
  process.exit(failed ? 1 : 0);
})();
