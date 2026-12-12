import test from 'node:test';
import assert from 'node:assert/strict';

import {
  actionAcceptsFilesystem,
  actionAcceptsMountpoint,
  buildStorageOpRequest,
  canExecutePlan,
  canReaddCandidateDisk,
  canWipeDisk,
  defaultLayoutFor,
  defaultMountpointFor,
  formatStorageStep,
  isPlanExpired,
  planRequiresTypedPhrase,
  poolActions,
  pruneSelectedPaths,
  reconcileMemberSelection,
  snapRAIDDataMembers,
  storageLayoutsFor,
  validatePoolName,
} from '../src/lib/storage.ts';

const sampleDisks = [
  { name: 'sda', path: '/dev/sda', sizeBytes: 4e12, health: 'ok', available: true },
  { name: 'sdb', path: '/dev/sdb', sizeBytes: 4e12, health: 'ok', available: true },
  { name: 'sdc', path: '/dev/sdc', sizeBytes: 8e12, health: 'ok', available: true },
  { name: 'sdd', path: '/dev/sdd', sizeBytes: 2e12, health: 'ok', available: true },
];

test('create_pool contract: ZFS, Btrfs, mdadm, LVM, and SnapRAID build exact backend payloads', () => {
  // ZFS mirror
  const zfs = buildStorageOpRequest({
    action: 'create_pool',
    kind: 'zfs',
    pool: 'tank',
    layout: 'mirror',
    devices: ['/dev/sda', '/dev/sdb'],
    filesystem: 'xfs', // must be ignored/omitted for ZFS
    mountpoint: '/mnt/tank',
  });
  assert.equal(zfs.ok, true);
  assert.deepEqual(zfs.body, {
    action: 'create_pool',
    kind: 'zfs',
    pool: 'tank',
    layout: 'mirror',
    devices: ['/dev/sda', '/dev/sdb'],
    mountpoint: '/mnt/tank',
  });

  // ZFS single rejects > 1 disk and reserved names
  const zfsSingleBad = buildStorageOpRequest({
    action: 'create_pool',
    kind: 'zfs',
    pool: 'tank',
    layout: 'single',
    devices: ['/dev/sda', '/dev/sdb'],
  });
  assert.equal(zfsSingleBad.ok, false);
  assert.match(zfsSingleBad.error, /exactly 1 disk/);

  const zfsReserved = buildStorageOpRequest({
    action: 'create_pool',
    kind: 'zfs',
    pool: 'mirror',
    layout: 'single',
    devices: ['/dev/sda'],
  });
  assert.equal(zfsReserved.ok, false);
  assert.match(zfsReserved.error, /reserved ZFS name/);

  // Btrfs raid1 (rejects zfs layout 'mirror')
  const btrfsBad = buildStorageOpRequest({
    action: 'create_pool',
    kind: 'btrfs',
    pool: 'media',
    layout: 'mirror',
    devices: ['/dev/sda', '/dev/sdb'],
  });
  assert.equal(btrfsBad.ok, false);

  const btrfsOk = buildStorageOpRequest({
    action: 'create_pool',
    kind: 'btrfs',
    pool: 'media',
    layout: 'raid1',
    devices: ['/dev/sda', '/dev/sdb'],
  });
  assert.equal(btrfsOk.ok, true);
  assert.equal(btrfsOk.body.layout, 'raid1');
  assert.equal(btrfsOk.body.filesystem, undefined);

  // mdadm enforces mdN naming and supports filesystem
  const mdBadName = buildStorageOpRequest({
    action: 'create_pool',
    kind: 'mdadm',
    pool: 'archive',
    layout: 'raid1',
    devices: ['/dev/sda', '/dev/sdb'],
  });
  assert.equal(mdBadName.ok, false);
  assert.match(mdBadName.error, /md0 to md9999/);

  const mdOk = buildStorageOpRequest({
    action: 'create_pool',
    kind: 'mdadm',
    pool: 'md0',
    layout: 'raid1',
    devices: ['/dev/sda', '/dev/sdb'],
    filesystem: 'xfs',
  });
  assert.equal(mdOk.ok, true);
  assert.deepEqual(mdOk.body, {
    action: 'create_pool',
    kind: 'mdadm',
    pool: 'md0',
    layout: 'raid1',
    devices: ['/dev/sda', '/dev/sdb'],
    filesystem: 'xfs',
  });

  // LVM linear
  const lvmOk = buildStorageOpRequest({
    action: 'create_pool',
    kind: 'lvm',
    pool: 'vgdata',
    devices: ['/dev/sda'],
    filesystem: 'ext4',
  });
  assert.equal(lvmOk.ok, true);
  assert.equal(lvmOk.body.layout, 'linear');
  assert.equal(lvmOk.body.filesystem, 'ext4');

  // SnapRAID: omits layout, requires parityDevices >= largest data disk, rejects overlap
  const srSmallParity = buildStorageOpRequest(
    {
      action: 'create_pool',
      kind: 'snapraid',
      pool: 'media',
      layout: 'mirror', // must be omitted, not sent
      devices: ['/dev/sda'], // 4 TB
      parityDevices: ['/dev/sdd'], // 2 TB -> too small
      filesystem: 'ext4',
    },
    sampleDisks,
  );
  assert.equal(srSmallParity.ok, false);
  assert.match(srSmallParity.error, /smaller than the largest data disk/);

  const srOverlap = buildStorageOpRequest(
    {
      action: 'create_pool',
      kind: 'snapraid',
      pool: 'media',
      devices: ['/dev/sda'],
      parityDevices: ['/dev/sda'],
    },
    sampleDisks,
  );
  assert.equal(srOverlap.ok, false);
  assert.match(srOverlap.error, /selected more than once/);

  const srOk = buildStorageOpRequest(
    {
      action: 'create_pool',
      kind: 'snapraid',
      pool: 'media',
      devices: ['/dev/sda', '/dev/sdb'],
      parityDevices: ['/dev/sdc'],
      filesystem: 'xfs',
      mountpoint: '/srv/media',
    },
    sampleDisks,
  );
  assert.equal(srOk.ok, true);
  assert.deepEqual(srOk.body, {
    action: 'create_pool',
    kind: 'snapraid',
    pool: 'media',
    devices: ['/dev/sda', '/dev/sdb'],
    parityDevices: ['/dev/sdc'],
    filesystem: 'xfs',
    mountpoint: '/srv/media',
  });
  assert.equal(srOk.body.layout, undefined);
});

