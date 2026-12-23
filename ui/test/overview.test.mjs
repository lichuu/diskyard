import test from 'node:test';
import assert from 'node:assert/strict';
import { SHARE_GROUPS, ago, headline, namesLine, poolFill, shareGroupOf, shareGroups, shareLine, shareToneLabel, thingsToLookAt, worstFirst } from '../src/lib/overview.ts';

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
  assert.equal(shareToneLabel('protected'), 'Backed up');
  assert.equal(shareToneLabel('not_needed'), 'No backup needed');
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
  assert.equal(items[3].text, '"docs" is not backed up.');
  assert.equal(items[3].href, '#/protection');
  assert.deepEqual(headline(items), { text: '4 things need a look', tone: 'broken' });

  const two = thingsToLookAt({ ...well, shares: [{ name: 'a', status: 'warning' }, { name: 'b', status: 'at_risk' }] });
  assert.equal(two[0].text, '2 shares are not backed up.');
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
    { tone: 'broken', line: 'No backup yet', names: ['media', 'photos'], group: 'not-backed-up' },
    { tone: 'on', line: 'Backed up', names: ['a', 'b'], group: 'backed-up' },
  ]);
  // One line can hold shares of two groups: it leads to the first of them.
  const at = '2026-12-14T10:00:00Z';
  const mixed = protectionGroups([
    { name: 'a', status: 'warning', backedUp: true, lastBackupAt: at, lastBackupStatus: 'ok' },
    { name: 'b', status: 'warning', backedUp: false, lastBackupAt: at, lastBackupStatus: 'ok' },
  ], now);
  assert.deepEqual(mixed.map((g) => [g.names, g.group]), [[['a', 'b'], 'not-backed-up']]);
});

test('a share that needs no backup is never a thing to look at and sorts last, in a neutral tone', async () => {
  const { protectionGroups } = await import('../src/lib/overview.ts');
  const shares = [
    { name: 'scratch', status: 'not_needed', backedUp: false },
    { name: 'media', status: 'protected', backedUp: true },
  ];
  assert.deepEqual(thingsToLookAt({ ...well, shares }), []);
  assert.deepEqual(worstFirst(shares).map((s) => s.name), ['media', 'scratch']);
  assert.deepEqual(protectionGroups(shares, now), [
    { tone: 'on', line: 'Backed up', names: ['media'], group: 'backed-up' },
    { tone: 'none', line: 'No backup needed', names: ['scratch'], group: 'no-backup-needed' },
  ]);
});

test('shares are not backed up, not checked or failing, each counted apart', () => {
  const look = (shares) => thingsToLookAt({ ...well, shares }).map((i) => [i.tone, i.text, i.href]);
  assert.deepEqual(
    look([
      { name: 'a', status: 'at_risk', backedUp: false },
      { name: 'b', status: 'warning', backedUp: false },
      { name: 'c', status: 'warning', backedUp: true },
      { name: 'd', status: 'warning', backedUp: true },
      { name: 'e', status: 'at_risk', backedUp: true },
      { name: 'f', status: 'protected', backedUp: true },
      { name: 'g', status: 'not_needed', backedUp: false },
      { name: 'i', status: 'at_risk', backedUp: false, lastBackupStatus: 'failed' },
    ]),
    [
      ['broken', 'The backup of "i" is failing.', '#/protection'],
      ['broken', 'The backup check for "e" is failing.', '#/protection'],
      ['hold', '2 shares are not backed up.', '#/protection'],
      ['hold', 'The backup of 2 shares has not been checked.', '#/protection'],
    ],
  );
  assert.deepEqual(look([{ name: 'c', status: 'warning', backedUp: true }]), [
    ['hold', 'The backup of "c" has not been checked.', '#/protection'],
  ]);
  assert.deepEqual(look([{ name: 'e', status: 'at_risk', backedUp: true }, { name: 'h', status: 'at_risk', backedUp: true }]), [
    ['broken', 'The backup check for 2 shares is failing.', '#/protection'],
  ]);
});

test('a check that is older than the backup is out of date, not missing', () => {
  const backed = { status: 'warning', backedUp: true, lastBackupStatus: 'ok' };
  const old = { ...backed, lastVerifiedAt: '2026-12-01T10:00:00Z', lastVerifiedSummary: 'stale: ok' };
  const look = (shares) => thingsToLookAt({ ...well, shares }).map((i) => [i.tone, i.text]);
  assert.deepEqual(look([{ name: 'a', ...old }]), [['hold', 'The backup check for "a" is out of date.']]);
  assert.deepEqual(look([{ name: 'a', ...old }, { name: 'b', ...old }, { name: 'c', ...backed }]), [
    ['hold', 'The backup of "c" has not been checked.'],
    ['hold', 'The backup check for 2 shares is out of date.'],
  ]);
});

