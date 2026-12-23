import test from 'node:test';
import assert from 'node:assert/strict';

import {
  backupSource,
  buildAlertRouteConfig,
  shareChangeMessage,
  buildDraftShare,
  buildJobSpec,
  extractResticRepos,
  filterPaletteItems,
  fmtBytes,
  isSelfServiceSession,
  isShareAccessUserScoped,
  latestMetricVal,
  parseUsersText,
  quotaToApply,
  resolveSharePath,
  shareToEditorState,
  sortReplacementCandidates,
  sshHostError,
  svgPoints,
  urlBase64ToUint8Array,
} from '../src/lib/helpers.ts';

test('Bug A regression: editing only share comment preserves all NFS clients and all untouched SMB/meta fields', () => {
  const original = {
    id: 'shr_01JABCXYZ',
    name: 'media',
    path: '/srv/pool/media',
    comment: 'Old description',
    revision: 7,
    updatedAt: '2026-12-11T19:00:00Z',
    smb: {
      enabled: true,
      browseable: true,
      access: 'private',
      users: { alice: 'rw', bob: 'ro' },
      forceUser: 'media',
      forceGroup: 'storage',
      createMask: '0664',
      directoryMask: '2775',
      extra: { 'veto files': '/.DS_Store/', 'fruit:aapl': 'yes' },
      recycleBin: true,
      recycleRetentionDays: 14,
      timeMachine: false,
      timeMachineMaxGb: 0,
      windowsAcls: true,
      audit: true,
    },
    nfs: {
      enabled: true,
      fsid: 42,
      clients: [
        { host: '10.0.0.0/24', readOnly: false, squash: 'root', async: false },
        { host: '192.168.10.5', readOnly: true, squash: 'all', async: true, anonUid: 1000, anonGid: 100 },
        { host: 'k8s-node-1.lan', readOnly: false, squash: 'none', async: true },
      ],
    },
  };

  const editor = shareToEditorState(original);
  editor.comment = 'Updated family media archive';

  const updated = buildDraftShare(editor, original);

  // Comment changed, identity & optimistic revision preserved
  assert.equal(updated.comment, 'Updated family media archive');
  assert.equal(updated.id, 'shr_01JABCXYZ');
  assert.equal(updated.revision, 7);
  assert.equal(updated.name, 'media');
  assert.equal(updated.path, '/srv/pool/media');

  // Untouched SMB advanced fields preserved verbatim
  assert.equal(updated.smb.forceUser, 'media');
  assert.equal(updated.smb.forceGroup, 'storage');
  assert.equal(updated.smb.createMask, '0664');
  assert.equal(updated.smb.directoryMask, '2775');
  assert.deepEqual(updated.smb.extra, { 'veto files': '/.DS_Store/', 'fruit:aapl': 'yes' });
  assert.notEqual(updated.smb.extra, original.smb.extra);
  assert.deepEqual(updated.smb.users, { alice: 'rw', bob: 'ro' });
  assert.equal(updated.smb.recycleBin, true);
  assert.equal(updated.smb.recycleRetentionDays, 14);
  assert.equal(updated.smb.windowsAcls, true);
  assert.equal(updated.smb.audit, true);

  // ALL NFS clients and fsid preserved verbatim
  assert.equal(updated.nfs.enabled, true);
  assert.equal(updated.nfs.fsid, 42);
  assert.equal(updated.nfs.clients?.length, 3);
  assert.deepEqual(updated.nfs.clients, original.nfs.clients);
});

test('Readonly SMB share stays read-only with no users map on edit', () => {
  const roShare = {
    id: 'shr_ro',
    name: 'iso-archive',
    path: '/srv/iso',
    comment: 'Imported RO',
    revision: 2,
    smb: {
      enabled: true,
      browseable: true,
      access: 'readonly',
      recycleBin: false,
      timeMachine: false,
      windowsAcls: false,
      audit: false,
    },
    nfs: { enabled: false },
  };

  assert.equal(isShareAccessUserScoped('readonly'), false);
  assert.equal(isShareAccessUserScoped('public'), false);
  assert.equal(isShareAccessUserScoped('secure'), true);
  assert.equal(isShareAccessUserScoped('private'), true);

  const editor = shareToEditorState(roShare);
  editor.comment = 'Still read-only';
  const updated = buildDraftShare(editor, roShare);

  assert.equal(updated.smb.access, 'readonly');
  assert.equal(updated.smb.users, undefined);
});