test('audit regressions: wipe_disk, scrub_pool, sync_array, add_disk, replace_disk never send disallowed fields', () => {
  // Previously Storage.svelte sent layout:"mirror" on wipe_disk, scrub_pool, sync_array, replace_disk
  // and mountpoint on add_disk & replace_disk — all rejected by StorageOpRequest.Validate().
  const wipe = buildStorageOpRequest({
    action: 'wipe_disk',
    kind: 'disk',
    layout: 'mirror',
    mountpoint: '/mnt/x',
    devices: ['/dev/sda'],
  });
  assert.equal(wipe.ok, true);
  assert.deepEqual(wipe.body, { action: 'wipe_disk', kind: 'disk', devices: ['/dev/sda'] });

  const scrubZfs = buildStorageOpRequest({
    action: 'scrub_pool',
    kind: 'zfs',
    pool: 'tank',
    layout: 'mirror',
    mountpoint: '/mnt/tank',
  });
  assert.equal(scrubZfs.ok, true);
  assert.deepEqual(scrubZfs.body, { action: 'scrub_pool', kind: 'zfs', pool: 'tank' });

  const scrubBtrfs = buildStorageOpRequest({
    action: 'scrub_pool',
    kind: 'btrfs',
    pool: 'media',
    mountpoint: '/mnt/media',
  });
  assert.equal(scrubBtrfs.ok, true);
  assert.deepEqual(scrubBtrfs.body, {
    action: 'scrub_pool',
    kind: 'btrfs',
    pool: 'media',
    mountpoint: '/mnt/media',
  });

  const sync = buildStorageOpRequest({
    action: 'sync_array',
    kind: 'snapraid',
    pool: 'snapraid',
    layout: 'mirror',
  });
  assert.equal(sync.ok, true);
  assert.deepEqual(sync.body, { action: 'sync_array', kind: 'snapraid', pool: 'snapraid' });

  const addBtrfs = buildStorageOpRequest({
    action: 'add_disk',
    kind: 'btrfs',
    pool: 'media',
    layout: 'mirror',
    mountpoint: '/mnt/media',
    devices: ['/dev/sda'],
  });
  assert.equal(addBtrfs.ok, true);
  assert.deepEqual(addBtrfs.body, {
    action: 'add_disk',
    kind: 'btrfs',
    pool: 'media',
    devices: ['/dev/sda'],
  });

  const replaceZfs = buildStorageOpRequest({
    action: 'replace_disk',
    kind: 'zfs',
    pool: 'tank',
    layout: 'mirror',
    mountpoint: '/mnt/tank',
    targetMember: '/dev/disk/by-id/ata-OLD',
    devices: ['/dev/sdb'],
  });
  assert.equal(replaceZfs.ok, true);
  assert.deepEqual(replaceZfs.body, {
    action: 'replace_disk',
    kind: 'zfs',
    pool: 'tank',
    targetMember: '/dev/disk/by-id/ata-OLD',
    devices: ['/dev/sdb'],
  });

  const replaceSnap = buildStorageOpRequest({
    action: 'replace_disk',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMember: 'd1',
    devices: ['/dev/sdb'],
    filesystem: 'xfs',
  });
  assert.equal(replaceSnap.ok, true);
  assert.deepEqual(replaceSnap.body, {
    action: 'replace_disk',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMember: 'd1',
    devices: ['/dev/sdb'],
    filesystem: 'xfs',
  });
});

