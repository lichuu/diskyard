import test from 'node:test';
import assert from 'node:assert/strict';

// Time labels are local time: pin it so the tests read the same everywhere.
process.env.TZ = 'UTC';
const {
  defaultUsageRange, durationWords, firstReading, fmtUsed, fullIn, readoutWords, steadiness, timeTicks,
  usagePoints, usageRange, usageRanges, usageRuns, usageScale, usageWords, whenWords, REACH,
} = await import('../src/lib/usage.ts');

const GiB = 1024 ** 3;
const TiB = 1024 ** 4;
const HOUR = 3600;
const DAY = 86400;
const now = Date.parse('2026-12-14T15:05:00Z') / 1000;
const fmt = (b) => `${Math.round(b / GiB)} GiB`;
const line = (n, from, every, start, perStep) =>
  Array.from({ length: n }, (_, i) => ({ ts: from + i * every, from: from + i * every, used: start + i * perStep }));

test('readings become bytes: kept bytes win, a percent is of today\'s size, means sit mid-bucket, the pool now ends the line', () => {
  const pts = usagePoints({
    pct: [{ ts: now - 3 * HOUR, mean: 50 }, { ts: now - 2 * HOUR, mean: 51 }, { ts: now - 9 * DAY, mean: 10 }],
    bytes: [{ ts: now - 2 * HOUR, mean: 520 * GiB }, { ts: now - HOUR, mean: 530 * GiB }, { ts: now - 20 * 60, mean: 532 * GiB }],
    sizeBytes: 1000 * GiB,
    bucket: HOUR,
    since: now - 7 * DAY,
    now,
    live: { ts: now, used: 535 * GiB },
  });
  assert.deepEqual(pts.map((p) => [p.ts - now, p.from - now, p.used / GiB, Boolean(p.now)]), [
    [-3 * HOUR + 1800, -3 * HOUR, 500, false],
    [-2 * HOUR + 1800, -2 * HOUR, 520, false],
    [-HOUR + 1800, -HOUR, 530, false],
    // The hour under way is twenty minutes old: its mean covers those twenty minutes.
    [-600, -1200, 532, false],
    [0, 0, 535, true],
  ]);
  // A storage report no newer than the last reading adds nothing.
  const raw = usagePoints({ bytes: [{ ts: now - 30, mean: GiB }], sizeBytes: 10 * GiB, bucket: 0, since: now - DAY, now, live: { ts: now, used: GiB } });
  assert.equal(raw.length, 1);
  assert.deepEqual(usagePoints({ pct: [{ ts: now - HOUR, mean: 5 }], sizeBytes: 0, bucket: 0, since: now - DAY, now }), []);
});

test('a gap of missed readings splits the line', () => {
  const pts = [0, 300, 600, 3 * HOUR, 3 * HOUR + 300].map((t) => ({ ts: t, from: t, used: 1 }));
  assert.deepEqual(usageRuns(pts, 0).map((r) => r.length), [3, 2]);
  assert.deepEqual(usageRuns(pts, HOUR).map((r) => r.length), [5]);
});

test('the oldest reading comes from the finest record that still reaches it', () => {
  const key = 'pool_used_pct:btrfs:a';
  const s = (t) => ({ [key]: [{ ts: t, mean: 1 }] });
  assert.equal(firstReading({ raw: s(now - 5 * HOUR), hourly: s(now - 6 * HOUR), daily: s(now - 20 * HOUR) }, [key], now), now - 5 * HOUR);
  assert.equal(firstReading({ raw: s(now - DAY), hourly: s(now - 3 * DAY), daily: s(now - 4 * DAY) }, [key], now), now - 3 * DAY);
  assert.equal(firstReading({ raw: s(now - DAY), hourly: s(now - 7 * DAY), daily: s(now - 100 * DAY) }, [key], now), now - 100 * DAY);
  assert.equal(firstReading({ daily: s(now - 3 * DAY) }, [key], now), now - 3 * DAY);
  assert.equal(firstReading({ raw: s(now - HOUR) }, ['other'], now), null);
});

test('a range gets a button once the history clearly outlasts the shorter one', () => {
  assert.deepEqual(usageRanges(null, now), []);
  assert.deepEqual(usageRanges(now - 20 * HOUR, now), ['24h']);
  assert.deepEqual(usageRanges(now - 2 * DAY, now), ['24h', '7d']);
  assert.deepEqual(usageRanges(now - 11 * DAY, now), ['24h', '7d', '30d']);
  assert.deepEqual(usageRanges(now - 60 * DAY, now), ['24h', '7d', '30d', '1y']);
  assert.equal(defaultUsageRange([]), '24h');
  assert.equal(defaultUsageRange(['24h', '7d']), '7d');
  assert.equal(defaultUsageRange(['24h', '7d', '30d', '1y']), '30d');
});