test('Time Machine disables recycle bin and zeros retention', () => {
  const draft = {
    id: '',
    revision: 0,
    name: 'tm',
    path: '/srv/tm',
    comment: '',
    smbEnabled: true,
    browseable: true,
    access: 'private',
    usersText: 'alice:rw',
    recycleBin: true,
    recycleRetentionDays: 30,
    timeMachine: true,
    timeMachineMaxGb: 500,
    windowsAcls: false,
    audit: false,
    nfsEnabled: false,
    nfsClients: [],
  };
  const built = buildDraftShare(draft, null);
  assert.equal(built.smb.timeMachine, true);
  assert.equal(built.smb.timeMachineMaxGb, 500);
  assert.equal(built.smb.recycleBin, false);
  assert.equal(built.smb.recycleRetentionDays, 0);
  assert.deepEqual(parseUsersText(' alice : rw , bob:ro, charlie '), {
    alice: 'rw',
    bob: 'ro',
    charlie: 'rw',
  });
});

test('share backups follow the selected ID across path changes and reject missing sources', () => {
  const shares = [
    { id: 'sh_photo', name: 'photos', path: '/srv/backups' },
    { name: 'docs', path: '/mnt/tank/documents' },
  ];

  // Resolves exact configured path, never /srv/photos
  assert.equal(resolveSharePath(shares, 'photos'), '/srv/backups');
  assert.equal(resolveSharePath(shares, 'docs'), '/mnt/tank/documents');
  assert.equal(resolveSharePath(shares, 'nonexistent'), '');

  const okRes = buildJobSpec(
    {
      kind: 'backup.restic',
      shareName: 'photos',
      backupRepo: '  s3:https://s3.example.com/nas-vault  ',
      keepDaily: 10,
      keepWeekly: 6,
    },
    shares,
  );
  assert.equal(okRes.ok, true);
  if (okRes.ok) {
    assert.deepEqual(okRes.spec, {
      repo: 's3:https://s3.example.com/nas-vault',
      shareId: 'sh_photo',
      keepDaily: 10,
      keepWeekly: 6,
    });
    shares[0].path = '/mnt/photos';
    assert.equal(backupSource(okRes.spec, shares), 'Follows photos · /mnt/photos');
    assert.equal(backupSource(okRes.spec, []), 'Source share unavailable');
    const jobs = [
      { kind: 'backup.restic', name: 'Nightly', spec: okRes.spec },
      { kind: 'backup.restic', name: 'Archive', spec: { paths: ['/mnt/photos'] } },
      { kind: 'snap.create', name: 'Hourly', spec: { shareName: 'photos' } },
      { kind: 'mirror.rclone', name: 'Other', spec: { shareName: 'docs' } },
    ];
    const moved = shareChangeMessage(shares[0], jobs, '/srv/new');
    assert.match(moved, /new folder: Nightly, Hourly/);
    assert.match(moved, /keep using \/mnt\/photos: Archive/);
    const message = shareChangeMessage(shares[0], jobs);
    assert.match(message, /will stop: Nightly/);
    assert.match(message, /removed: Hourly/);
    assert.match(message, /continue: Archive/);
    assert.doesNotMatch(message, /Other/);
  }

  // The program goes in when the form knows it; otherwise the server chooses.
  const withRustic = buildJobSpec({ kind: 'backup.restic', shareName: 'photos', backupRepo: '/r', backupProgram: 'rustic' }, shares);
  assert.equal(withRustic.ok && withRustic.spec.engine, 'rustic');
  const unknown = buildJobSpec({ kind: 'backup.verify', backupRepo: '/r', backupProgram: '' }, shares);
  assert.equal(unknown.ok && 'engine' in unknown.spec, false);

  // A stored password is named only when the form says so.
  const stored = buildJobSpec({ kind: 'backup.restic', shareName: 'photos', backupRepo: '/r', backupSecretName: 'restic:/r' }, shares);
  assert.equal(stored.ok && stored.spec.secretName, 'restic:/r');

  // Rejects empty or whitespace-only repository URLs
  const emptyRepo = buildJobSpec(
    { kind: 'backup.restic', shareName: 'photos', backupRepo: '   ' },
    shares,
  );
  assert.equal(emptyRepo.ok, false);

  // Rejects unknown share (never fabricates /srv/ghost)
  const badShare = buildJobSpec(
    { kind: 'backup.restic', shareName: 'ghost', backupRepo: '/mnt/repo' },
    shares,
  );
  assert.equal(badShare.ok, false);
});

