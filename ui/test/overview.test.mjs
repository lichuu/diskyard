import test from 'node:test';
import assert from 'node:assert/strict';
import { ago, headline, poolFill, shareLine, shareToneLabel, thingsToLookAt, worstFirst } from '../src/lib/overview.ts';

const now = Date.parse('2026-12-14T12:00:00Z');
const well = { inSync: true, includeActive: true, smbActive: true, nfsActive: true, problems: [], shares: [] };

test('ago speaks in the nearest plain unit', () => {
  assert.equal(ago(undefined, now), 'never');
  assert.equal(ago('nonsense', now), 'never');
  assert.equal(ago('2026-12-14T11:59:40Z', now), 'just now');
  assert.equal(ago('2026-12-14T11:59:00Z', now), '1 minute ago');
  assert.equal(ago('2026-12-14T09:00:00Z', now), '3 hours ago');
  assert.equal(ago('2026-12-13T10:00:00Z', now), 'yesterday');
  assert.equal(ago('2026-12-04T12:00:00Z', now), '10 days ago');
  assert.match(ago('2026-01-01T12:00:00Z', now), /^on /);
});

test('a share line leads with the backup and skips what never happened', () => {
  assert.equal(shareLine({ name: 'a', status: 'at_risk' }, now), 'No backup yet');
  assert.equal(
    shareLine({ name: 'a', status: 'protected', lastBackupAt: '2026-12-14T10:00:00Z', lastSnapshotAt: '2026-12-14T11:00:00Z', lastVerifiedAt: '2026-12-12T12:00:00Z' }, now),
    'Backed up 2 hours ago, snapshot 1 hour ago, checked 2 days ago',
  );
});

test('shares are listed worst first and labelled in plain words', () => {
  const order = worstFirst([
    { name: 'b', status: 'protected' },
    { name: 'c', status: 'warning' },
    { name: 'a', status: 'at_risk' },
    { name: 'a2', status: 'warning' },
  ]).map((s) => s.name);
  assert.deepEqual(order, ['a', 'a2', 'c', 'b']);
  assert.equal(shareToneLabel('protected'), 'Protected');
  assert.equal(shareToneLabel('at_risk'), 'At risk');
  assert.equal(shareToneLabel('anything else'), 'Needs a look');
});

test('nothing to look at means everything is working', () => {
  assert.deepEqual(thingsToLookAt(well), []);
  assert.deepEqual(headline([]), { text: 'Everything is working', tone: 'on' });
});

test('things to look at are counted, ordered and linked', () => {
  const items = thingsToLookAt({
    ...well,
    inSync: false,
    nfsActive: false,
    problems: ['Disk sdb is failing'],
    shares: [{ name: 'docs', status: 'at_risk' }, { name: 'media', status: 'protected' }],
  });
  assert.deepEqual(items.map((i) => i.tone), ['broken', 'broken', 'hold', 'hold']);
  assert.deepEqual(items[0], { text: 'Disk sdb is failing', tone: 'broken', href: '#/storage' });
  assert.equal(items[2].fix, 'shares');
  assert.equal(items[3].text, '"docs" is not fully protected.');
  assert.equal(items[3].href, '#/protection');
  assert.deepEqual(headline(items), { text: '4 things need a look', tone: 'broken' });

  const two = thingsToLookAt({ ...well, shares: [{ name: 'a', status: 'warning' }, { name: 'b', status: 'at_risk' }] });
  assert.equal(two[0].text, '2 shares are not fully protected.');
  assert.deepEqual(headline(two), { text: '1 thing needs a look', tone: 'hold' });
  assert.match(thingsToLookAt({ ...well, includeActive: false })[0].text, /diskyard setup/);
});

test('pool fill turns amber at 80% and red at 90%', () => {
  const gib = 1024 ** 3;
  const fmt = (n) => `${n / gib} GiB`;
  assert.deepEqual(poolFill({ sizeBytes: 100 * gib, usedBytes: 40 * gib }, fmt), { pct: 40, cls: '', text: '40 GiB of 100 GiB used' });
  assert.equal(poolFill({ sizeBytes: 100, usedBytes: 80 }, fmt).cls, 'warn');
  assert.equal(poolFill({ sizeBytes: 100, usedBytes: 95 }, fmt).cls, 'bad');
  assert.equal(poolFill({ sizeBytes: 100, usedBytes: 500 }, fmt).pct, 100);
  assert.deepEqual(poolFill({ sizeBytes: 0, usedBytes: 5 }, fmt), { pct: 0, cls: '', text: 'Size unknown' });
});
