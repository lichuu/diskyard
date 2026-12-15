import test from 'node:test';
import assert from 'node:assert/strict';
import {
  CREATE_POOL_KINDS,
} from '../src/lib/storage.ts';
import {
  diskHealth,
  diskUse,
  isSystemDisk,
  KIND_WORDS,
  layoutWords,
  memberTone,
  pickNeed,
  poolActionWords,
  poolHealth,
  poolMainAction,
  poolMoreActions,
  storageProblems,
} from '../src/lib/storageView.ts';

const none = {
  canSync: false, canScrub: false, canBalance: false, balanceAdvised: false, canFix: false, canAddDisk: false, canAttachDisk: false,
  canReplaceDisk: false, canReaddDisk: false, canRemoveBranch: false, canExport: false,
  canDestroy: false, destroyIsDanger: true,
};
const online = (names) => names.map((name) => ({ name, state: 'online' }));

test('pool health: healthy, needs a look, broken', () => {
  assert.deepEqual(poolHealth({ kind: 'zfs', name: 't', state: 'online', members: online(['a', 'b']) }), { tone: 'on', label: 'Healthy' });
  assert.equal(poolHealth({ kind: 'zfs', name: 't', state: 'scrubbing', members: [] }).tone, 'on');
  assert.equal(poolHealth({ kind: 'zfs', name: 't', state: 'degraded', members: [] }).tone, 'hold');
  // An online pool with a faulted disk still needs a look.
  assert.equal(poolHealth({ kind: 'snapraid', name: 's', state: 'online', members: [{ name: 'd1', state: 'faulted' }] }).tone, 'hold');
  assert.deepEqual(poolHealth({ kind: 'zfs', name: 't', state: 'FAULTED' }), { tone: 'broken', label: 'Broken' });
  assert.deepEqual(poolHealth({ kind: 'mdadm', name: 'md0', state: 'degraded', activity: { what: 'recovery' } }), { tone: 'hold', label: 'Repairing' });
  assert.equal(poolHealth({ kind: 'zfs', name: 't', state: 'online', activity: { what: 'scrub' } }).tone, 'on');
  assert.equal(poolHealth({ kind: 'zfs', name: 't', state: 'weird' }).tone, 'hold');
});

test('member chips colour only the disks that are not working', () => {
  assert.equal(memberTone('online'), '');
  assert.equal(memberTone('spare'), '');
  assert.equal(memberTone('degraded'), 'hold');
  assert.equal(memberTone('faulted'), 'broken');
});

test('a pool card offers the one action its state is for', () => {
  const healthy = { kind: 'zfs', name: 't', state: 'online', members: online(['a']) };
  const degraded = { ...healthy, state: 'degraded' };
  assert.equal(poolMainAction(healthy, { ...none, canScrub: true, canReplaceDisk: true }), 'scrub');
  assert.equal(poolMainAction(degraded, { ...none, canScrub: true, canReplaceDisk: true }), 'replace_disk');
  assert.equal(poolMainAction({ ...degraded, kind: 'mdadm' }, { ...none, canReaddDisk: true }), 'readd_disk');
  assert.equal(poolMainAction({ ...healthy, kind: 'snapraid' }, { ...none, canSync: true, canScrub: true, canFix: true }), 'sync');
  assert.equal(poolMainAction({ ...healthy, kind: 'mergerfs' }, { ...none, canAddDisk: true }), 'add_disk');
  // A degraded pool that is already rebuilding has nothing to press.
  assert.equal(poolMainAction({ ...degraded, activity: { what: 'resilver' } }, { ...none, canReplaceDisk: true }), null);
  assert.equal(poolMainAction(healthy, { ...none, canAddDisk: true }), null);
});

test('a Btrfs pool short of metadata room offers a balance', () => {
  const pool = { kind: 'btrfs', name: 'data', state: 'online', members: online(['sdb']) };
  assert.equal(poolMainAction(pool, { ...none, canScrub: true, canBalance: true }), 'scrub');
  assert.equal(poolMainAction(pool, { ...none, canScrub: true, canBalance: true, balanceAdvised: true }), 'balance');
  // A missing disk comes first.
  assert.equal(poolMainAction({ ...pool, state: 'degraded' }, { ...none, canReplaceDisk: true, canBalance: true, balanceAdvised: true }), 'replace_disk');
  assert.deepEqual(poolMoreActions({ ...none, canScrub: true, canBalance: true, canDestroy: true }, null), ['scrub', 'balance', 'destroy']);
  assert.deepEqual(poolMoreActions({ ...none, canScrub: true, canBalance: true }, 'balance'), ['scrub']);
  assert.deepEqual(poolActionWords('balance', { destroyIsDanger: true }), { label: 'Balance', danger: false });
});

test('the More menu holds every other action, never the main one', () => {
  const f = { ...none, canScrub: true, canAddDisk: true, canAttachDisk: true, canReplaceDisk: true, canExport: true, canDestroy: true };
  assert.deepEqual(poolMoreActions(f, 'scrub'), ['add_disk', 'attach_disk', 'replace_disk', 'export', 'destroy']);
  assert.deepEqual(poolMoreActions(f, null), ['scrub', 'add_disk', 'attach_disk', 'replace_disk', 'export', 'destroy']);
  assert.equal(poolActionWords('destroy', { destroyIsDanger: true }).danger, true);
  assert.deepEqual(poolActionWords('destroy', { destroyIsDanger: false }), { label: 'Remove pool', danger: false });
  for (const a of ['sync', 'scrub', 'fix', 'add_disk', 'attach_disk', 'replace_disk', 'readd_disk', 'remove_disk', 'export']) {
    const w = poolActionWords(a, { destroyIsDanger: true });
    assert.equal(w.danger, false, a);
    // A menu entry is its label: no second line to explain it.
    assert.deepEqual(Object.keys(w).sort(), ['danger', 'label'], a);
  }
});

