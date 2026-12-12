import { defineConfig } from '@playwright/test';
import { existsSync } from 'node:fs';

const baseURL = 'http://127.0.0.1:18480';
const executablePath = process.env.CHROMIUM_PATH ||
  (!process.env.CI && existsSync('/usr/bin/chromium') ? '/usr/bin/chromium' : undefined);

export default defineConfig({
  testDir: './e2e',
  outputDir: '../.dev/browser-results',
  workers: 1,
  use: { baseURL, launchOptions: { executablePath }, screenshot: 'only-on-failure' },
  webServer: {
    command: 'exec ../bin/diskyard dev --listen 127.0.0.1:18480 --dir "$DISKYARD_TEST_DIR"',
    url: baseURL + '/api/v1/session',
    gracefulShutdown: { signal: 'SIGTERM', timeout: 6000 },
  },
});