test('newly wired actions: attach_disk, readd_disk, remove_disk, fix_array, export_pool, import_pool, destroy_pool', () => {
  const attach = buildStorageOpRequest({
    action: 'attach_disk',
    kind: 'zfs',
    pool: 'tank',
    targetMember: 'raidz1-0',
    devices: ['/dev/sdc'],
  });
  assert.equal(attach.ok, true);
  assert.deepEqual(attach.body, {
    action: 'attach_disk',
    kind: 'zfs',
    pool: 'tank',
    targetMember: 'raidz1-0',
    devices: ['/dev/sdc'],
  });

  const readd = buildStorageOpRequest({
    action: 'readd_disk',
    kind: 'mdadm',
    pool: 'md0',
    devices: ['/dev/sdb1'],
  });
  assert.equal(readd.ok, true);
  assert.deepEqual(readd.body, {
    action: 'readd_disk',
    kind: 'mdadm',
    pool: 'md0',
    devices: ['/dev/sdb1'],
  });

  const removeBad = buildStorageOpRequest({
    action: 'remove_disk',
    kind: 'mergerfs',
    pool: 'storage',
    targetMember: '/',
  });
  assert.equal(removeBad.ok, false);

  const removeOk = buildStorageOpRequest({
    action: 'remove_disk',
    kind: 'mergerfs',
    pool: 'storage',
    targetMember: '/mnt/disk2',
  });
  assert.equal(removeOk.ok, true);
  assert.deepEqual(removeOk.body, {
    action: 'remove_disk',
    kind: 'mergerfs',
    pool: 'storage',
    targetMember: '/mnt/disk2',
  });

  const fixAll = buildStorageOpRequest({
    action: 'fix_array',
    kind: 'snapraid',
    pool: 'snapraid',
  });
  assert.equal(fixAll.ok, true);
  assert.deepEqual(fixAll.body, { action: 'fix_array', kind: 'snapraid', pool: 'snapraid' });

  const fixDisk = buildStorageOpRequest({
    action: 'fix_array',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMember: 'd2',
  });
  assert.equal(fixDisk.ok, true);
  assert.deepEqual(fixDisk.body, {
    action: 'fix_array',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMember: 'd2',
  });

  const exp = buildStorageOpRequest({ action: 'export_pool', kind: 'zfs', pool: 'tank' });
  assert.equal(exp.ok, true);
  assert.deepEqual(exp.body, { action: 'export_pool', kind: 'zfs', pool: 'tank' });

  const imp = buildStorageOpRequest({ action: 'import_pool', kind: 'zfs', pool: 'tank' });
  assert.equal(imp.ok, true);
  assert.deepEqual(imp.body, { action: 'import_pool', kind: 'zfs', pool: 'tank' });

  const destroyMfs = buildStorageOpRequest({ action: 'destroy_pool', kind: 'mergerfs', pool: 'storage' });
  assert.equal(destroyMfs.ok, true);
  assert.deepEqual(destroyMfs.body, { action: 'destroy_pool', kind: 'mergerfs', pool: 'storage' });

  const destroySnap = buildStorageOpRequest({ action: 'destroy_pool', kind: 'snapraid', pool: 'snapraid' });
  assert.equal(destroySnap.ok, false);
});