test('disk health: only a known-good disk is green', () => {
  assert.equal(diskHealth({ health: 'ok' }).tone, 'on');
  assert.equal(diskHealth({ health: 'warning' }).tone, 'hold');
  assert.equal(diskHealth({ health: 'failing' }).tone, 'broken');
  assert.deepEqual(diskHealth({ health: '' }), { tone: '', label: 'Unknown' });
  assert.deepEqual(diskHealth({ health: 'unknown' }), { tone: '', label: 'Unknown' });
  assert.equal(diskHealth({ health: 'asleep' }).tone, '');
});

test('what a disk is used by, in a few words', () => {
  const pools = [
    { label: 'ZFS pool tank', name: 'tank' },
    { label: 'mergerfs pool storage', name: 'storage' },
    { label: 'SnapRAID array', name: 'snapraid' },
  ];
  const os = { name: 'nvme0n1', health: 'ok', inUseBy: 'the operating system', available: false };
  assert.equal(isSystemDisk(os), true);
  assert.equal(diskUse(os, pools), 'System disk');
  assert.equal(diskUse({ name: 'sda', health: 'ok', inUseBy: 'ZFS pool tank', available: false }, pools), 'Pool tank');
  assert.equal(
    diskUse({ name: 'sde', health: 'ok', inUseBy: 'mergerfs pool storage, SnapRAID array, mounted at /mnt/disk1', available: false }, pools),
    'Pools storage and snapraid',
  );
  assert.equal(diskUse({ name: 'sdh', health: 'ok', inUseBy: 'mounted at /mnt/x', available: false }, pools), 'Folder /mnt/x');
  assert.equal(diskUse({ name: 'sdc', health: 'ok', available: true }, pools), 'Unused');
  assert.equal(diskUse({ name: 'sdz', health: 'failing', available: false }, pools), 'Unused, failing');
  assert.equal(isSystemDisk({ inUseBy: 'ZFS pool tank' }), false);
});

test('problems name the disk or pool and point at its card', () => {
  const disks = [
    { name: 'sda', model: 'WD Red', health: 'ok', available: false },
    { name: 'sdb', model: 'WD Red', health: 'warning', available: false },
    { name: 'sdc', health: 'failing', available: false },
  ];
  const pools = [
    { kind: 'zfs', name: 'tank', state: 'degraded', members: [], label: 'ZFS pool tank' },
    { kind: 'lvm', name: 'vg0', state: 'degraded', members: [], label: 'LVM volume group vg0' },
    { kind: 'zfs', name: 'ok', state: 'online', members: [], label: 'ZFS pool ok' },
  ];
  const raw = [
    'Disk sdb (serial X1) shows early signs of failure: 8 reallocated sectors',
    'Disk sdc is failing: 12 pending sectors',
    'Disk sda (serial X0) temperature is high (58°C)',
    'LVM volume group vg0 is missing a physical volume',
    "Couldn't read the disk list from lsblk: boom",
  ];
  const got = storageProblems(disks, pools, raw);
  assert.deepEqual(got.map((p) => [p.text, p.tone, p.target?.name]), [
    ['Disk sdc is failing. Replace it soon.', 'broken', 'sdc'],
    ['Disk sdb (WD Red) is wearing out. Plan to replace it.', 'hold', 'sdb'],
    ['Disk sda (serial X0) temperature is high (58°C)', 'hold', 'sda'],
    ['LVM volume group vg0 is missing a physical volume', 'hold', 'vg0'],
    ["Couldn't read the disk list from lsblk: boom", 'hold', undefined],
    ['Pool tank has a disk that is not working.', 'hold', 'tank'],
  ]);
  assert.deepEqual(storageProblems([], [{ kind: 'zfs', name: 'z', state: 'faulted', label: 'ZFS pool z' }], []), [
    { text: 'Pool z is not working.', tone: 'broken', target: { kind: 'pool', name: 'z' } },
  ]);
  assert.deepEqual(storageProblems(disks.slice(0, 1), pools.slice(2), []), []);
});

test('layout and pick words', () => {
  assert.equal(layoutWords('zfs', 'raidz2').label, 'RAIDZ2');
  assert.equal(layoutWords('btrfs', 'raid1').label, 'RAID1');
  assert.equal(layoutWords('zfs', 'single').label, 'Stripe');
  assert.deepEqual(Object.keys(layoutWords('zfs', 'mirror')), ['label']);
  assert.equal(layoutWords('mdadm', 'raid1').label, 'Mirror');
  assert.equal(layoutWords('x', 'odd').label, 'odd');
  assert.equal(pickNeed({ min: 2 }), 'Pick 2 or more');
  assert.equal(pickNeed({ min: 1, max: 1, exact: 1 }), 'Pick exactly 1');
  assert.equal(pickNeed({ min: 1, max: 1 }), 'Pick 1');
});

test('every kind a pool can be created as has a name', () => {
  for (const k of CREATE_POOL_KINDS) {
    assert.deepEqual(Object.keys(KIND_WORDS[k]), ['label'], k);
    assert.ok(KIND_WORDS[k].label, k);
  }
});