test('buildJobSpec covers all 7 job drivers with real shares, pools, and validation', () => {
  const shares = [{ name: 'media', path: '/mnt/pool/media' }];
  const pools = [
    { name: 'btrfs-data', kind: 'btrfs', mountpoint: '/mnt/pool' },
    { name: 'tank', kind: 'zfs', mountpoint: '/tank' },
  ];

  const snap = buildJobSpec({ kind: 'snap.create', shareName: 'media', snapPrefix: 'hourly', snapKeepCount: 24 }, shares);
  assert.deepEqual(snap, { ok: true, spec: { shareName: 'media', prefix: 'hourly', keepCount: 24 } });

  const mirrorFail = buildJobSpec({ kind: 'mirror.rclone', shareName: 'media', remoteName: '' }, shares);
  assert.equal(mirrorFail.ok, false);

  // A mirror copies unless sync is chosen; only sync carries a delete limit.
  const mirrorOk = buildJobSpec(
    { kind: 'mirror.rclone', shareName: 'media', remoteName: 'b2-vault', destPath: 'nas/media', maxDelete: 25, dryRun: true },
    shares,
  );
  assert.deepEqual(mirrorOk, {
    ok: true,
    spec: { shareName: 'media', remoteName: 'b2-vault', destPath: 'nas/media', mode: 'copy', dryRun: true },
  });
  const mirrorSync = buildJobSpec(
    { kind: 'mirror.rclone', shareName: 'media', remoteName: 'b2-vault', destPath: 'nas/media', mirrorMode: 'sync', maxDelete: 25 },
    shares,
  );
  assert.deepEqual(mirrorSync, {
    ok: true,
    spec: { shareName: 'media', remoteName: 'b2-vault', destPath: 'nas/media', mode: 'sync', maxDelete: 25, dryRun: false },
  });

  const repl = buildJobSpec({ kind: 'repl.send', shareName: 'media', replTarget: 'backup/media', replSshHost: 'root@nas2' }, shares);
  assert.deepEqual(repl, { ok: true, spec: { shareName: 'media', target: 'backup/media', keepOnCopy: 14, sshHost: 'root@nas2' } });
  const replKeep = buildJobSpec({ kind: 'repl.send', shareName: 'media', replTarget: 'backup/media', replKeepOnCopy: 30 }, shares);
  assert.deepEqual(replKeep, { ok: true, spec: { shareName: 'media', target: 'backup/media', keepOnCopy: 30 } });
  assert.equal(buildJobSpec({ kind: 'repl.send', shareName: 'media', replTarget: 'backup/media', replKeepOnCopy: 0 }, shares).ok, false);

  const snapraid = buildJobSpec({ kind: 'maint.snapraid.sync' }, shares, pools);
  assert.deepEqual(snapraid, { ok: true, spec: {} });

  const scrub = buildJobSpec({ kind: 'maint.scrub', poolKind: 'btrfs', poolName: 'btrfs-data' }, shares, pools);
  assert.deepEqual(scrub, { ok: true, spec: { kind: 'btrfs', pool: 'btrfs-data', mountpoint: '/mnt/pool' } });

  const prune = buildJobSpec({ kind: 'recycle.prune', shareName: 'media', pruneOlderThanDays: 14 }, shares);
  assert.deepEqual(prune, { ok: true, spec: { shareName: 'media', olderThanDays: 14 } });

  const pruneBad = buildJobSpec({ kind: 'recycle.prune', shareName: 'media', pruneOlderThanDays: 0 }, shares);
  assert.equal(pruneBad.ok, false);
});