test('the scale shows a small change as small and a nearly full pool against its size', () => {
  // 220 GiB on a 25 TiB pool: the span is a fortieth of the pool, not the change.
  const user = usageScale(4.9 * TiB, 5.12 * TiB, 25 * TiB);
  assert.equal(user.full, false);
  assert.ok(user.hi - user.lo >= 25 * TiB / 40, 'a fortieth of the pool at least');
  assert.ok(user.lo < 4.9 * TiB && user.hi > 5.12 * TiB);
  // Three lines: the middle one is not labelled, so the labels have room.
  assert.deepEqual(user.ticks.map((t) => t.label), ['4.8 TiB', null, '5.2 TiB']);
  // Nothing changing: a flat line in the middle, every other line labelled.
  const flat = usageScale(5.1 * TiB, 5.1 * TiB, 25 * TiB);
  assert.ok(Math.abs((flat.lo + flat.hi) / 2 - 5.1 * TiB) < 1e-6 * TiB);
  assert.deepEqual(flat.ticks.map((t) => t.label), ['4.8 TiB', null, '5.2 TiB', null]);
  // 468 of 477 GiB: the top is where the pool is full, and no line crowds it.
  const cache = usageScale(391 * GiB, 468 * GiB, 477 * GiB);
  assert.equal(cache.full, true);
  assert.equal(cache.hi, 477 * GiB);
  assert.ok(cache.lo <= 391 * GiB);
  assert.deepEqual(cache.ticks.map((t) => t.label), ['400 GiB', '450 GiB']);
  // Never below empty.
  const empty = usageScale(0, 2 * GiB, 1000 * GiB);
  assert.equal(empty.lo, 0);
  assert.ok(empty.ticks.every((t) => t.value >= 0));
});

test('time labels fall on round hours, days and months', () => {
  const day = timeTicks(now - DAY, now, 4, 'en-US');
  assert.deepEqual(day.map((t) => t.label), ['6 PM', 'Dec 14', '6 AM', '12 PM']);
  const week = timeTicks(now - 7 * DAY, now, 7, 'en-US');
  assert.deepEqual(week.map((t) => t.label), ['Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun', 'Mon']);
  const month = timeTicks(now - 30 * DAY, now, 5, 'en-US');
  assert.deepEqual(month.map((t) => t.label), ['Nov 16', 'Nov 23', 'Nov 30', 'Dec 7', 'Dec 14']);
  // A new year is named by its number.
  const year = timeTicks(now - 365 * DAY, now, 5, 'en-US');
  assert.deepEqual(year.map((t) => t.label), ['2026', 'Apr', 'Jul', 'Oct']);
  assert.deepEqual(timeTicks(Date.parse('2026-11-01T00:00:00Z') / 1000, Date.parse('2027-03-01T00:00:00Z') / 1000, 3, 'en-US').map((t) => t.label), ['Nov', '2027', 'Mar']);
});

test('words for when: a time today, yesterday or tomorrow by name, a date before that', () => {
  assert.equal(whenWords(now - 2 * HOUR, now, 0, 'en-US'), '1:05 PM');
  assert.equal(whenWords(now - 20 * HOUR, now, 0, 'en-US'), '7:05 PM yesterday');
  assert.equal(whenWords(now + 9 * HOUR, now, 0, 'en-US'), '12:05 AM tomorrow');
  assert.equal(whenWords(now - 3 * DAY, now, HOUR, 'en-US'), 'Dec 11, 3 PM');
  // A day's mean starts at midnight UTC; the day is named by its middle.
  const dec11 = Date.parse('2026-12-11T00:00:00Z') / 1000;
  assert.equal(whenWords(dec11, now, DAY, 'en-US'), 'Dec 11');
  assert.equal(readoutWords({ ts: now - HOUR, from: now - HOUR, used: 5.123 * TiB }, now, 0, 'en-US'), '5.12 TiB used at 2:05 PM');
  assert.equal(readoutWords({ ts: dec11 + DAY / 2, from: dec11, used: 468 * GiB }, now, DAY, 'en-US'), '468 GiB used on Dec 11');
  assert.equal(readoutWords({ ts: now, from: now, used: 47.31 * GiB, now: true }, now, 0, 'en-US'), '47.3 GiB used now');
  assert.equal(fmtUsed(0), '0 B');
});