test('every share is in one group, in a fixed order, and the bell says the same as the row', () => {
  const shares = [
    { name: 'g', status: 'not_needed', backedUp: false },
    { name: 'f', status: 'protected', backedUp: true },
    { name: 'e', status: 'warning', backedUp: true, lastVerifiedAt: '2026-12-01T10:00:00Z' },
    { name: 'd', status: 'warning', backedUp: true },
    { name: 'c2', status: 'at_risk', backedUp: false },
    { name: 'c1', status: 'warning', backedUp: false },
    { name: 'b', status: 'at_risk', backedUp: true },
    { name: 'a', status: 'at_risk', backedUp: false, lastBackupStatus: 'failed' },
  ];
  const groups = shareGroups(shares);
  assert.deepEqual(groups.map((g) => g.id), [...SHARE_GROUPS]);
  assert.deepEqual(groups.map((g) => g.tone), ['broken', 'broken', 'hold', 'hold', 'hold', 'on', 'none']);
  assert.deepEqual(groups.flatMap((g) => g.shares.map((s) => s.name)), ['a', 'b', 'c1', 'c2', 'd', 'e', 'f', 'g']);
  assert.equal(shareGroupOf(shares[0]), 'no-backup-needed');
  const items = thingsToLookAt({ ...well, shares });
  assert.deepEqual(items.map((i) => i.text), groups.slice(0, 5).map((g) => g.text));
  assert.deepEqual(items.map((i) => i.group), groups.slice(0, 5).map((g) => g.id));
  assert.deepEqual(items[2].shareNames, ['c1', 'c2']);
  assert.deepEqual(groups.slice(5).map((g) => g.text), ['1 share is backed up', '1 share needs no backup']);
  const twice = shareGroups([shares[0], shares[1], { ...shares[0], name: 'h' }, { ...shares[1], name: 'i' }]);
  assert.deepEqual(twice.map((g) => g.text), ['2 shares are backed up', '2 shares need no backup']);
  assert.deepEqual(shareGroups([]), []);
});

test('up to four names are listed, then three and how many more', () => {
  assert.equal(namesLine(['a', 'b', 'c', 'd']), 'a, b, c, d');
  assert.equal(namesLine(['a', 'b', 'c', 'd', 'e']), 'a, b, c and 2 more');
});

test('a readiness kept from before backedUp existed still reads', () => {
  const items = thingsToLookAt({
    ...well,
    shares: [
      { name: 'a', status: 'warning', lastBackupStatus: 'ok' },
      { name: 'b', status: 'warning' },
      { name: 'c', status: 'protected', lastBackupStatus: 'ok' },
    ],
  });
  assert.deepEqual(items.map((i) => i.text), ['"b" is not backed up.', 'The backup of "a" has not been checked.']);
});

test('a SnapRAID sync that is due is amber, a missing disk is red', () => {
  const facts = { inSync: true, includeActive: true, smbActive: true, nfsActive: true, shares: [] };
  const tone = (p) => thingsToLookAt({ ...facts, problems: [p] })[0].tone;
  assert.equal(tone('SnapRAID parity is out of date. Run a sync.'), 'hold');
  assert.equal(tone('SnapRAID parity could not be checked (exit code 1)'), 'hold');
  assert.equal(tone('SnapRAID data disk d1 is missing / not mounted'), 'broken');
  assert.equal(tone('SnapRAID: error reading /mnt/disk1'), 'broken');
});

test('attempt timestamps never turn failed, canceled or outdated runs into successful backups', () => {
  const share = { name: 'docs', status: 'at_risk', backedUp: false, lastBackupAt: '2026-12-14T10:00:00Z' };
  for (const [lastBackupStatus, line] of [
    ['failed', 'Backup failed 2 hours ago'],
    ['canceled', 'Backup canceled 2 hours ago'],
    ['stale', 'Backup out of date'],
    ['overdue', 'Backup overdue'],
    ['disabled', 'Backup disabled'],
    ['unknown', 'Backup status unknown'],
  ]) {
    assert.equal(shareLine({ ...share, lastBackupStatus }, now), line);
  }
  assert.equal(shareLine({ name: 'docs', status: 'warning', lastBackupStatus: 'disabled' }, now), 'Backup disabled');
  assert.equal(shareLine({ ...share, lastBackupStatus: 'failed', backedUp: true }, now), 'Backup failed 2 hours ago');
  assert.equal(shareLine({
    ...share, backedUp: true, lastBackupStatus: 'ok', lastVerifiedAt: '2026-12-14T11:00:00Z',
    lastVerifiedSummary: 'failed: unreadable file',
  }, now), 'Backed up 2 hours ago, check failed 1 hour ago');
});

test('an unavailable protection report cannot give the all-clear', () => {
  const unavailable = thingsToLookAt({ ...well, shares: null });
  assert.deepEqual(unavailable, [{ text: 'Could not check backup protection.', tone: 'hold', href: '#/protection' }]);
  assert.equal(headline(unavailable).tone, 'hold');
  assert.equal(headline(thingsToLookAt({ ...well, shares: [] })).tone, 'on');
});
