import test from 'node:test';
import assert from 'node:assert/strict';
import { exportConfigBundle, importConfigBundle } from '../src/lib/recovery.ts';

test('unreadable replies cannot be downloaded as settings or confirm a restore', async (t) => {
  t.mock.method(globalThis, 'fetch', async () => new Response('<html>offline</html>'));
  for (const result of [await exportConfigBundle(), await importConfigBundle({})]) {
    assert.ok(result.error);
    assert.equal(result.data, undefined);
  }
});