test('full at this rate: the time left at the rate the line shows', () => {
  // 10 GiB a day for 10 days, 500 GiB free: 50 days.
  const steady = line(11, now - 10 * DAY, DAY, 400 * GiB, 10 * GiB);
  assert.equal(Math.round(fullIn(steady, 1000 * GiB)), 50 * DAY);
  assert.ok(steadiness(steady) > 0.999);
  // The same growth seen for one day does not say where it is in 50 days.
  const oneDay = line(25, now - DAY, HOUR, 490 * GiB, (10 * GiB) / 24);
  assert.ok(50 * DAY > REACH * DAY);
  assert.equal(fullIn(oneDay, 1000 * GiB), null);
  // A day is enough to say it is full in hours: 240 GiB in a day, 60 GiB free.
  const fast = line(25, now - DAY, HOUR, 300 * GiB, 10 * GiB);
  assert.equal(Math.round(fullIn(fast, 600 * GiB)), 6 * HOUR);
  // A rate seen for ten days reaches 300 days ahead, and no further.
  const slow = line(11, now - 10 * DAY, DAY, 400 * GiB, 2 * GiB);
  assert.equal(Math.round(fullIn(slow, 400 * GiB + 20 * GiB + 299 * 2 * GiB)), 299 * DAY);
  assert.equal(fullIn(slow, 400 * GiB + 20 * GiB + 301 * 2 * GiB), null);
});

test('full at this rate needs a steady climb that is not already over', () => {
  const size = 1000 * GiB;
  assert.equal(fullIn(line(11, now - 10 * DAY, DAY, 600 * GiB, -5 * GiB), size), null, 'shrinking');
  assert.equal(fullIn(line(11, now - 10 * DAY, DAY, 600 * GiB, 0), size), null, 'flat');
  // One copy at the end is not a rate.
  const jump = line(24, now - DAY, HOUR, 500 * GiB, 0);
  jump[23] = { ...jump[23], used: 700 * GiB };
  assert.ok(steadiness(jump) < 0.5);
  assert.equal(fullIn(jump, size), null);
  // Filling up by day and moved off at night.
  const cycles = Array.from({ length: 7 * 24 }, (_, i) => ({ ts: now - 7 * DAY + i * HOUR, from: 0, used: (400 + 4 * (i % 24)) * GiB }));
  assert.ok(steadiness(cycles) < 0.5);
  assert.equal(fullIn(cycles, size), null);
  // Already full, too short, too far ahead.
  assert.equal(fullIn(line(11, now - 10 * DAY, DAY, 990 * GiB, 0.5 * GiB), size), null, 'full');
  assert.equal(fullIn(line(3, now - HOUR, 1800, 500 * GiB, GiB), size), null, 'an hour');
  assert.equal(fullIn(line(400, now - 400 * DAY, DAY, 100 * GiB, 0.1 * GiB), size), null, 'over five years');
  assert.equal(fullIn(line(2, now - DAY, DAY, 100 * GiB, GiB), size), null, 'two readings');
});

test('time left in plain words', () => {
  assert.equal(durationWords(20 * 60), 'under an hour');
  assert.equal(durationWords(HOUR + 60), 'about an hour');
  assert.equal(durationWords(5 * HOUR), 'about 5 hours');
  assert.equal(durationWords(40 * HOUR), 'about 2 days');
  assert.equal(durationWords(45 * DAY), 'about 45 days');
  assert.equal(durationWords(120 * DAY), 'about 4 months');
  assert.equal(durationWords(800 * DAY), 'about 2 years');
});

test('the words say how much it changed over what time, and when it is full if that is known', () => {
  const day = usageRange('24h');
  const grew = line(289, now - DAY, 300, 4.9 * TiB, (218 * GiB) / 288);
  const w = usageWords(grew, 25 * TiB, day, now, fmt, 'en-US');
  assert.equal(w.change, '+218 GiB in 24 hours');
  assert.equal(w.full, null, 'a day does not carry four months');
  // History that starts inside the range says since when.
  const cache = line(73, now - 6 * HOUR, 300, 391 * GiB, (77 * GiB) / 72);
  const c = usageWords(cache, 477 * GiB, day, now, fmt, 'en-US');
  assert.equal(c.change, '+77 GiB since 9:05 AM');
  assert.equal(c.full, 'Full in under an hour at this rate');
  assert.ok(c.fullInSeconds > 0 && c.fullInSeconds < HOUR);
  const fell = usageWords(line(30, now - 29 * DAY, DAY, 500 * GiB, -2 * GiB), 1000 * GiB, usageRange('30d'), now, fmt, 'en-US');
  assert.equal(fell.change, '−58 GiB in 30 days');
  const same = usageWords(line(30, now - 29 * DAY, DAY, 500 * GiB, 0), 1000 * GiB, usageRange('30d'), now, fmt, 'en-US');
  assert.equal(same.change, 'No change in 30 days');
  assert.equal(usageWords(line(1, now, 1, GiB, 0), 10 * GiB, day, now, fmt), null);
});
