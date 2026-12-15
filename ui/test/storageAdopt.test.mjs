import test from 'node:test';
import assert from 'node:assert/strict';
import {
  defaultAdoptFolder,
  diskActionWords,
  diskFiles,
  diskInArray,
  diskMainAction,
  diskMoreActions,
  diskUse,
  fsLabel,
  keepableDisks,
} from '../src/lib/storageView.ts';
import { buildStorageOpRequest, planNotes } from '../src/lib/storage.ts';

const fs = (over = {}) => ({ device: '/dev/sdh1', fsType: 'btrfs', label: 'disk3', uuid: 'u', sizeBytes: 4e12, adoptable: true, ...over });
const disk = (over = {}) => ({ name: 'sdh', path: '/dev/sdh', available: false, hasFiles: true, filesystems: [fs()], ...over });

const unmounted = disk();
const looking = disk({ filesystems: [fs({ mountpoint: '/mnt/disk3', readOnly: true })], inUseBy: 'mounted at /mnt/disk3' });
const inUse = disk({ filesystems: [fs({ mountpoint: '/mnt/disk3', inFstab: true })], inUseBy: 'mounted at /mnt/disk3' });
const pooled = disk({ filesystems: [fs({ mountpoint: '/mnt/disk3', inFstab: true })], inUseBy: 'mounted at /mnt/disk3, mergerfs pool media' });
const pools = [{ label: 'mergerfs pool media', name: 'media', kind: 'mergerfs' }, { label: 'SnapRAID array', name: 'snapraid', kind: 'snapraid' }];

test('a disk with files goes: has files, looking, in use', () => {
  assert.equal(diskFiles(unmounted).state, 'has_files');
  assert.equal(diskFiles(looking).state, 'looking');
  assert.equal(diskFiles(inUse).state, 'in_use');
  // Not taken over: no files, two filesystems, NTFS, or read-write but not at boot.
  assert.equal(diskFiles(disk({ hasFiles: false })).state, null);
  assert.equal(diskFiles(disk({ filesystems: [fs(), fs({ device: '/dev/sdh2' })] })).state, null);
  assert.equal(diskFiles(disk({ filesystems: [fs({ fsType: 'ntfs', adoptable: false })] })).state, null);
  assert.equal(diskFiles(disk({ filesystems: [fs({ mountpoint: '/mnt/x' })] })).state, null);
});

test('the card button: use the files, then start using it', () => {
  assert.equal(diskMainAction({ name: 'sdb', path: '/dev/sdb', available: true }), 'use_in_pool');
  assert.equal(diskMainAction(unmounted), 'look');
  assert.equal(diskMainAction(looking), 'start_using');
  assert.equal(diskMainAction(inUse), null);
  assert.equal(diskActionWords('look').label, 'Mount read-only');
  assert.equal(diskActionWords('start_using').label, 'Mount read-write');
  for (const a of ['use_in_pool', 'look', 'start_using', 'release', 'wipe']) {
    assert.deepEqual(Object.keys(diskActionWords(a)).sort(), ['danger', 'label'], a);
  }
  assert.equal(diskActionWords('wipe').danger, true);
  assert.equal(diskActionWords('release').danger, false);
});

test('More: Unmount unless a pool uses it, Wipe last and never for the system disk', () => {
  assert.deepEqual(diskMoreActions(unmounted, false, false), ['wipe']);
  assert.deepEqual(diskMoreActions(looking, false, false), ['release']);
  assert.deepEqual(diskMoreActions(inUse, false, false), ['release']);
  assert.deepEqual(diskMoreActions(pooled, false, diskInArray(pooled, pools)), []);
  assert.equal(diskInArray(inUse, pools), false);
  assert.deepEqual(diskMoreActions(disk({ inUseBy: 'the operating system' }), false, false), []);
});

test('the card says what is on the disk', () => {
  assert.equal(diskUse(unmounted, pools), 'Has files, Btrfs disk3');
  assert.equal(diskUse(looking, pools), 'Read-only at /mnt/disk3');
  assert.equal(fsLabel({ fsType: 'xfs' }), 'XFS');
  assert.equal(defaultAdoptFolder({ name: 'sdh' }, { label: 'disk3' }), '/mnt/disk3');
  assert.equal(defaultAdoptFolder({ name: 'sdh' }, { label: '../../etc' }), '/mnt/etc');
  assert.equal(defaultAdoptFolder({ name: 'sdh' }, {}), '/mnt/sdh');
});

test('a new SnapRAID array can keep disks in use, not ones another array has', () => {
  const inArray = disk({ path: '/dev/sdk', filesystems: [fs({ mountpoint: '/mnt/disk5', inFstab: true })], inUseBy: 'SnapRAID array' });
  assert.deepEqual(keepableDisks([unmounted, looking, inUse, inArray], pools).map((d) => d.path), ['/dev/sdh']);
  assert.equal(keepableDisks([inUse], pools)[0], inUse);
});

test('adopt and keep requests are checked before they are sent', () => {
  const look = buildStorageOpRequest({ action: 'adopt_disk', kind: 'disk', layout: 'readonly', devices: ['/dev/sdh1'], mountpoint: '/mnt/disk3' });
  assert.equal(look.ok, true);
  assert.deepEqual(look.body.devices, ['/dev/sdh1']);
  assert.equal(buildStorageOpRequest({ action: 'adopt_disk', kind: 'disk', layout: 'readonly', devices: ['/dev/sdh1'] }).ok, false);
  const use = buildStorageOpRequest({ action: 'adopt_disk', kind: 'disk', layout: 'readwrite', devices: ['/dev/sdh1'], compression: 'zstd:3' });
  assert.equal(use.ok, true);
  assert.equal(use.body.compression, 'zstd:3');
  assert.equal(buildStorageOpRequest({ action: 'adopt_disk', kind: 'disk', layout: 'readwrite', devices: ['/dev/sdh1'], compression: 'gzip' }).ok, false);
  assert.equal(buildStorageOpRequest({ action: 'adopt_disk', kind: 'disk', layout: 'readonly', devices: ['/dev/sdh1'], mountpoint: '/mnt/d', compression: 'zstd' }).ok, false);
  assert.equal(buildStorageOpRequest({ action: 'release_disk', kind: 'disk', devices: ['/dev/sdh1'] }).ok, true);

  const base = { action: 'create_pool', kind: 'snapraid', pool: 'array', mountpoint: '/mnt/array', devices: ['/dev/sdh', '/dev/sdd'], parityDevices: ['/dev/sdc'] };
  const kept = buildStorageOpRequest({ ...base, keep: ['/dev/sdh'] });
  assert.equal(kept.ok, true, kept.error);
  assert.deepEqual(kept.body.keep, ['/dev/sdh']);
  assert.equal(buildStorageOpRequest({ ...base, keep: ['/dev/sdc'] }).ok, false);
  assert.equal(buildStorageOpRequest({ ...base, kind: 'mergerfs', keep: ['/dev/sdh'] }).ok, false);
});

test('the plan notes leave out the lines its disk list shows', () => {
  const warnings = ['1 disk kept as is, 2 disks ERASED.', 'Kept as is, data disk at /mnt/disk3: x', 'ERASED, parity disk: y', 'The first sync takes hours.'];
  assert.deepEqual(planNotes({ warnings, disks: [{ device: '/dev/sdh' }] }), [warnings[0], warnings[3]]);
  assert.deepEqual(planNotes({ warnings }), warnings);
});
