import test from 'node:test';
import assert from 'node:assert/strict';
import { diskRole, folderName, groupDisks, placeName, poolWhat, sortPools } from '../src/lib/storageNames.ts';

// A machine like the owner's: two Btrfs data disks and a Btrfs cache pair
// under made-up names, SnapRAID with two parity disks, mergerfs over the
// data disks, a disk moved from elsewhere, the OS disk and two USB sticks.
const pools = [
  { kind: 'btrfs', name: 'btrfs-9c44b902', mountpoint: '/mnt/disk1', layout: 'single', members: [{ name: 'sdb', path: '/dev/sdb' }] },
  { kind: 'btrfs', name: 'btrfs-60a50438', mountpoint: '/mnt/disk2', layout: 'single', members: [{ name: 'sde', path: '/dev/sde' }] },
  { kind: 'btrfs', name: 'btrfs-5509e150', mountpoint: '/mnt/cache', layout: 'raid1', members: [{ name: 'sdg', path: '/dev/sdg' }, { name: 'sdh', path: '/dev/sdh' }] },
  {
    kind: 'snapraid', name: 'snapraid', layout: '2-data / 2-parity',
    members: [
      { name: 'parity', path: '/mnt/parity1/snapraid.parity' },
      { name: '2-parity', path: '/mnt/parity2/snapraid.2-parity' },
      { name: 'd1', path: '/mnt/disk1' },
      { name: 'd2', path: '/mnt/disk2' },
    ],
  },
  { kind: 'mergerfs', name: 'user', mountpoint: '/mnt/user', members: [{ name: 'disk1', path: '/mnt/disk1' }, { name: 'disk2', path: '/mnt/disk2' }] },
];

const fs = (mountpoint, fsType = 'btrfs', extra = {}) => [{ device: '/dev/x1', fsType, mountpoint, adoptable: true, inFstab: true, ...extra }];
const disk = (name, extra) => ({ name, available: false, health: 'ok', transport: 'sata', ...extra });

const disks = [
  disk('sda', { model: 'Ultra Fit', transport: 'usb', health: 'unknown', inUseBy: 'vfat filesystem' }),
  disk('sdb', { inUseBy: 'Btrfs filesystem btrfs-9c44b902, SnapRAID array, mergerfs pool user', hasFiles: true, filesystems: fs('/mnt/disk1') }),
  disk('sdc', { inUseBy: 'Btrfs filesystem (unnamed)', hasFiles: true, filesystems: [{ device: '/dev/sdc', fsType: 'btrfs', adoptable: true }] }),
  disk('sdd', { inUseBy: 'SnapRAID array', hasFiles: true, filesystems: fs('/mnt/parity1', 'xfs') }),
  disk('sde', { inUseBy: 'Btrfs filesystem btrfs-60a50438, SnapRAID array, mergerfs pool user', hasFiles: true, filesystems: fs('/mnt/disk2') }),
  disk('sdf', { inUseBy: 'SnapRAID array', hasFiles: true, filesystems: fs('/mnt/parity2', 'xfs') }),
  disk('sdg', { inUseBy: 'Btrfs filesystem btrfs-5509e150', hasFiles: true, filesystems: fs('/mnt/cache') }),
  disk('sdh', { inUseBy: 'Btrfs filesystem btrfs-5509e150', hasFiles: true, filesystems: fs('/mnt/cache') }),
  disk('sdi', { model: 'USB Mass Storage', transport: 'usb', health: 'unknown', inUseBy: 'exfat filesystem' }),
  disk('nvme0n1', { transport: 'nvme', inUseBy: 'the operating system' }),
];
const role = (name) => diskRole(disks.find((d) => d.name === name), pools);

test('a pool with a made-up name goes by its folder', () => {
  assert.equal(placeName(pools[0]), 'disk1');
  assert.equal(placeName(pools[2]), 'cache');
  assert.equal(placeName({ name: 'tank', mountpoint: '/mnt/tank' }), 'tank');
  assert.equal(placeName({ name: 'btrfs-9c44b902' }), 'btrfs-9c44b902');
  assert.equal(folderName('/mnt/disk1/'), 'disk1');
});

test('a data disk says the one thing that matters, without internal names', () => {
  assert.deepEqual([role('sdb').group, role('sdb').text], ['files', 'disk1, part of user, protected by parity']);
  assert.equal(role('sde').text, 'disk2, part of user, protected by parity');
  assert.equal(role('sdg').text, 'Part of cache');
  for (const d of disks) assert.doesNotMatch(diskRole(d, pools).text, /btrfs-[0-9a-f]/);
});

test('parity disks say Parity', () => {
  assert.deepEqual([role('sdd').group, role('sdd').text], ['parity', 'Parity']);
  assert.deepEqual([role('sdf').group, role('sdf').text], ['parity', 'Parity']);
});

test('the system disk, USB sticks and a disk with files nobody took over', () => {
  assert.deepEqual([role('nvme0n1').group, role('nvme0n1').text], ['system', 'System disk']);
  assert.deepEqual([role('sda').group, role('sda').text], ['system', 'FAT filesystem']);
  assert.deepEqual([role('sdi').group, role('sdi').text], ['system', 'exFAT filesystem']);
  assert.deepEqual([role('sdc').group, role('sdc').text], ['files', 'Has files, Btrfs']);
});