test('eligibility helpers: canWipeDisk, canReaddCandidateDisk, poolActions, snapRAIDDataMembers', () => {
  const activePools = [
    { kind: 'zfs', name: 'tank', state: 'online', members: [{ name: 'sda', state: 'online' }], canScrub: true },
    { kind: 'mdadm', name: 'md0', state: 'degraded', layout: 'raid1', members: [{ name: 'sdb', state: 'online' }], canScrub: true },
    {
      kind: 'snapraid',
      name: 'snapraid',
      state: 'online',
      canScrub: true,
      canSync: true,
      members: [
        { name: 'parity', path: '/mnt/parity1/snapraid.parity', state: 'online' },
        { name: '2-parity', path: '/mnt/parity2/snapraid.2-parity', state: 'online' },
        { name: 'd1', path: '/mnt/disk1', state: 'online' },
        { name: 'd2', path: '/mnt/disk2', state: 'faulted' },
      ],
    },
    {
      kind: 'mergerfs',
      name: 'storage',
      state: 'online',
      members: [
        { name: '/mnt/disk1', path: '/mnt/disk1', state: 'online' },
        { name: '/mnt/disk2', path: '/mnt/disk2', state: 'online' },
      ],
    },
  ];

  // Wipe eligibility
  assert.equal(canWipeDisk({ available: true, health: 'ok' }, activePools), true);
  assert.equal(canWipeDisk({ available: false, health: 'ok', inUseBy: 'has partitions' }, activePools), true);
  assert.equal(canWipeDisk({ available: false, health: 'ok', inUseBy: 'ext4 filesystem' }, activePools), true);
  assert.equal(canWipeDisk({ available: false, health: 'ok', inUseBy: 'ZFS pool oldpool' }, activePools), true);
  assert.equal(canWipeDisk({ available: false, health: 'ok', inUseBy: 'ZFS pool tank' }, activePools), false);
  assert.equal(canWipeDisk({ available: false, health: 'ok', inUseBy: 'the operating system' }, activePools), false);
  assert.equal(canWipeDisk({ available: false, health: 'ok', inUseBy: 'swap' }, activePools), false);
  assert.equal(canWipeDisk({ available: false, health: 'ok', inUseBy: 'mounted at /srv/media' }, activePools), false);

  // Re-add candidate eligibility
  assert.equal(canReaddCandidateDisk({ available: false, health: 'ok', inUseBy: 'mdadm array unknown' }, activePools, 'md0'), true);
  assert.equal(canReaddCandidateDisk({ available: false, health: 'ok', inUseBy: 'ZFS pool tank' }, activePools, 'md0'), false);
  assert.equal(canReaddCandidateDisk({ available: false, health: 'failing', inUseBy: 'mdadm array unknown' }, activePools, 'md0'), false);

  // Pool actions matrix
  const zfsAct = poolActions(activePools[0]);
  assert.equal(zfsAct.canAttachDisk, true);
  assert.equal(zfsAct.canExport, true);
  assert.equal(zfsAct.canDestroy, true);
  assert.equal(zfsAct.destroyIsDanger, true);

  const mdAct = poolActions(activePools[1]);
  assert.equal(mdAct.canReaddDisk, true);
  assert.equal(mdAct.canReplaceDisk, true);
  assert.equal(mdAct.canExport, false);

  const srAct = poolActions(activePools[2]);
  assert.equal(srAct.canSync, true);
  assert.equal(srAct.canFix, true);
  assert.equal(srAct.canAddDisk, true);
  assert.equal(srAct.canReplaceDisk, true);
  assert.equal(srAct.canDestroy, false);
  assert.deepEqual(
    snapRAIDDataMembers(activePools[2]).map((m) => m.name),
    ['d1', 'd2'],
  );

  const mfsAct = poolActions(activePools[3]);
  assert.equal(mfsAct.canRemoveBranch, true);
  assert.equal(mfsAct.canDestroy, true);
  assert.equal(mfsAct.destroyLabel, 'Remove Pool');
  assert.equal(mfsAct.destroyIsDanger, false);

  const mfsSingleBranch = poolActions({
    kind: 'mergerfs',
    name: 'one',
    state: 'online',
    members: [{ name: '/mnt/disk1', path: '/mnt/disk1', state: 'online' }],
  });
  assert.equal(mfsSingleBranch.canRemoveBranch, false);
});