test('extractResticRepos populates suggestions strictly from configured backup.restic jobs', () => {
  assert.deepEqual(extractResticRepos([]), []);

  const jobs = [
    { id: '1', name: 'Snap Media', kind: 'snap.create', spec: { shareName: 'media' } },
    { id: '2', name: 'Photos S3', kind: 'backup.restic', spec: { repo: 's3:https://s3.example.com/photos', paths: ['/srv/backups'] } },
    { id: '3', name: 'Docs S3', kind: 'backup.restic', spec: JSON.stringify({ repo: ' s3:https://s3.example.com/photos ', paths: ['/srv/docs'] }) },
    { id: '4', name: 'Local USB', kind: 'backup.restic', spec: { repo: '/mnt/usb-restic', paths: ['/srv/media'] } },
    { id: '5', name: 'Broken Empty', kind: 'backup.restic', spec: { repo: '   ' } },
  ];

  assert.deepEqual(extractResticRepos(jobs), [
    { repo: 's3:https://s3.example.com/photos', jobNames: ['Photos S3', 'Docs S3'] },
    { repo: '/mnt/usb-restic', jobNames: ['Local USB'] },
  ]);
});

test('fmtBytes formats zero, edge cases, and binary units cleanly', () => {
  assert.equal(fmtBytes(0), '0 B');
  assert.equal(fmtBytes(-50), '0 B');
  assert.equal(fmtBytes(Number.NaN), '0 B');
  assert.equal(fmtBytes(512), '512 B');
  assert.equal(fmtBytes(1024), '1.0 KiB');
  assert.equal(fmtBytes(1536), '1.5 KiB');
  assert.equal(fmtBytes(10 * 1024), '10 KiB');
  assert.equal(fmtBytes(2.5 * 1024 * 1024), '2.5 MiB');
  assert.equal(fmtBytes(4 * 1024 ** 3), '4.0 GiB');
  assert.equal(fmtBytes(12 * 1024 ** 4), '12 TiB');
  assert.equal(fmtBytes(1.2 * 1024 ** 5), '1.2 PiB');
});

test('svgPoints and latestMetricVal calculate accurate SVG polyline coordinates', () => {
  assert.equal(svgPoints(null), '');
  assert.equal(svgPoints([]), '');
  assert.equal(svgPoints([{ ts: 1, mean: 10, max: 10 }]), '');
  assert.equal(latestMetricVal([], '%'), '—');

  // 3 points scaled against maxV = 100 across default width=260, height=64, topMargin=8 (usable=56)
  const pts = [
    { ts: 1, mean: 0, max: 50 },
    { ts: 2, mean: 50, max: 100 },
    { ts: 3, mean: 100, max: 100 },
  ];
  assert.equal(svgPoints(pts), '0.0,64.0 130.0,36.0 260.0,8.0');
  assert.equal(latestMetricVal(pts, '%'), '100.0 %');

  // Flat zero series stays on baseline without NaN
  const zeros = [
    { ts: 1, mean: 0, max: 0 },
    { ts: 2, mean: 0, max: 0 },
  ];
  assert.equal(svgPoints(zeros), '0.0,64.0 260.0,64.0');
  assert.equal(latestMetricVal(zeros, 'MB/s'), '0.0 MB/s');
});

