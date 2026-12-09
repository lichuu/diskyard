import test from 'node:test';
import assert from 'node:assert/strict';
import { durationText, find, niceMax, percentOf, pointTime, recorded, runs, sinceText, timeTicks, valueText } from '../src/lib/perf.ts';

test('valueText says each unit plainly, and a dash for nothing', () => {
  assert.equal(valueText(null, 'B/s'), '–');
  assert.equal(valueText(undefined, '%'), '–');
  assert.equal(valueText(Number.NaN, 'B'), '–');
  assert.equal(valueText(0, '%'), '0%');
  assert.equal(valueText(0.4, '%'), '<1%');
  assert.equal(valueText(41.6, '%'), '42%');
  assert.match(valueText(12_300_000, 'B/s'), /\/s$/);
  assert.doesNotMatch(valueText(12_300_000, 'B'), /\/s$/);
  assert.equal(valueText(3, ''), '3');
  assert.equal(valueText(0.523, ''), '0.52');
});

test('niceMax rounds up to 1, 1.5, 2, 2.5 or 5 times a power of ten', () => {
  assert.equal(niceMax(0), 1);
  assert.equal(niceMax(-5), 1);
  assert.equal(niceMax(Number.POSITIVE_INFINITY), 1);
  assert.equal(niceMax(1), 1);
  assert.equal(niceMax(1.3), 1.5);
  assert.equal(niceMax(2.2), 2.5);
  assert.equal(niceMax(3), 5);
  assert.equal(niceMax(7), 10);
  assert.equal(niceMax(123_000_000), 150_000_000);
  assert.equal(niceMax(201_000_000), 250_000_000);
});

test('runs split a line at every gap; a lone value is its own run', () => {
  assert.deepEqual(runs([]), []);
  assert.deepEqual(runs([null, null]), []);
  assert.deepEqual(runs([1, 2, null, 3, null, null, 4, 5]), [[[0, 1], [1, 2]], [[3, 3]], [[6, 4], [7, 5]]]);
  assert.deepEqual(runs([0, 0]), [[[0, 0], [1, 0]]]);
  assert.equal(recorded([1, null, 0, null]), 2);
});

test('percentOf keeps gaps and refuses a missing capacity', () => {
  assert.deepEqual(percentOf([50, null, 100], 200), [25, null, 50]);
  assert.deepEqual(percentOf([50, 60], undefined), [null, null]);
  assert.deepEqual(percentOf([50], 0), [null]);
});

test('durationText matches the server', () => {
  assert.equal(durationText(0.2), '1 day');
  assert.equal(durationText(3), '3 days');
  assert.equal(durationText(20), '3 weeks');
  assert.equal(durationText(150), '5 months');
  assert.equal(durationText(800), '2 years');
});

test('sinceText', () => {
  const now = Date.parse('2026-01-02T00:00:00Z');
  assert.equal(sinceText('2026-01-01T23:59:30Z', now), 'less than 2 minutes');
  assert.equal(sinceText('2026-01-01T23:56:00Z', now), '4 minutes');
  assert.equal(sinceText('2026-01-01T21:00:00Z', now), '3 hours');
  assert.equal(sinceText('2025-12-29T00:00:00Z', now), '4 days');
});

test('find and pointTime', () => {
  const v = {
    range: 'hour', step: 10, start: '2026-01-01T00:00:00Z', end: '2026-01-01T01:00:00Z', since: null, sampleSeconds: 10, notes: [],
    series: [{ group: 'disk', subject: '', metric: 'read', unit: 'B/s', mean: [], now: null, average: null, max: null }],
  };
  assert.equal(find(v, 'disk', '', 'read'), v.series[0]);
  assert.equal(find(v, 'disk', 'sda', 'read'), undefined);
  assert.equal(find(null, 'disk', '', 'read'), undefined);
  assert.equal(pointTime(v, 0), Date.parse('2026-01-01T00:00:05Z'));
});

test('timeTicks stay inside the range and are not too many', () => {
  for (const [range, span] of [['hour', 3_600_000], ['day', 86_400_000], ['month', 30 * 86_400_000], ['year', 365 * 86_400_000]]) {
    const start = Date.parse('2026-03-14T09:27:13Z');
    const ticks = timeTicks(start, start + span, range, 6, 'en-GB');
    assert.ok(ticks.length >= 2, `${range}: ${ticks.length} ticks`);
    assert.ok(ticks.length <= 13, `${range}: ${ticks.length} ticks`);
    for (const [t, label] of ticks) {
      assert.ok(t >= start && t <= start + span, `${range}: ${new Date(t).toISOString()} outside`);
      assert.ok(label.length > 0);
    }
  }
});