test('stale-input pruning, layout metadata, step formatting, and plan confirmation rules', () => {
  assert.deepEqual(pruneSelectedPaths(['/dev/sda', '/dev/gone', '/dev/sdb'], ['/dev/sdb', '/dev/sdc']), ['/dev/sdb']);
  assert.equal(reconcileMemberSelection('/dev/old', ['/dev/a', '/dev/b']), '/dev/a');
  assert.equal(reconcileMemberSelection('/dev/b', ['/dev/a', '/dev/b']), '/dev/b');

  assert.deepEqual(storageLayoutsFor('create_pool', 'btrfs'), ['raid1', 'single', 'raid1c3', 'raid1c4', 'raid10']);
  assert.equal(defaultLayoutFor('create_pool', 'mdadm'), 'raid1');
  assert.equal(defaultLayoutFor('create_pool', 'snapraid'), '');
  assert.equal(actionAcceptsFilesystem('create_pool', 'mdadm'), true);
  assert.equal(actionAcceptsFilesystem('create_pool', 'zfs'), false);
  assert.equal(actionAcceptsMountpoint('scrub_pool', 'btrfs'), true);
  assert.equal(actionAcceptsMountpoint('scrub_pool', 'zfs'), false);
  assert.equal(defaultMountpointFor('snapraid', 'media'), '/srv/media');
  assert.equal(defaultMountpointFor('zfs', 'tank'), '/mnt/tank');
  assert.equal(validatePoolName('mdadm', 'md12'), '');

  // Step formatting handles both program+args and internal diskyardd ops without "undefined"
  const cmdStep = formatStorageStep({
    description: 'Create the ZFS pool',
    program: 'zpool',
    args: ['create', 'tank', '/dev/sda'],
  });
  assert.equal(cmdStep.kind, 'command');
  assert.equal(cmdStep.detail, 'zpool create tank /dev/sda');

  const mkdirStep = formatStorageStep({
    description: 'Create the mount point',
    op: 'mkdir',
    file: '/mnt/media',
  });
  assert.equal(mkdirStep.kind, 'op');
  assert.equal(mkdirStep.detail, 'mkdir /mnt/media');
  assert.ok(!mkdirStep.detail.includes('undefined'));

  const replaceStep = formatStorageStep({
    description: 'Keep the new branch list in /etc/fstab',
    op: 'replace',
    file: '/etc/fstab',
    text: '/mnt/disk1:/mnt/disk2 /srv/pool fuse.mergerfs defaults 0 0',
    newText: '/mnt/disk1 /srv/pool fuse.mergerfs defaults 0 0',
  });
  assert.match(replaceStep.detail, /^edit \/etc\/fstab:/);
  assert.match(replaceStep.detail, /- \/mnt\/disk1:\/mnt\/disk2/);
  assert.match(replaceStep.detail, /\+ \/mnt\/disk1/);

  const awaitStep = formatStorageStep({
    description: 'Wait for the scrub to finish',
    op: 'await',
    program: 'zpool',
    args: ['scrub'],
    text: 'tank',
  });
  assert.equal(awaitStep.detail, 'wait for zpool scrub on tank');

  // Confirmation & expiry rules
  const now = Date.parse('2026-12-12T12:00:00Z');
  const destructivePlan = {
    destructive: true,
    confirmPhrase: 'destroy tank',
    expiresAt: '2026-12-12T12:10:00Z',
  };
  const safePlan = {
    destructive: false,
    confirmPhrase: 'scrub tank',
    expiresAt: '2026-12-12T12:10:00Z',
  };
  const expiredPlan = {
    destructive: false,
    confirmPhrase: 'scrub tank',
    expiresAt: '2026-12-12T11:59:00Z',
  };

  assert.equal(planRequiresTypedPhrase(destructivePlan), true);
  assert.equal(planRequiresTypedPhrase(safePlan), false);
  assert.equal(canExecutePlan(destructivePlan, '', now), false);
  assert.equal(canExecutePlan(destructivePlan, 'destroy', now), false);
  assert.equal(canExecutePlan(destructivePlan, '  destroy tank  ', now), true);
  assert.equal(canExecutePlan(safePlan, '', now), true);
  assert.equal(isPlanExpired(expiredPlan, now), true);
  assert.equal(canExecutePlan(expiredPlan, 'scrub tank', now), false);
});
