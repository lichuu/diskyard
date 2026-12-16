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
