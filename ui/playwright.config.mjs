import { defineConfig } from '@playwright/test';
import { existsSync } from 'node:fs';

// Two checkouts can run the suite at once by picking different ports.
const port = process.env.DISKYARD_E2E_PORT || '18480';
const baseURL = `http://127.0.0.1:${port}`;
const executablePath = process.env.CHROMIUM_PATH ||
  (!process.env.CI && existsSync('/usr/bin/chromium') ? '/usr/bin/chromium' : undefined);

export default defineConfig({
  testDir: './e2e',
  outputDir: '../.dev/browser-results',
  workers: 1,
  use: { baseURL, launchOptions: { executablePath }, screenshot: 'only-on-failure' },
  webServer: {
    command: `exec ../bin/diskyard dev --listen 127.0.0.1:${port} --dir "$DISKYARD_TEST_DIR"`,
    url: baseURL + '/api/v1/session',
    gracefulShutdown: { signal: 'SIGTERM', timeout: 6000 },
  },
});