test('filterPaletteItems matches labels, descriptions, and keywords case-insensitively', () => {
  const items = [
    { label: 'Overview', description: 'Host status and metrics', keywords: ['dashboard'] },
    { label: 'New Share', description: 'Create SMB/NFS share', keywords: ['add', 'samba'] },
    { label: 'Protection', description: 'Restic backups and jobs', keywords: ['restore'] },
  ];

  assert.equal(filterPaletteItems(items, '').length, 3);
  assert.deepEqual(
    filterPaletteItems(items, 'new samba').map((i) => i.label),
    ['New Share'],
  );
  assert.deepEqual(
    filterPaletteItems(items, 'RESTORE').map((i) => i.label),
    ['Protection'],
  );
  assert.deepEqual(filterPaletteItems(items, 'nonexistent'), []);
});

test('filterPaletteItems lists search-only items once something is typed', () => {
  const items = [
    { label: 'Storage', keywords: ['pools'] },
    { label: 'Docs: Storage', keywords: ['docs', 'Balance'], searchOnly: true },
  ];
  assert.deepEqual(filterPaletteItems(items, '').map((i) => i.label), ['Storage']);
  assert.deepEqual(filterPaletteItems(items, '  ').map((i) => i.label), ['Storage']);
  assert.deepEqual(filterPaletteItems(items, 'storage').map((i) => i.label), ['Storage', 'Docs: Storage']);
  assert.deepEqual(filterPaletteItems(items, 'balance').map((i) => i.label), ['Docs: Storage']);
});

test('buildJobSpec supports backup.verify with defaults, optional fields, and validation', () => {
  const shares = [{ id: 'sh_1', name: 'photos', path: '/srv/photos' }];

  const minimal = buildJobSpec(
    { kind: 'backup.verify', backupRepo: '  s3:https://s3.example.com/vault  ' },
    shares,
  );
  assert.deepEqual(minimal, {
    ok: true,
    spec: {
      repo: 's3:https://s3.example.com/vault',
      verifyRandomFile: true,
    },
  });

  const full = buildJobSpec(
    {
      kind: 'backup.verify',
      backupRepo: '/mnt/restic-repo',
      verifyReadDataSubset: ' 5% ',
      verifyRandomFile: false,
      verifyMaxSampleMB: 25,
      verifyPingUrl: 'https://hc-ping.com/abc-123',
    },
    shares,
  );
  assert.deepEqual(full, {
    ok: true,
    spec: {
      repo: '/mnt/restic-repo',
      verifyRandomFile: false,
      readDataSubset: '5%',
      maxSampleMB: 25,
      pingUrl: 'https://hc-ping.com/abc-123',
    },
  });

  assert.equal(buildJobSpec({ kind: 'backup.verify', backupRepo: '   ' }, shares).ok, false);
  assert.equal(
    buildJobSpec({ kind: 'backup.verify', backupRepo: '/mnt/repo', verifyPingUrl: 'ftp://bad' }, shares).ok,
    false,
  );
  assert.equal(
    buildJobSpec({ kind: 'backup.verify', backupRepo: '/mnt/repo', verifyMaxSampleMB: 0 }, shares).ok,
    false,
  );
});

test('buildJobSpec supports backup.watch for restic, borg, kopia, and pbs with validation', () => {
  const shares = [];

  for (const tool of ['restic', 'borg', 'kopia', 'pbs']) {
    const res = buildJobSpec(
      { kind: 'backup.watch', watchTool: tool, watchRepo: `/mnt/${tool}-repo` },
      shares,
    );
    assert.deepEqual(res, {
      ok: true,
      spec: {
        tool,
        repo: `/mnt/${tool}-repo`,
        maxAgeHours: 48,
      },
    });
  }

  const custom = buildJobSpec(
    {
      kind: 'backup.watch',
      watchTool: 'restic',
      watchRepo: '  s3:https://b2.example.com/nas  ',
      watchMaxAgeHours: 24,
      watchSecretName: 'job:123:secret',
    },
    shares,
  );
  assert.deepEqual(custom, {
    ok: true,
    spec: {
      tool: 'restic',
      repo: 's3:https://b2.example.com/nas',
      maxAgeHours: 24,
      secretName: 'job:123:secret',
    },
  });

  assert.equal(buildJobSpec({ kind: 'backup.watch', watchTool: 'tar', watchRepo: '/mnt/repo' }, shares).ok, false);
  assert.equal(buildJobSpec({ kind: 'backup.watch', watchTool: 'borg', watchRepo: '   ' }, shares).ok, false);
  assert.equal(buildJobSpec({ kind: 'backup.watch', watchTool: 'borg', watchRepo: '--bad-flag' }, shares).ok, false);
  assert.equal(
    buildJobSpec({ kind: 'backup.watch', watchTool: 'kopia', watchRepo: 'default', watchMaxAgeHours: 0 }, shares).ok,
    false,
  );
});

