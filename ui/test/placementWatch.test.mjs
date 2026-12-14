import test from 'node:test';
import assert from 'node:assert/strict';

import { watchBadgeClass, watchStatuses } from '../src/lib/placementWatch.ts';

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