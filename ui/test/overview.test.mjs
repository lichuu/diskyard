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

test('filesystems nobody has scrubbed are one chore, not three failures', async () => {
  const { thingsToLookAt: look } = await import('../src/lib/overview.ts');
  const items = look({
    ...well,
    problems: [
      'Btrfs filesystem a has never been scrubbed',
      'ZFS pool tank is degraded',
      'Btrfs filesystem b has never been scrubbed',
    ],
  });
  assert.deepEqual(items.map((i) => [i.text, i.tone]), [
    ['ZFS pool tank is degraded', 'broken'],
    ['2 filesystems have never been scrubbed.', 'hold'],
  ]);
  assert.equal(look({ ...well, problems: ['Btrfs filesystem a has never been scrubbed'] })[0].tone, 'hold');
});

test('space shows where files live: the combined pool with its disks, by folder name', async () => {
  const { spaceRows } = await import('../src/lib/overview.ts');
  const pool = (kind, name, mountpoint, members = []) => ({ kind, name, mountpoint, sizeBytes: 10, usedBytes: 1, members });
  const { rows, idle } = spaceRows([
    pool('lvm', 'pve'),
    pool('btrfs', 'btrfs-60a50438', '/mnt/disk1'),
    pool('btrfs', 'btrfs-9c44b902', '/mnt/disk3'),
    pool('btrfs', 'btrfs-5509e150', '/mnt/cache'),
    pool('btrfs', 'btrfs-e947cc53'),
    pool('zfs', 'tank', '/tank'),
    pool('mergerfs', 'user', '/mnt/user', [{ name: 'disk1', path: '/mnt/disk1' }, { name: 'disk3', path: '/mnt/disk3' }]),
  ]);
  assert.deepEqual(rows.map((r) => [r.title, r.parts.map((p) => p.title)]), [
    ['user', ['disk1', 'disk3']],
    ['cache', []],
    ['tank', []],
  ]);
  assert.equal(idle, 1);
});

test('shares in the same state are one protection row, worst first', async () => {
  const { protectionGroups } = await import('../src/lib/overview.ts');
  const groups = protectionGroups([
    { name: 'b', status: 'protected', lastBackupAt: '2026-12-14T10:00:00Z' },
    { name: 'photos', status: 'at_risk' },
    { name: 'a', status: 'protected', lastBackupAt: '2026-12-14T08:00:00Z' },
    { name: 'media', status: 'at_risk' },
  ], now);
  assert.deepEqual(groups, [
    { tone: 'broken', line: 'No backup yet', names: ['media', 'photos'] },
    { tone: 'on', line: 'Protected', names: ['a', 'b'] },
  ]);
});

test('a pool trend says how much it grew over the time it covers', async () => {
  const { usageTrend } = await import('../src/lib/overview.ts');
  const fmt = (b) => `${b} B`;
  const day = 86400;
  assert.equal(usageTrend([{ ts: 0, mean: 10 }], 1000, fmt), null);
  const grew = usageTrend([{ ts: 0, mean: 10 }, { ts: 5 * day, mean: 12 }, { ts: 10 * day, mean: 20 }], 1000, fmt, 100, 20);
  assert.equal(grew.text, '+100 B in 10 days');
  assert.equal(grew.points, '', 'three readings are words only, not a line');
  const six = [0, 2, 4, 6, 8, 10].map((d, i) => ({ ts: d * day, mean: 10 + i * 2 }));
  assert.equal(usageTrend(six, 1000, fmt, 100, 20).points, '0.0,18.0 20.0,14.8 40.0,11.6 60.0,8.4 80.0,5.2 100.0,2.0');
  assert.equal(usageTrend([{ ts: 0, mean: 20 }, { ts: 6 * 3600, mean: 15 }], 1000, fmt).text, '−50 B in 6 hours');
  const flat = usageTrend([{ ts: 0, mean: 19 }, { ts: 3 * day, mean: 19.00001 }], 1000, fmt, 100, 20);
  assert.equal(flat.text, 'No change in 3 days');
});