test('disks with files come first, then parity, unused, and system and USB last', () => {
  const blank = disk('sdj', { available: true });
  const groups = groupDisks([...disks, blank], pools);
  assert.deepEqual(groups.map((g) => g.label), ['Your files', 'Parity', 'Not in use', 'System and USB']);
  assert.deepEqual(groups[0].disks.map((x) => x.disk.name), ['sdb', 'sde', 'sdc', 'sdg', 'sdh']);
  assert.deepEqual(groups[1].disks.map((x) => x.disk.name), ['sdd', 'sdf']);
  assert.deepEqual(groups[2].disks.map((x) => [x.disk.name, x.role.text]), [['sdj', 'Empty']]);
  assert.deepEqual(groups[3].disks.map((x) => x.disk.name), ['nvme0n1', 'sda', 'sdi']);
  assert.equal(groupDisks([disks[9]], pools)[0].label, 'System');
});

test('the demo machine: a ZFS mirror, mergerfs over SnapRAID, a folder mount', () => {
  const demoPools = [
    { kind: 'zfs', name: 'tank', mountpoint: '/mnt/tank', layout: 'mirror', members: [{ name: 'sda' }, { name: 'sdb' }] },
    { kind: 'mergerfs', name: 'storage', mountpoint: '/srv/storage', members: [{ name: 'disk1', path: '/mnt/disk1' }, { name: 'disk2', path: '/mnt/disk2' }] },
    { kind: 'snapraid', name: 'snapraid', members: [{ name: 'parity', path: '/mnt/parity1/snapraid.parity' }, { name: 'd1', path: '/mnt/disk1' }, { name: 'd2', path: '/mnt/disk2' }] },
  ];
  const r = (d) => diskRole(d, demoPools);
  assert.equal(r(disk('sda', { inUseBy: 'ZFS pool tank' })).text, 'Part of tank');
  assert.equal(r(disk('sde', { inUseBy: 'mergerfs pool storage, SnapRAID array, mounted at /mnt/disk1', filesystems: fs('/mnt/disk1', 'ext4') })).text, 'disk1, part of storage, protected by parity');
  assert.equal(r(disk('sdg', { inUseBy: 'SnapRAID array, mounted at /mnt/parity1', filesystems: fs('/mnt/parity1', 'ext4') })).text, 'Parity');
  assert.deepEqual(r(disk('sdx', { inUseBy: 'mounted at /srv/backup' })), { group: 'files', text: 'Files at /srv/backup', pools: [] });
  // In SnapRAID with no folder to tell which part: said plainly, not guessed.
  assert.equal(r(disk('sdy', { inUseBy: 'SnapRAID array' })).text, 'In the parity set');
  assert.equal(r(disk('sdz', { inUseBy: 'LVM physical volume' })).group, 'free');
  assert.equal(r(disk('sdq', { health: 'failing' })).text, 'Empty, failing');
});

test('what a pool is, in plain words', () => {
  assert.equal(poolWhat(pools[0], pools), 'One disk');
  assert.equal(poolWhat(pools[2], pools), '2 disks, two copies of every file');
  assert.equal(poolWhat(pools[3], pools), 'Protects 2 disks with 2 parity disks');
  assert.equal(poolWhat(pools[4], pools), 'Joins disk1 and disk2');
  assert.equal(poolWhat({ kind: 'zfs', name: 't', layout: 'mirror', members: [{ name: 'a' }, { name: 'b' }] }), 'Mirror of 2 disks');
  assert.equal(poolWhat({ kind: 'zfs', name: 't', layout: 'raidz2', members: [1, 2, 3, 4].map((n) => ({ name: `d${n}` })) }), '4 disks, survives two failing');
  assert.equal(poolWhat({ kind: 'mdadm', name: 'md0', layout: 'raid1', members: [{ name: 'a' }, { name: 'b' }] }), 'Mirror of 2 disks');
  assert.equal(poolWhat({ kind: 'lvm', name: 'vg', layout: 'lvm', members: [{ name: 'a' }, { name: 'b' }] }), '2 disks joined, no copies');
  assert.equal(poolWhat({ kind: 'snapraid', name: 's', members: [{ name: 'parity' }, { name: 'd1' }] }), 'Protects 1 disk with 1 parity disk');
  const many = ['a', 'b', 'c', 'd', 'e'].map((n) => ({ name: n, path: `/mnt/${n}` }));
  assert.equal(poolWhat({ kind: 'mergerfs', name: 'm', members: many }), 'Joins a, b, c and 2 more');
});

test('pools are listed joined folders first, parity sets last, by name', () => {
  assert.deepEqual(sortPools(pools).map(placeName), ['user', 'cache', 'disk1', 'disk2', 'snapraid']);
});

test('a disk row is quiet unless its health says something', async () => {
  const { diskBadge } = await import('../src/lib/storageNames.ts');
  assert.equal(diskBadge({ health: 'ok' }), null);
  assert.equal(diskBadge({ health: 'asleep', lastHealth: 'ok' }), null);
  assert.equal(diskBadge({ health: 'asleep' }), null);
  assert.deepEqual(diskBadge({ health: 'asleep', lastHealth: 'warning' }), { tone: 'hold', label: 'Wearing out' });
  assert.deepEqual(diskBadge({ health: 'failing' }), { tone: 'broken', label: 'Failing' });
  assert.deepEqual(diskBadge({ health: 'unknown', transport: 'sata' }), { tone: '', label: 'Health unknown' });
  assert.equal(diskBadge({ health: 'unknown', transport: 'usb' }), null);
});