test('sortReplacementCandidates orders faulted, degraded, and offline disks ahead of healthy members', () => {
  assert.deepEqual(sortReplacementCandidates(null), []);
  assert.deepEqual(sortReplacementCandidates([]), []);

  const members = [
    { name: 'sde', path: '/dev/sde', state: 'spare', readErr: 0, writeErr: 0, cksumErr: 0 },
    { name: 'sda', path: '/dev/sda', state: 'online', readErr: 0, writeErr: 0, cksumErr: 0 },
    { name: 'sdb', path: '/dev/sdb', state: 'offline', readErr: 0, writeErr: 0, cksumErr: 0 },
    { name: 'sdc', path: '/dev/sdc', state: 'online', readErr: 2, writeErr: 0, cksumErr: 5 },
    { name: 'sdd', path: '/dev/sdd', state: 'faulted', readErr: 10, writeErr: 4, cksumErr: 0 },
    { name: 'sdf', path: '/dev/sdf', state: 'degraded', readErr: 1, writeErr: 0, cksumErr: 0 },
  ];
  const originalOrder = members.map((m) => m.name);

  const sorted = sortReplacementCandidates(members);

  // Faulted first, then degraded, then offline, then online with errors, then clean online, then spare
  assert.deepEqual(
    sorted.map((m) => m.name),
    ['sdd', 'sdf', 'sdb', 'sdc', 'sda', 'sde'],
  );
  // Original array is never mutated
  assert.deepEqual(
    members.map((m) => m.name),
    originalOrder,
  );
});

test('shareToEditorState and buildDraftShare preserve previousVersions and previousVersionsBackend cleanly', () => {
  const original = {
    id: 'shr_pv',
    name: 'docs',
    path: '/tank/docs',
    comment: 'Work docs',
    revision: 3,
    smb: {
      enabled: true,
      browseable: true,
      access: 'private',
      users: { alice: 'rw' },
      recycleBin: true,
      recycleRetentionDays: 30,
      timeMachine: false,
      windowsAcls: false,
      audit: false,
      previousVersions: true,
      previousVersionsBackend: 'btrfs',
    },
    nfs: { enabled: false },
  };

  const editor = shareToEditorState(original);
  assert.equal(editor.previousVersions, true);

  editor.comment = 'Updated work docs';
  const updated = buildDraftShare(editor, original);
  assert.equal(updated.smb.previousVersions, true);
  assert.equal(updated.smb.previousVersionsBackend, 'btrfs');

  // Enabling Time Machine disables previousVersions (mutually exclusive with fruit VFS)
  editor.timeMachine = true;
  const withTM = buildDraftShare(editor, original);
  assert.equal(withTM.smb.previousVersions, false);

  // Unchecking previousVersions sets false
  editor.timeMachine = false;
  editor.previousVersions = false;
  const cleared = buildDraftShare(editor, original);
  assert.equal(cleared.smb.previousVersions, false);
});

