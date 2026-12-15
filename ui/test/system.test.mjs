import test from 'node:test';
import assert from 'node:assert/strict';
import { destinationHealth, destinationKind, DESTINATION_KINDS, scopeWords } from '../src/lib/system.ts';

test('scopeWords names what a key or app can do in the standard terms', () => {
  assert.equal(scopeWords(['read']), 'Read');
  assert.equal(scopeWords(['admin']), 'Read and write');
  assert.equal(scopeWords(['read', 'admin']), 'Read and write');
  assert.equal(scopeWords(['shares:write']), 'Shares write');
  assert.equal(scopeWords(['shares:write', 'jobs:run', 'read']), 'Shares write, Run jobs, Read');
  assert.equal(scopeWords(['monitor']), 'Monitor');
  assert.equal(scopeWords(['custom']), 'custom');
  assert.equal(scopeWords([]), 'None');
  assert.equal(scopeWords(null), 'None');
});

test('destinationHealth uses whichever result came last', () => {
  const ok = '2026-12-14T10:00:00Z';
  const later = '2026-12-14T11:00:00Z';
  assert.deepEqual(destinationHealth({ enabled: true }), { label: 'Not used yet', tone: '' });
  assert.deepEqual(destinationHealth({ enabled: true, lastOkAt: ok }), { label: 'Working', tone: 'on' });
  assert.deepEqual(destinationHealth({ enabled: true, lastOkAt: ok, lastErrorAt: later }), { label: 'Not working', tone: 'broken' });
  assert.deepEqual(destinationHealth({ enabled: true, lastOkAt: later, lastErrorAt: ok }), { label: 'Working', tone: 'on' });
  assert.deepEqual(destinationHealth({ enabled: true, lastErrorAt: ok }), { label: 'Not working', tone: 'broken' });
  assert.deepEqual(destinationHealth({ enabled: false, lastOkAt: ok }), { label: 'Off', tone: 'hold' });
});

test('every destination kind has a label and an address field', () => {
  const values = DESTINATION_KINDS.map((k) => k.value);
  assert.deepEqual(values.toSorted(), ['apprise', 'discord', 'gotify', 'heartbeat', 'ntfy', 'pushover', 'slack', 'smtp', 'telegram', 'webhook']);
  for (const k of DESTINATION_KINDS) assert.ok(k.label && k.endpoint, k.value);
  assert.equal(destinationKind('smtp').label, 'Email');
  assert.equal(destinationKind('telegram').secret, '');
  assert.equal(destinationKind('mystery').label, 'mystery');
});
