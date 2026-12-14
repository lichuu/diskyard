import test from 'node:test';
import assert from 'node:assert/strict';

import { fmtBytes } from '../src/lib/helpers.ts';
import { sideFill, watchBadgeClass, watchStatuses } from '../src/lib/placementWatch.ts';

const branch = (dir, tier, kind, reason = 'because') => ({ dir, tier, verdict: { kind, reason } });
const rule = (over = {}) => ({ id: 'r1', clientPath: '/srv/imports', viewOK: true, branches: [], ...over });

test('a rule whose branches and view are as approved reads ok', () => {
  const [s] = watchStatuses([rule({ branches: [branch('/mnt/fast/imports', 'primary', 'same')] })]);
  assert.equal(s.level, 'ok');
  assert.equal(s.badge, 'Storage as approved');
  assert.deepEqual(s.reasons, []);
  assert.equal(watchBadgeClass('ok'), 'ok');
});

test('wrong, missing, not-mounted and ambiguous branches are critical with their reason', () => {
  for (const kind of ['wrong', 'missing', 'not-mounted', 'ambiguous']) {
    const [s] = watchStatuses([rule({ branches: [branch('/mnt/fast/imports', 'primary', kind, 'the filesystem uuid is different')] })]);
    assert.equal(s.level, 'critical', kind);
    assert.equal(watchBadgeClass('critical'), 'bad');
    assert.equal(s.reasons.length, 1);
    assert.match(s.reasons[0], /primary branch \/mnt\/fast\/imports: the filesystem uuid is different/);
  }
});

test('a view that is not up as recorded is critical, in its own words', () => {
  const [s] = watchStatuses([rule({ viewOK: false, viewReason: '/srv/imports is not mounted: the view did not come up' })]);
  assert.equal(s.level, 'critical');
  assert.deepEqual(s.reasons, ['/srv/imports is not mounted: the view did not come up']);
});

test('degraded and read-only are warnings, and one critical branch wins', () => {
  const [w] = watchStatuses([rule({ branches: [branch('/mnt/a', 'primary', 'degraded'), branch('/mnt/b', 'secondary', 'read-only')] })]);
  assert.equal(w.level, 'warning');
  assert.equal(watchBadgeClass('warning'), 'warn');
  assert.equal(w.reasons.length, 2);
  const [c] = watchStatuses([rule({ branches: [branch('/mnt/a', 'primary', 'read-only'), branch('/mnt/b', 'secondary', 'wrong')] })]);
  assert.equal(c.level, 'critical');
});

test('no watch, no branches and unknown shapes say nothing rather than invent a problem', () => {
  assert.deepEqual(watchStatuses(undefined), []);
  assert.deepEqual(watchStatuses(null), []);
  assert.deepEqual(watchStatuses([]), []);
  const [s] = watchStatuses([rule()]);
  assert.equal(s.level, 'ok');
  assert.deepEqual(s.reasons, []);
});

// --- fullness: the watch's confirmed branches, one side at a time ---

const GiB = 1024 ** 3;
const pbranch = (dir, freeBytes, sizeBytes) => ({
  dir,
  tier: 'primary',
  verdict: { kind: 'same', reason: 'ok' },
  freeBytes,
  sizeBytes,
});

test('a side the watch confirmed reads free of total, coloured by its keep-free amount', () => {
  // Well clear of the keep-free amount: no colour class.
  const ok = sideFill([pbranch('/mnt/fast/imports', 410 * GiB, 930 * GiB)], ['/mnt/fast/imports'], 16 * GiB, fmtBytes);
  assert.equal(ok?.text, '410 GiB free of 930 GiB');
  assert.equal(ok?.cls, '');
  assert.equal(ok?.pct, Math.round((520 / 930) * 100));

  // Below keep free plus 10% but not below keep free: amber.
  const warn = sideFill([pbranch('/mnt/slow/imports', 17 * GiB, 117 * GiB)], ['/mnt/slow/imports'], 16 * GiB, fmtBytes);
  assert.equal(warn?.cls, 'warn');
  assert.equal(warn?.text, '17 GiB free of 117 GiB');

  // Below keep free itself: red, and a full side fills the meter.
  const bad = sideFill([pbranch('/mnt/slow/imports', 10 * GiB, 210 * GiB)], ['/mnt/slow/imports'], 16 * GiB, fmtBytes);
  assert.equal(bad?.cls, 'bad');
  assert.equal(bad?.text, '10 GiB free of 210 GiB');
  const full = sideFill([pbranch('/mnt/slow/imports', 0, 50 * GiB)], ['/mnt/slow/imports'], 0, fmtBytes);
  assert.equal(full?.cls, '');
  assert.equal(full?.pct, 100);
});