test('isSelfServiceSession routes non-admin SSO sessions to the member page', () => {
  // internal/auth CompleteOIDC issues role "viewer" (no scopes) to non-admin SSO users.
  assert.equal(isSelfServiceSession({ authenticated: true, role: 'viewer' }), true);
  assert.equal(isSelfServiceSession({ authenticated: true, role: 'member' }), true);
  assert.equal(isSelfServiceSession({ authenticated: true, role: 'admin' }), false);
  assert.equal(isSelfServiceSession({ authenticated: false, role: 'viewer' }), false);
  assert.equal(isSelfServiceSession(null), false);
});

test('quotaToApply leaves quota alone when empty and lets 0 clear an existing quota', () => {
  assert.equal(quotaToApply(null, true), null);
  assert.equal(quotaToApply(undefined, false), null);
  assert.equal(quotaToApply('', true), null);
  assert.equal(quotaToApply(0, true), 0);
  assert.equal(quotaToApply(0, false), null);
  assert.equal(quotaToApply(12.7, false), 12);
  assert.equal(quotaToApply(-1, true), null);
  assert.equal(quotaToApply('abc', true), null);
});

test('buildAlertRouteConfig sends the config each alert kind needs to deliver', () => {
  assert.deepEqual(buildAlertRouteConfig('telegram', { chatId: ' -100 ' }), { ok: true, config: { chatId: '-100' } });
  assert.equal(buildAlertRouteConfig('telegram', {}).ok, false);
  assert.deepEqual(buildAlertRouteConfig('smtp', { smtpFrom: 'a@x', smtpTo: 'b@x' }), {
    ok: true,
    config: { from: 'a@x', to: 'b@x' },
  });
  assert.equal(buildAlertRouteConfig('smtp', { smtpFrom: 'a@x' }).ok, false);
  assert.equal(buildAlertRouteConfig('heartbeat', { failEndpoint: 'ftp://x' }).ok, false);
  assert.deepEqual(buildAlertRouteConfig('ntfy', {}), { ok: true, config: undefined });
});

test('buildJobSpec builds backup.pull.ssh specs into real share folders with validation', () => {
  const shares = [
    { id: 's1', name: 'backups', path: '/srv/backups/' },
    { id: 's2', name: 'media', path: '/srv/media' },
  ];
  const minimal = buildJobSpec(
    { kind: 'backup.pull.ssh', pullSshHost: ' backup@nas.local ', pullRemotePath: '/srv/data', shareName: 'backups' },
    shares,
  );
  assert.deepEqual(minimal, {
    ok: true,
    spec: { sshHost: 'backup@nas.local', port: 22, remotePath: '/srv/data', destPath: '/srv/backups' },
  });

  const full = buildJobSpec(
    {
      kind: 'backup.pull.ssh',
      pullSshHost: 'ops@[2001:db8::10]',
      pullPort: 2222,
      pullRemotePath: '/var/backups/',
      shareName: 'media',
      pullDestSubdir: '/nas2/daily/',
      pullExcludes: '*.tmp\n .cache/ ,\n\nnode_modules',
      pullBandwidthKbps: 5000.7,
      pullDelete: true,
    },
    shares,
  );
  assert.deepEqual(full, {
    ok: true,
    spec: {
      sshHost: 'ops@[2001:db8::10]',
      port: 2222,
      remotePath: '/var/backups/',
      destPath: '/srv/media/nas2/daily',
      delete: true,
      bandwidthKbps: 5000,
      excludes: ['*.tmp', '.cache/', 'node_modules'],
    },
  });

  const base = { kind: 'backup.pull.ssh', pullSshHost: 'nas.local', pullRemotePath: '/srv/data', shareName: 'media' };
  const rejects = [
    { pullSshHost: '' },
    { pullSshHost: '-oProxyCommand=id' },
    { pullSshHost: 'nas.local;id' },
    { pullSshHost: 'a@b@c' },
    { pullSshHost: 'nas local' },
    { pullPort: 0 },
    { pullPort: 70000 },
    { pullPort: 22.5 },
    { pullRemotePath: 'srv/data' },
    { pullRemotePath: '/srv/data;rm -rf /' },
    { pullRemotePath: '/srv/../etc' },
    { pullRemotePath: '/srv/my data' },
    { shareName: 'missing' },
    { pullDestSubdir: '../escape' },
    { pullDestSubdir: 'a//b' },
    { pullExcludes: '--delete-excluded' },
    { pullBandwidthKbps: -1 },
  ];
  for (const override of rejects) {
    const res = buildJobSpec({ ...base, ...override }, shares);
    assert.equal(res.ok, false, `expected rejection for ${JSON.stringify(override)}`);
  }
});

