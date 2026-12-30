import { test as base, expect } from '@playwright/test';

// The console refreshes in the background, so a request can be inside a
// page.route handler when a test ends. Its response is gone by then, and the
// error would fail a test that had already passed.
export const test = base.extend({
  page: async ({ page }, use) => {
    await use(page);
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  },
});
export { expect };

// Let a later request finish first, then wait for the browser to read this one.
export async function holdResponse(page, url, json) {
  const held = Promise.withResolvers();
  const release = Promise.withResolvers();
  await page.route(url, async (route) => {
    const reply = json ? { json } : { response: await route.fetch() };
    held.resolve(route.request());
    await release.promise;
    await route.fulfill(reply);
  }, { times: 1 });
  return {
    started: held.promise,
    async finish() {
      const request = await held.promise;
      const done = page.waitForEvent('requestfinished', (r) => r === request);
      release.resolve();
      await done;
      await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    },
  };
}