test('the colour thresholds sit exactly on keep free and keep free plus 10%', () => {
  const at = (freeGiB, reserveGiB) =>
    sideFill([pbranch('/d', freeGiB * GiB, (freeGiB + 100) * GiB)], ['/d'], reserveGiB * GiB, fmtBytes)?.cls;
  assert.equal(at(17.6, 16), ''); // exactly keep free plus 10%: not below
  assert.equal(at(17.59, 16), 'warn');
  assert.equal(at(16, 16), 'warn'); // exactly keep free: amber, not yet red
  assert.equal(at(15.99, 16), 'bad');
  // A side with no keep-free amount is never amber or red, even when full.
  const noReserve = sideFill([pbranch('/d', 0, 5 * GiB)], ['/d'], 0, fmtBytes);
  assert.equal(noReserve?.cls, '');
});

test('a side on two filesystems reads the one with the least free space', () => {
  const f = sideFill(
    [pbranch('/mnt/a', 300 * GiB, 800 * GiB), pbranch('/mnt/b', 500 * GiB, 700 * GiB)],
    ['/mnt/a', '/mnt/b'],
    16 * GiB,
    fmtBytes,
  );
  assert.equal(f?.text, '300 GiB free of 800 GiB');
  assert.equal(f?.cls, '');
});

test('a side the watch did not confirm, or confirmed without sizes, is unknown rather than zero', () => {
  assert.equal(sideFill(undefined, ['/mnt/a'], 0, fmtBytes), null);
  assert.equal(sideFill(null, ['/mnt/a'], 0, fmtBytes), null);
  assert.equal(sideFill([], ['/mnt/a'], 0, fmtBytes), null);
  // The branch list names other directories: this side is not among them.
  assert.equal(sideFill([pbranch('/mnt/other', 100 * GiB, 150 * GiB)], ['/mnt/a'], 0, fmtBytes), null);
  // One directory of the side missing makes the whole side unknown, even
  // though the directory that was reported holds real files.
  assert.equal(sideFill([pbranch('/mnt/a', 100 * GiB, 150 * GiB)], ['/mnt/a', '/mnt/b'], 0, fmtBytes), null);
  assert.equal(sideFill([pbranch('/mnt/a', 100 * GiB, 150 * GiB)], undefined, 0, fmtBytes), null);
  assert.equal(sideFill([pbranch('/mnt/a', 100 * GiB, 150 * GiB)], [], 0, fmtBytes), null);
  // A branch the watch reported without sizes — its storage was not
  // confirmed — is no reading at all.
  assert.equal(
    sideFill([{ dir: '/mnt/a', tier: 'primary', verdict: { kind: 'same', reason: 'ok' } }], ['/mnt/a'], 0, fmtBytes),
    null,
  );
  assert.equal(sideFill([pbranch('/mnt/a', 0, 0)], ['/mnt/a'], 0, fmtBytes), null);
  // statfs below zero (reserved blocks) reads as no room left, never negative.
  const neg = sideFill([pbranch('/mnt/a', -2 * GiB, 10 * GiB)], ['/mnt/a'], 16 * GiB, fmtBytes);
  assert.equal(neg?.cls, 'bad');
  assert.equal(neg?.text, '0 B free of 10 GiB');
});
