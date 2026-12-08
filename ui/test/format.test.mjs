// The small formatters, run with `npm test` (node --test, no dependencies).
import test from 'node:test';
import assert from 'node:assert/strict';
import { actorName, ago, bytes, runtime, scheduleText, took, until } from '../src/lib/format.ts';

const now = Date.parse('2026-01-10T12:00:00Z');
const at = (seconds) => new Date(now + seconds * 1000).toISOString();

test('bytes counts in powers of ten', () => {
  assert.equal(bytes(null), '');
  assert.equal(bytes(0), '0 B');
  assert.equal(bytes(999), '999 B');
  assert.equal(bytes(1000), '1.0 kB');
  assert.equal(bytes(1500000), '1.5 MB');
  assert.equal(bytes(250e9), '250 GB');
  assert.equal(bytes(4e12), '4.0 TB');
  assert.equal(bytes(3e18), '3000 PB');
});

test('ago', () => {
  assert.equal(ago(null, now), '');
  assert.equal(ago('nonsense', now), '');
  assert.equal(ago(at(-5), now), 'just now');
  assert.equal(ago(at(30), now), 'just now', 'a clock a little ahead is not the future');
  assert.equal(ago(at(-60), now), '1 minute ago');
  assert.equal(ago(at(-600), now), '10 minutes ago');
  assert.equal(ago(at(-3600), now), '1 hour ago');
  assert.equal(ago(at(-47 * 3600), now), '47 hours ago');
  assert.equal(ago(at(-48 * 3600), now), '2 days ago');
});

test('until', () => {
  assert.equal(until(undefined, now), '');
  assert.equal(until(at(-100), now), 'any moment');
  assert.equal(until(at(60), now), 'in 1 minute');
  assert.equal(until(at(3 * 3600), now), 'in 3 hours');
  assert.equal(until(at(72 * 3600), now), 'in 3 days');
});

test('took', () => {
  assert.equal(took(null), '');
  assert.equal(took(0.2), '1 second');
  assert.equal(took(1), '1 second');
  assert.equal(took(41), '41 seconds');
  assert.equal(took(41 * 60), '41 minutes');
  assert.equal(took(125 * 60), '2 h 5 min');
});

test('runtime', () => {
  assert.equal(runtime(null), '');
  assert.equal(runtime(1), '1 hour');
  assert.equal(runtime(40), '40 hours');
  assert.equal(runtime(480), '20 days');
  assert.equal(runtime(27861), '3.2 years');
});

test('scheduleText', () => {
  assert.equal(scheduleText({ at: '02:00', days: [], dayOfMonth: 0 }), '02:00 every day');
  assert.equal(scheduleText({ at: '02:00', days: null }), '02:00 every day');
  assert.equal(scheduleText({ at: '03:00', days: [], dayOfMonth: 1 }), '03:00 on day 1 of every month');
  assert.equal(scheduleText({ at: '04:00', days: ['sun'] }), '04:00 on Sundays');
  assert.equal(scheduleText({ at: '04:00', days: ['thu', 'mon'] }), '04:00 on Mondays and Thursdays');
  assert.equal(scheduleText({ at: '04:00', days: ['mon', 'wed', 'fri'] }), '04:00 on Mondays, Wednesdays and Fridays');
  assert.equal(scheduleText({ at: '04:00', days: ['mon', 'tue', 'wed', 'thu', 'fri'] }), '04:00 on weekdays');
  assert.equal(scheduleText({ at: '04:00', days: ['sun', 'sat'] }), '04:00 at weekends');
  assert.equal(scheduleText({ at: '04:00', days: ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'] }), '04:00 every day');
});

test('actorName shows a person, not an id', () => {
  assert.deepEqual(actorName('sub:1b2c-3d <ann@example.com>'), { name: 'ann@example.com', full: 'sub:1b2c-3d <ann@example.com>' });
  assert.equal(actorName('sub:1b2c-3d').name, 'Single sign-on account');
  assert.equal(actorName('key:assistant').name, 'API key assistant');
  assert.deepEqual(actorName('admin'), { name: 'admin', full: '' });
  assert.equal(actorName('').name, 'Someone');
});
