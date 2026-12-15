import test from 'node:test';
import assert from 'node:assert/strict';

import { diskHealthClass, diskHealthLabel, diskUsageLabel, fmtLastScrub, fmtPowerOn, unacknowledgedErrors } from '../src/lib/disks.ts';

test('disk health: warning is not shown as ok, asleep keeps the last reading', () => {
  assert.equal(diskHealthClass('ok'), 'ok');
  assert.equal(diskHealthClass('warning'), 'warn');
  assert.equal(diskHealthClass('failing'), 'bad');
  assert.equal(diskHealthClass('asleep'), '');
  assert.equal(diskHealthClass('unknown'), '');
  assert.equal(diskHealthLabel({ health: 'asleep', lastHealth: 'warning', available: false }), 'asleep (last: warning)');
  assert.equal(diskHealthLabel({ health: 'asleep', available: false }), 'asleep');
  assert.equal(diskHealthLabel({ health: '', available: false }), 'unknown');
});

test('disk usage: an in-use disk names its user, an empty one says Unused', () => {
  assert.equal(diskUsageLabel({ health: 'ok', available: false, inUseBy: 'the operating system' }), 'In use: the operating system');
  assert.equal(diskUsageLabel({ health: 'ok', available: true }), 'Unused');
  assert.equal(diskUsageLabel({ health: 'failing', available: false }), 'Unused, not offered: failing');
});

test('power-on time and last scrub formatting', () => {
  assert.equal(fmtPowerOn(undefined), '—');
  assert.equal(fmtPowerOn(5), '5 h');
  assert.equal(fmtPowerOn(240), '10 days');
  assert.equal(fmtPowerOn(18210), '2.1 years');

  const now = new Date('2026-03-10T12:00:00Z');
  assert.equal(fmtLastScrub('', now), '—');
  assert.equal(fmtLastScrub('scrub repaired 0B in 00:00:01 with 0 errors on Sun Mar  1 2026', now), 'scrub repaired 0B in 00:00:01 with 0 errors on Sun Mar  1 2026');
  const s = fmtLastScrub('2026-03-01T03:00:01Z (finished, no errors found)', now);
  assert.match(s, /\(9 days ago\) \(finished, no errors found\)$/);
});

test('uncorrectable errors: only a count above the acknowledged one is open', () => {
  assert.equal(unacknowledgedErrors({}), 0);
  assert.equal(unacknowledgedErrors({ uncorrectableErrors: 0 }), 0);
  assert.equal(unacknowledgedErrors({ uncorrectableErrors: 214 }), 214);
  assert.equal(unacknowledgedErrors({ uncorrectableErrors: 214, uncorrectableErrorsAcknowledged: 214 }), 0);
  assert.equal(unacknowledgedErrors({ uncorrectableErrors: 216, uncorrectableErrorsAcknowledged: 214 }), 2);
});