test('sshHostError accepts user@host, IPs, and IPv6 and rejects option injection', () => {
  for (const ok of ['nas.local', 'backup@nas.local', '192.168.1.5', 'ops@[2001:db8::10]', '2001:db8::10']) {
    assert.equal(sshHostError(ok), '', ok);
  }
  for (const bad of ['', '-oProxyCommand=id', 'user@-evil', 'host$(id)', '@host', 'user@', 'a b']) {
    assert.notEqual(sshHostError(bad), '', bad);
  }
});

test('urlBase64ToUint8Array decodes unpadded base64url VAPID keys', () => {
  const bytes = new Uint8Array(65).map((_, i) => (i * 37 + 251) % 256);
  const b64url = Buffer.from(bytes).toString('base64url');
  assert.ok(!b64url.includes('=') && (b64url.includes('-') || b64url.includes('_')));
  assert.deepEqual(Array.from(urlBase64ToUint8Array(b64url)), Array.from(bytes));
  assert.deepEqual(Array.from(urlBase64ToUint8Array('AQID')), [1, 2, 3]);
  assert.throws(() => urlBase64ToUint8Array('not base64!'));
});

test('a new restic job takes monthly retention, weekly prune and excludes', () => {
  const shares = [{ id: 'sh_m', name: 'media', path: '/srv/media' }];
  const built = buildJobSpec(
    { kind: 'backup.restic', shareName: 'media', backupRepo: '/mnt/repo', keepDaily: 7, keepWeekly: 4, keepMonthly: 6, pruneEvery: 'week', backupExclude: ['*.tmp', '/srv/media/cache'] },
    shares,
  );
  assert.equal(built.ok, true);
  assert.deepEqual(built.spec, {
    repo: '/mnt/repo', shareId: 'sh_m', keepDaily: 7, keepWeekly: 4, keepMonthly: 6, pruneEvery: 'week', exclude: ['*.tmp', '/srv/media/cache'],
  });
  const plain = buildJobSpec({ kind: 'backup.restic', shareName: 'media', backupRepo: '/mnt/repo', keepMonthly: 0, pruneEvery: '', backupExclude: [] }, shares);
  assert.deepEqual(plain.spec, { repo: '/mnt/repo', shareId: 'sh_m', keepDaily: 7, keepWeekly: 4 });
});

test('restoring alert credentials keeps unedited settings and permits clearing a tag', () => {
  assert.deepEqual(buildAlertRouteConfig('heartbeat', { failEndpoint: 'https://health.invalid/fail' }, { intervalMinutes: '7' }), {
    ok: true, config: { intervalMinutes: '7', failEndpoint: 'https://health.invalid/fail' },
  });
  assert.deepEqual(buildAlertRouteConfig('apprise', { appriseUrls: ' service://key ' }, { tag: 'old' }), {
    ok: true, config: { urls: 'service://key' },
  });
  assert.deepEqual(buildAlertRouteConfig('pushover', { pushoverApiUrl: ' https://example.invalid/send ' }, { device: 'phone' }), {
    ok: true, config: { device: 'phone', apiUrl: 'https://example.invalid/send' },
  });
  assert.deepEqual(buildAlertRouteConfig('smtp', { smtpFrom: 'a@x', smtpTo: 'b@x' }, { username: 'old', tls: 'tls' }), {
    ok: true, config: { from: 'a@x', to: 'b@x', tls: 'tls' },
  });
});
