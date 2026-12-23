import test from 'node:test';
import assert from 'node:assert/strict';

process.env.TZ = 'UTC';
const { GROWTH_RANGE, costWords, fmtDecimal, growthReadings, storedWords, usageFacts, withUsage } = await import('../src/lib/backupSize.ts');
const { fmtUsed, readoutWords, usagePoints, usageRuns, usageScale, usageWords } = await import('../src/lib/usage.ts');

const GB = 1e9;
const DAY = 86400;

test('sizes are decimal, as they are billed', () => {
  assert.equal(fmtDecimal(136.4 * GB), '136.4 GB');
  assert.equal(fmtDecimal(4.2e12), '4.2 TB');
  assert.equal(fmtDecimal(999_950), '1.0 MB');
  assert.equal(fmtDecimal(512), '512 B');
  assert.equal(fmtDecimal(0), '0 B');
});

test('old versions are named, known to be none, or unknown', () => {
  assert.equal(storedWords(136.4 * GB, 15 * GB), '136.4 GB, and 15.0 GB in old versions');
  assert.equal(storedWords(136.4 * GB, 0), '136.4 GB');
  assert.equal(storedWords(136.4 * GB, undefined), '136.4 GB, old versions unknown');
});

test('a cost is rough', () => {
  assert.equal(costWords(0.98273), 'about $0.98 a month');
  assert.equal(costWords(29.12), 'about $29 a month');
  assert.equal(costWords(9.996), 'about $10 a month');
  assert.equal(costWords(1234.5), 'about $1,235 a month');
  assert.equal(costWords(0.004), 'under $0.01 a month');
  assert.equal(costWords(0), '$0 a month');
});

const usage = {
  currentBytes: 136.4 * GB, oldBytes: 15 * GB, measuredAt: 'T', measuring: false, monthlyCost: 0.983,
  jobs: [{ id: 'a', addedBytes: 412e6 }, { id: 'b' }],
};
const row = (u, id = 'a') => usageFacts(u, id, (t) => `at ${t}`).map((f) => `${f.label}: ${f.values.join()}`);

test('the opened row: this job\'s own part of a repository jobs share, and no cost without a price', () => {
  assert.deepEqual(row(usage), [
    'Stored: 136.4 GB, and 15.0 GB in old versions', 'Added by the last run: 412.0 MB', 'Cost: about $0.98 a month', 'Measured: at T',
  ]);
  assert.deepEqual(row({ ...usage, monthlyCost: undefined, measuring: true }, 'b'), ['Stored: 136.4 GB, and 15.0 GB in old versions', 'Measured: Measuring now']);
  assert.deepEqual(row({ measuring: false, jobs: null }), ['Measured: never']);
  assert.deepEqual(row(undefined), []);
});

test('the size follows the repository', () => {
  const f = (label) => ({ label, values: ['x'] });
  assert.deepEqual(withUsage([f('Folders'), f('Repository'), f('Program')], [f('Stored')]).map((x) => x.label), ['Folders', 'Repository', 'Stored', 'Program']);
  assert.deepEqual(withUsage([f('Folders')], [f('Stored')]).map((x) => x.label), ['Folders', 'Stored']);
});

test('growth needs two days, and counts old versions only when every day has them', () => {
  const t = Date.parse('2026-12-01T00:00:00Z') / 1000;
  const days = [{ ts: t, currentBytes: 100 * GB, oldBytes: 10 * GB }, { ts: t + 7 * DAY, currentBytes: 120 * GB, oldBytes: 5 * GB }];
  assert.deepEqual(growthReadings({ ...usage, history: days.slice(0, 1) }), []);
  assert.deepEqual(growthReadings({ ...usage, history: days }).map((d) => d.mean / GB), [110, 125]);
  assert.deepEqual(growthReadings({ ...usage, history: [days[0], { ts: t + 7 * DAY, currentBytes: 120 * GB }] }).map((d) => d.mean / GB), [100, 120]);

  const now = t + 7 * DAY + 3600;
  const pts = usagePoints({ bytes: growthReadings({ ...usage, history: days }), sizeBytes: 0, bucket: DAY, since: 0, now });
  assert.equal(usageWords(pts, 0, null, GROWTH_RANGE, now, fmtDecimal, 'en-US').change, '+15.0 GB since Dec 1');
  assert.equal(readoutWords(pts[0], now, DAY, 'en-US', true, 'stored'), '110 GB stored on Dec 1');
  // A weekly backup is still one line.
  assert.deepEqual(usageRuns(pts, Infinity).map((r) => r.length), [2]);
});

test('the chart counts in GB when asked, and in GiB as before', () => {
  assert.equal(fmtUsed(47.3 * GB, true), '47.3 GB');
  assert.equal(fmtUsed(1024 ** 3), '1.00 GiB');
  assert.ok(usageScale(100 * GB, 125 * GB, 0, true).ticks.every((k) => k.label === null || /^\d+ GB$/.test(k.label)));
  assert.ok(usageScale(100 * GB, 125 * GB, 0).ticks.some((k) => k.label?.endsWith('GiB')));
});
