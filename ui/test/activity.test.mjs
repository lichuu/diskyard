import test from 'node:test';
import assert from 'node:assert/strict';
import { activityQuery } from '../src/lib/activity.ts';

test('the activity tiles ask for their own series, and thin only the day of 15 s readings', () => {
  const series = ['cpu_pct', 'mem_pct', 'disk_mbps', 'net_mbps'];
  assert.deepEqual(activityQuery('24h'), { range: '24h', series, points: 600 });
  for (const range of ['1h', '7d', '30d', '90d', '1y', '2y']) assert.deepEqual(activityQuery(range), { range, series });
});
