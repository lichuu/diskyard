import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, readdirSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { cleanOutDir, emptyDir } from '../clean-out-dir.mjs';

function staticDir() {
  const dir = mkdtempSync(join(tmpdir(), 'diskyard-static-'));
  mkdirSync(join(dir, 'assets'));
  writeFileSync(join(dir, 'placeholder.txt'), 'tracked');
  writeFileSync(join(dir, 'index.html'), '<script src="/assets/index-old.js"></script>');
  writeFileSync(join(dir, 'assets', 'index-old.js'), '');
  return dir;
}

test('a build starts from the tracked files alone', () => {
  const dir = staticDir();
  try {
    const plugin = cleanOutDir(['placeholder.txt']);
    plugin.configResolved({ root: dir, build: { outDir: '.', emptyOutDir: false } });
    plugin.buildStart();
    assert.deepEqual(readdirSync(dir), ['placeholder.txt']);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('an outDir Vite empties itself is left to Vite', () => {
  const dir = staticDir();
  try {
    const plugin = cleanOutDir(['placeholder.txt']);
    plugin.configResolved({ root: dir, build: { outDir: '.', emptyOutDir: true } });
    plugin.buildStart();
    assert.deepEqual(readdirSync(dir).sort(), ['assets', 'index.html', 'placeholder.txt']);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('a missing outDir is not an error', () => {
  emptyDir(join(tmpdir(), 'diskyard-static-missing-' + process.pid), []);
});
