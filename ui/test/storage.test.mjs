import test from 'node:test';
import assert from 'node:assert/strict';

import {
  actionAcceptsFilesystem,
  actionAcceptsMountpoint,
  buildSnapRAIDReplaceInput,
  buildStorageOpRequest,
  canExecutePlan,
  canReaddCandidateDisk,
  canWipeDisk,
  defaultLayoutFor,
  defaultMountpointFor,
  formatStorageStep,
  isPlanExpired,
  memberSelectionId,
  mountedBranchSuggestions,
  planRequiresTypedPhrase,
  poolActions,
  pruneSelectedPaths,
  reconcileMemberSelection,
  initialSnapRAIDReplacePairs,
  pickSnapRAIDReplaceDevice,
  pickSnapRAIDReplaceMember,
  reconcileReplacePairs,
  resizeSnapRAIDReplacePairs,
  snapRAIDMemberDisk,
  snapRAIDDataMembers,
  snapRAIDParityMembers,
  snapRAIDRecoveryAssessment,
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

test('a balance is offered for a mounted Btrfs pool whose chunks were read, and takes nothing but the pool', () => {
  const pool = { kind: 'btrfs', name: 'data', state: 'online', mountpoint: '/mnt/data', members: [{ name: 'sdb', state: 'online' }], allocation: { metadataLow: false } };
  assert.equal(poolActions(pool).canBalance, true);
  assert.equal(poolActions(pool).balanceAdvised, false);
  assert.equal(poolActions({ ...pool, allocation: { metadataLow: true } }).balanceAdvised, true);
  assert.equal(poolActions({ ...pool, mountpoint: undefined }).canBalance, false);
  assert.equal(poolActions({ ...pool, allocation: undefined }).canBalance, false);
  const busy = poolActions({ ...pool, allocation: { metadataLow: true }, activity: { what: 'scrub' } });
  assert.equal(busy.canBalance, false);
  assert.equal(busy.balanceAdvised, false);
  assert.equal(poolActions({ ...pool, kind: 'zfs' }).canBalance, false);

  const ok = buildStorageOpRequest({ action: 'balance_pool', kind: 'btrfs', pool: 'data' });
  assert.equal(ok.ok, true);
  assert.deepEqual(ok.body, { action: 'balance_pool', kind: 'btrfs', pool: 'data' });
  assert.equal(buildStorageOpRequest({ action: 'balance_pool', kind: 'zfs', pool: 'tank' }).ok, false);
  assert.equal(buildStorageOpRequest({ action: 'balance_pool', kind: 'btrfs', pool: 'data', devices: ['/dev/sdb'] }).ok, false);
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
        { name: 'd2', path: '/mnt/disk2', state: 'online' },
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
  assert.equal(srAct.canScrub, true);
  assert.equal(srAct.canFix, true);
  assert.equal(srAct.canAddDisk, true);
  assert.equal(srAct.canReplaceDisk, true);
  assert.equal(srAct.canDestroy, false);
  assert.deepEqual(
    snapRAIDDataMembers(activePools[2]).map((m) => m.name),
    ['d1', 'd2'],
  );
  assert.deepEqual(
    snapRAIDParityMembers(activePools[2]).map((m) => m.name),
    ['parity', '2-parity'],
  );

  // Degraded SnapRAID pool with a faulted member gates sync & scrub while keeping replace & fix open
  const srDegraded = poolActions({
    ...activePools[2],
    state: 'degraded',
    canSync: true,
    canScrub: true,
    members: [
      { name: 'parity', path: '/mnt/parity1/snapraid.parity', state: 'online' },
      { name: '2-parity', path: '/mnt/parity2/snapraid.2-parity', state: 'online' },
      { name: 'd1', path: '/mnt/disk1', state: 'online' },
      { name: 'd2', path: '/mnt/disk2', state: 'faulted' },
    ],
  });
  assert.equal(srDegraded.canSync, false);
  assert.equal(srDegraded.canScrub, false);
  assert.equal(srDegraded.canReplaceDisk, true);
  assert.equal(srDegraded.canFix, true);

  // Active pool activity gates scrub/sync
  const srBusy = poolActions({
    ...activePools[2],
    activity: { what: 'scrub' },
  });
  assert.equal(srBusy.canSync, false);
  assert.equal(srBusy.canScrub, false);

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

test('SnapRAID one/two data disk recovery: explicit pairing, mutual exclusivity, warnings, and reconciliation', () => {
  // memberSelectionId uses data disk name for SnapRAID (never /mnt/diskN) and path for mergerfs/ZFS
  assert.equal(memberSelectionId('snapraid', { name: 'd2', path: '/mnt/disk2' }), 'd2');
  assert.equal(memberSelectionId('mergerfs', { name: 'disk2', path: '/mnt/disk2' }), '/mnt/disk2');
  assert.equal(memberSelectionId('zfs', { name: 'sda', path: '/dev/disk/by-id/ata-A' }), '/dev/disk/by-id/ata-A');

  // 1-disk recovery uses existing single targetMember contract (no targetMembers)
  const singleInput = buildSnapRAIDReplaceInput('snapraid', [{ member: 'd1', device: '/dev/sda' }], 'xfs');
  const singleReq = buildStorageOpRequest(singleInput);
  assert.equal(singleReq.ok, true);
  assert.deepEqual(singleReq.body, {
    action: 'replace_disk',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMember: 'd1',
    devices: ['/dev/sda'],
    filesystem: 'xfs',
  });
  assert.equal(singleReq.body.targetMembers, undefined);

  // 2-disk recovery uses ordered targetMembers paired 1-to-1 with devices (no targetMember)
  const multiInput = buildSnapRAIDReplaceInput(
    'snapraid',
    [
      { member: 'd1', device: '/dev/sda' },
      { member: 'd2', device: '/dev/sdb' },
    ],
    'ext4',
  );
  const multiReq = buildStorageOpRequest(multiInput);
  assert.equal(multiReq.ok, true);
  assert.deepEqual(multiReq.body, {
    action: 'replace_disk',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMembers: ['d1', 'd2'],
    devices: ['/dev/sda', '/dev/sdb'],
    filesystem: 'ext4',
  });
  assert.equal(multiReq.body.targetMember, undefined);

  // Mutually exclusive: both targetMember and targetMembers rejected
  const both = buildStorageOpRequest({
    action: 'replace_disk',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMember: 'd1',
    targetMembers: ['d1', 'd2'],
    devices: ['/dev/sda', '/dev/sdb'],
  });
  assert.equal(both.ok, false);
  assert.match(both.error, /not both/);

  // Mismatched lengths, duplicate members, duplicate devices, parity target, and mountpath target all rejected
  const mismatch = buildStorageOpRequest({
    action: 'replace_disk',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMembers: ['d1', 'd2'],
    devices: ['/dev/sda'],
  });
  assert.equal(mismatch.ok, false);
  assert.match(mismatch.error, /paired with exactly one/);

  const dupMember = buildStorageOpRequest({
    action: 'replace_disk',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMembers: ['d1', 'd1'],
    devices: ['/dev/sda', '/dev/sdb'],
  });
  assert.equal(dupMember.ok, false);
  assert.match(dupMember.error, /more than once/);

  const dupDev = buildStorageOpRequest({
    action: 'replace_disk',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMembers: ['d1', 'd2'],
    devices: ['/dev/sda', '/dev/sda'],
  });
  assert.equal(dupDev.ok, false);
  assert.match(dupDev.error, /more than once/);

  const parityTarget = buildStorageOpRequest({
    action: 'replace_disk',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMember: '2-parity',
    devices: ['/dev/sda'],
  });
  assert.equal(parityTarget.ok, false);
  assert.match(parityTarget.error, /Parity disk/);

  const mountPathTarget = buildStorageOpRequest({
    action: 'replace_disk',
    kind: 'snapraid',
    pool: 'snapraid',
    targetMember: '/mnt/disk1',
    devices: ['/dev/sda'],
  });
  assert.equal(mountPathTarget.ok, false);

  const zfsMulti = buildStorageOpRequest({
    action: 'replace_disk',
    kind: 'zfs',
    pool: 'tank',
    targetMembers: ['/dev/sda', '/dev/sdb'],
    devices: ['/dev/sdc', '/dev/sdd'],
  });
  assert.equal(zfsMulti.ok, false);
  assert.match(zfsMulti.error, /targetMembers is not valid/);

  // Recovery assessment warnings & blockers
  const oneParityPool = {
    kind: 'snapraid',
    members: [
      { name: 'parity', path: '/mnt/parity1/snapraid.parity', state: 'online' },
      { name: 'd1', path: '/mnt/disk1', state: 'faulted' },
      { name: 'd2', path: '/mnt/disk2', state: 'faulted' },
    ],
  };
  const oneParityAssess = snapRAIDRecoveryAssessment(oneParityPool, [
    { member: 'd1', device: '/dev/sda' },
    { member: 'd2', device: '/dev/sdb' },
  ]);
  assert.equal(oneParityAssess.totalParityCount, 1);
  assert.equal(oneParityAssess.maxRecoverable, 1);
  assert.ok(oneParityAssess.blockers.some((b) => b.includes('at least 2 parity disks')));
  assert.ok(oneParityAssess.warnings.some((w) => w.includes('exceeds the 1 online parity disk')));

  const dualParityPool = {
    kind: 'snapraid',
    members: [
      { name: 'parity', path: '/mnt/parity1/snapraid.parity', state: 'online' },
      { name: 'z-parity', path: '/mnt/parity2/snapraid.z-parity', state: 'faulted' },
      { name: 'd1', path: '/mnt/disk1', state: 'faulted' },
      { name: 'd2', path: '/mnt/disk2', state: 'online' },
    ],
  };
  assert.deepEqual(
    snapRAIDParityMembers(dualParityPool).map((m) => m.name),
    ['parity', 'z-parity'],
  );
  const dualAssess = snapRAIDRecoveryAssessment(dualParityPool, [
    { member: 'd1', device: '/dev/sda' },
    { member: 'd2', device: '/dev/sdb' },
  ]);
  assert.equal(dualAssess.blockers.length, 1);
  assert.equal(dualAssess.totalParityCount, 2);
  assert.equal(dualAssess.healthyParityCount, 1);
  assert.ok(dualAssess.blockers.some((w) => w.includes('z-parity')));
  assert.ok(dualAssess.warnings.some((w) => w.includes('d2 is currently online')));
  assert.ok(dualAssess.warnings.some((w) => w.includes('Do not run SnapRAID Sync')));

  // Reconciling pairs preserves valid pairings and clears gone devices without guessing
  assert.deepEqual(
    reconcileReplacePairs(
      [
        { member: 'd1', device: '/dev/sda' },
        { member: 'd2', device: '/dev/gone' },
      ],
      ['d1', 'd2'],
      ['/dev/sda', '/dev/sdc'],
    ),
    [
      { member: 'd1', device: '/dev/sda' },
      { member: 'd2', device: '' },
    ],
  );
});

test('standalone mergerfs create_pool and add_disk branch mode contracts', () => {
  assert.equal(defaultMountpointFor('mergerfs', 'media'), '/srv/media');

  // Standalone mergerfs create_pool: branches + pool + mountpoint, no devices, no filesystem
  const mfsCreate = buildStorageOpRequest({
    action: 'create_pool',
    kind: 'mergerfs',
    pool: 'media',
    mountpoint: '/srv/media',
    branches: ['/mnt/disk1/', '/mnt/disk2'],
    filesystem: 'ext4', // must be omitted (no formatting)
  });
  assert.equal(mfsCreate.ok, true);
  assert.deepEqual(mfsCreate.body, {
    action: 'create_pool',
    kind: 'mergerfs',
    pool: 'media',
    mountpoint: '/srv/media',
    branches: ['/mnt/disk1', '/mnt/disk2'],
  });
  assert.equal(mfsCreate.body.devices, undefined);
  assert.equal(mfsCreate.body.filesystem, undefined);
  assert.equal(mfsCreate.body.layout, undefined);

  // Rejects missing mountpoint, raw devices, empty branches, duplicates, and self-mount branch
  assert.equal(
    buildStorageOpRequest({
      action: 'create_pool',
      kind: 'mergerfs',
      pool: 'media',
      branches: ['/mnt/disk1'],
    }).ok,
    false,
  );
  assert.equal(
    buildStorageOpRequest({
      action: 'create_pool',
      kind: 'mergerfs',
      pool: 'media',
      mountpoint: '/srv/media',
      devices: ['/dev/sda'],
      branches: ['/mnt/disk1'],
    }).ok,
    false,
  );
  assert.equal(
    buildStorageOpRequest({
      action: 'create_pool',
      kind: 'mergerfs',
      pool: 'media',
      mountpoint: '/srv/media',
      branches: [],
    }).ok,
    false,
  );
  assert.equal(
    buildStorageOpRequest({
      action: 'create_pool',
      kind: 'mergerfs',
      pool: 'media',
      mountpoint: '/srv/media',
      branches: ['/mnt/disk1', '/mnt/disk1/'],
    }).ok,
    false,
  );
  assert.equal(
    buildStorageOpRequest({
      action: 'create_pool',
      kind: 'mergerfs',
      pool: 'media',
      mountpoint: '/srv/media',
      branches: ['/srv/media'],
    }).ok,
    false,
  );

  // add_disk mergerfs via existing mounted branch folder (no formatting, no devices)
  const mfsAddBranch = buildStorageOpRequest({
    action: 'add_disk',
    kind: 'mergerfs',
    pool: 'media',
    branches: ['/mnt/disk3/'],
    filesystem: 'xfs', // must be omitted in branch mode
  });
  assert.equal(mfsAddBranch.ok, true);
  assert.deepEqual(mfsAddBranch.body, {
    action: 'add_disk',
    kind: 'mergerfs',
    pool: 'media',
    branches: ['/mnt/disk3'],
  });
  assert.equal(mfsAddBranch.body.devices, undefined);
  assert.equal(mfsAddBranch.body.filesystem, undefined);

  // add_disk mergerfs via fresh blank disk still works as before
  const mfsAddDisk = buildStorageOpRequest({
    action: 'add_disk',
    kind: 'mergerfs',
    pool: 'media',
    devices: ['/dev/sda'],
    filesystem: 'xfs',
  });
  assert.equal(mfsAddDisk.ok, true);
  assert.deepEqual(mfsAddDisk.body, {
    action: 'add_disk',
    kind: 'mergerfs',
    pool: 'media',
    devices: ['/dev/sda'],
    filesystem: 'xfs',
  });
  assert.equal(mfsAddDisk.body.branches, undefined);

  // add_disk mergerfs rejects both devices and branches, and rejects >1 branch
  assert.equal(
    buildStorageOpRequest({
      action: 'add_disk',
      kind: 'mergerfs',
      pool: 'media',
      devices: ['/dev/sda'],
      branches: ['/mnt/disk3'],
    }).ok,
    false,
  );
  assert.equal(
    buildStorageOpRequest({
      action: 'add_disk',
      kind: 'mergerfs',
      pool: 'media',
      branches: ['/mnt/disk3', '/mnt/disk4'],
    }).ok,
    false,
  );

  // branches rejected on unsupported kinds
  assert.equal(
    buildStorageOpRequest({
      action: 'add_disk',
      kind: 'snapraid',
      pool: 'snapraid',
      branches: ['/mnt/disk3'],
    }).ok,
    false,
  );

  // mountedBranchSuggestions extracts mounted paths from disks and non-mergerfs pools, excluding system & existing paths
  const suggestions = mountedBranchSuggestions(
    [
      { inUseBy: 'mounted at /' },
      { inUseBy: 'mounted at /boot/efi' },
      { inUseBy: 'mounted at /mnt/disk1' },
      { inUseBy: 'mounted at /mnt/disk2, ext4 filesystem' },
    ],
    [
      { kind: 'zfs', mountpoint: '/mnt/tank' },
      { kind: 'mergerfs', mountpoint: '/srv/media' },
    ],
    ['/mnt/disk1'],
  );
  assert.deepEqual(suggestions, ['/mnt/disk2', '/mnt/tank']);
});

test('SnapRAID replace starts with the failed data disks and never a new disk', () => {
  const pool = (failed) => ({
    kind: 'snapraid',
    members: ['parity', '2-parity', 'd1', 'd2', 'd3'].map((name) => ({ name, state: failed.includes(name) ? 'faulted' : 'online' })),
  });
  assert.deepEqual(initialSnapRAIDReplacePairs(pool([])), [{ member: '', device: '' }]);
  assert.deepEqual(initialSnapRAIDReplacePairs(pool(['d2'])), [{ member: 'd2', device: '' }]);
  assert.deepEqual(initialSnapRAIDReplacePairs(pool(['d2', 'd3'])), [
    { member: 'd2', device: '' },
    { member: 'd3', device: '' },
  ]);
});

test('SnapRAID replace: switching to two disks fills in only the other failed disk', () => {
  const members = (failed) => ['parity', '2-parity', 'd1', 'd2', 'd3'].map((name) => ({ name, state: failed.includes(name) ? 'faulted' : 'online' }));
  const one = [{ member: 'd2', device: '/dev/sdc' }];
  // Nothing else failed: the second old disk is left for the user.
  assert.deepEqual(resizeSnapRAIDReplacePairs({ kind: 'snapraid', members: members(['d2']) }, one, 2), [
    { member: 'd2', device: '/dev/sdc' },
    { member: '', device: '' },
  ]);
  assert.deepEqual(resizeSnapRAIDReplacePairs({ kind: 'snapraid', members: members(['d2', 'd3']) }, one, 2), [
    { member: 'd2', device: '/dev/sdc' },
    { member: 'd3', device: '' },
  ]);
  assert.deepEqual(
    resizeSnapRAIDReplacePairs({ kind: 'snapraid', members: members([]) }, [...one, { member: 'd3', device: '/dev/sdd' }], 1),
    one,
  );
});

test('SnapRAID replace: a changed old disk drops its new disk, and no disk is in two pairs', () => {
  const pairs = [
    { member: 'd2', device: '/dev/sdc' },
    { member: 'd3', device: '/dev/sdd' },
  ];
  assert.deepEqual(pickSnapRAIDReplaceMember(pairs, 0, 'd1'), [
    { member: 'd1', device: '' },
    { member: 'd3', device: '/dev/sdd' },
  ]);
  assert.deepEqual(pickSnapRAIDReplaceMember(pairs, 0, 'd2'), pairs);
  assert.deepEqual(pickSnapRAIDReplaceMember(pairs, 0, 'd3'), pairs);
  assert.deepEqual(pickSnapRAIDReplaceDevice(pairs, 0, '/dev/sdd'), pairs);
  assert.deepEqual(pickSnapRAIDReplaceDevice(pairs, 0, '/dev/sde'), [
    { member: 'd2', device: '/dev/sde' },
    { member: 'd3', device: '/dev/sdd' },
  ]);
});

test('SnapRAID data disks are found by where they are mounted', () => {
  const disks = [
    { name: 'sde', filesystems: [{ mountpoint: '/mnt/disk1' }] },
    { name: 'sdf', filesystems: [{ mountpoint: '/mnt/disk2/' }] },
    { name: 'sdg' },
  ];
  assert.equal(snapRAIDMemberDisk({ path: '/mnt/disk1/' }, disks)?.name, 'sde');
  assert.equal(snapRAIDMemberDisk({ path: '/mnt/disk2' }, disks)?.name, 'sdf');
  assert.equal(snapRAIDMemberDisk({ path: '/mnt/disk3' }, disks), undefined);
  assert.equal(snapRAIDMemberDisk({ path: '' }, disks), undefined);
});
