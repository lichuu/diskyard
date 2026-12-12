import test from 'node:test';
import assert from 'node:assert/strict';

import {
  asSpecObject,
  buildJobUpdatePayload,
  canQuickRunOrResume,
  getMigrationReview,
  jobRepoInfo,
  jobToEditorState,
  migrationReviewSummary,
  pullDestPreviewForState,
} from '../src/lib/jobEdit.ts';

const sampleShares = [
  { id: 'sh-media', name: 'media', path: '/srv/media' },
  { id: 'sh-docs', name: 'docs', path: '/srv/docs' },
  { id: 'sh-backups', name: 'backups', path: '/srv/backups' },
];

const samplePools = [
  { name: 'tank', kind: 'zfs', mountpoint: '/tank' },
  { name: 'data', kind: 'btrfs', mountpoint: '/mnt/data' },
  { name: 'array0', kind: 'snapraid' },
];

test('migrationReview blocks one-click run/resume and describes affected settings', () => {
  const resticMigrated = {
    id: 'v1-backup-docs',
    name: 'Backup docs (restic)',
    kind: 'backup.restic',
    schedule: '0 2 * * *',
    enabled: false,
    spec: {
      repo: 's3:https://s3.example.com/bucket',
      shareId: 'sh-docs',
      keepDaily: 7,
      keepWeekly: 4,
      secretName: 'job:v1-backup-docs:secret',
      migrationReview: 'Review the V1 backup exclusions and retention settings that V2 cannot preserve.',
    },
  };

  assert.equal(canQuickRunOrResume(resticMigrated), false);
  assert.match(getMigrationReview(resticMigrated), /exclusions and retention/i);

  const summary = migrationReviewSummary(resticMigrated, sampleShares);
  assert.ok(summary);
  assert.ok(summary.affectedFields.includes('keepDaily'));
  assert.ok(summary.affectedFields.includes('source'));
  assert.ok(summary.items.some((i) => i.label.includes('Retention') && i.value.includes('7 daily')));
  assert.ok(summary.items.some((i) => i.label.includes('Source') && i.value.includes('docs')));

  const mirrorMigrated = {
    id: 'v1-mirror-media',
    name: 'Cloud Mirror media',
    kind: 'mirror.rclone',
    schedule: '0 3 * * *',
    enabled: false,
    spec: {
      shareName: 'media',
      remoteName: 'b2-vault',
      destPath: 'media',
      mode: 'sync',
      maxDelete: 25,
      migrationReview: 'Running this mirror would include files excluded in V1.',
    },
  };
  assert.equal(canQuickRunOrResume(mirrorMigrated), false);
  const mirrorSummary = migrationReviewSummary(mirrorMigrated, sampleShares);
  assert.ok(mirrorSummary);
  assert.ok(mirrorSummary.affectedFields.includes('mirrorMode'));
  assert.ok(mirrorSummary.items.some((i) => i.value.includes('sync (maxDelete=25)')));

  const replMigrated = {
    id: 'v1-repl-media',
    name: 'Replicate media',
    kind: 'repl.send',
    schedule: '0 3 * * *',
    enabled: false,
    spec: {
      shareName: 'media',
      target: 'backup-pool/media',
      keepOnCopy: 14,
      migrationReview: 'V1 used keep all snapshots. V2 would prune the copy to the newest 14 snapshots (keepOnCopy=14).',
    },
  };
  assert.equal(canQuickRunOrResume(replMigrated), false);
  const replSummary = migrationReviewSummary(replMigrated, sampleShares);
  assert.ok(replSummary);
  assert.ok(replSummary.affectedFields.includes('replKeepOnCopy'));
  assert.ok(replSummary.items.some((i) => i.value === '14'));

  const normalJob = {
    id: 'job-ok',
    name: 'Daily Snapshot',
    kind: 'snap.create',
    schedule: '0 2 * * *',
    enabled: true,
    spec: { shareName: 'media', prefix: 'auto', keepCount: 14 },
  };
  assert.equal(canQuickRunOrResume(normalJob), true);
  assert.equal(migrationReviewSummary(normalJob, sampleShares), null);
});

test('migrationReview requires explicit confirmation before clearing on PUT', () => {
  const job = {
    id: 'v1-repl-docs',
    name: 'Replicate docs',
    kind: 'repl.send',
    schedule: '0 3 * * *',
    enabled: false,
    spec: {
      shareName: 'docs',
      target: 'backup-pool/docs',
      keepOnCopy: 14,
      migrationReview: 'V1 used keep all snapshots. V2 would prune the copy to the newest 14 snapshots (keepOnCopy=14).',
      customMeta: 'keep-me',
    },
  };

  // Initial state: reviewConfirmed is false, enableAfterReview is false
  const draft = jobToEditorState(job, sampleShares, samplePools);
  assert.equal(draft.reviewConfirmed, false);
  assert.equal(draft.enableAfterReview, false);

  // Saving without confirming keeps migrationReview and forces enabled=false even if draft.enabled was flipped
  draft.replKeepOnCopy = 30;
  draft.enabled = true;
  const unconfirmed = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(unconfirmed.ok, true);
  if (!unconfirmed.ok) return;
  assert.equal(unconfirmed.reviewCleared, false);
  assert.equal(unconfirmed.body.enabled, false);
  assert.equal(unconfirmed.body.spec.migrationReview, job.spec.migrationReview);
  assert.equal(unconfirmed.body.spec.keepOnCopy, 30);
  assert.equal(unconfirmed.body.spec.customMeta, 'keep-me');

  // Confirming review clears migrationReview; stays paused unless enableAfterReview is checked
  draft.reviewConfirmed = true;
  draft.enableAfterReview = false;
  const confirmedPaused = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(confirmedPaused.ok, true);
  if (!confirmedPaused.ok) return;
  assert.equal(confirmedPaused.reviewCleared, true);
  assert.equal(confirmedPaused.body.enabled, false);
  assert.equal('migrationReview' in confirmedPaused.body.spec, false);
  assert.equal(confirmedPaused.body.spec.customMeta, 'keep-me');

  // Confirming review + enableAfterReview enables schedule on PUT
  draft.enableAfterReview = true;
  const confirmedEnabled = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(confirmedEnabled.ok, true);
  if (!confirmedEnabled.ok) return;
  assert.equal(confirmedEnabled.reviewCleared, true);
  assert.equal(confirmedEnabled.body.enabled, true);
  assert.equal('migrationReview' in confirmedEnabled.body.spec, false);
});

test('backup.restic edit preserves hidden fields, secretName, fixed paths, and ID', () => {
  const fixedPathJob = {
    id: 'job-restic-fixed',
    name: 'Legacy Backup',
    kind: 'backup.restic',
    schedule: '0 1 * * *',
    enabled: true,
    spec: {
      repo: 's3:https://s3.example.com/vault',
      paths: ['/srv/custom-a', '/srv/custom-b'],
      keepDaily: 10,
      keepWeekly: 6,
      secretName: 'job:job-restic-fixed:secret',
      hiddenTag: 'preserve-me',
    },
  };

  const draft = jobToEditorState(fixedPathJob, sampleShares, samplePools);
  assert.equal(draft.id, 'job-restic-fixed');
  assert.equal(draft.backupSourceMode, 'paths');
  assert.equal(draft.backupPathsText, '/srv/custom-a\n/srv/custom-b');
  assert.equal(draft.hasStoredSecret, true);

  // Edit only name & schedule: runChange must be false, secretName & paths & hiddenTag preserved
  draft.name = 'Legacy Backup Renamed';
  draft.schedule = '30 1 * * *';
  const res = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(res.ok, true);
  if (!res.ok) return;
  assert.equal(res.runChange, false);
  assert.equal(res.body.name, 'Legacy Backup Renamed');
  assert.equal(res.body.secret, undefined);
  assert.equal(res.body.clearSecret, undefined);
  assert.deepEqual(res.body.spec.paths, ['/srv/custom-a', '/srv/custom-b']);
  assert.equal('shareId' in res.body.spec, false);
  assert.equal(res.body.spec.secretName, 'job:job-restic-fixed:secret');
  assert.equal(res.body.spec.hiddenTag, 'preserve-me');

  // Switch from fixed paths to share mode: paths removed, shareId set
  draft.backupSourceMode = 'share';
  draft.shareName = 'media';
  const switched = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(switched.ok, true);
  if (!switched.ok) return;
  assert.equal(switched.runChange, true);
  assert.equal(switched.body.spec.shareId, 'sh-media');
  assert.equal('paths' in switched.body.spec, false);
  assert.equal(switched.body.spec.secretName, 'job:job-restic-fixed:secret');
});

test('secret and repository credential handling preserves untouched values and rejects conflicts', () => {
  const job = {
    id: 'job-verify-1',
    name: 'Verify Vault',
    kind: 'backup.verify',
    schedule: '0 4 * * 0',
    enabled: true,
    spec: {
      repo: 's3:https://s3.example.com/vault',
      verifyRandomFile: true,
      maxSampleMB: 50,
      secretName: 'job:job-verify-1:secret',
    },
  };

  const draft = jobToEditorState(job, sampleShares, samplePools);
  draft.secret = 'new-pw';
  draft.clearSecret = true;
  const conflict = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(conflict.ok, false);

  // Clear secret removes secretName from spec and sets clearSecret=true
  draft.secret = '';
  draft.clearSecret = true;
  const cleared = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(cleared.ok, true);
  if (!cleared.ok) return;
  assert.equal(cleared.body.clearSecret, true);
  assert.equal('secretName' in cleared.body.spec, false);
  assert.equal(cleared.runChange, true);

  // Repo credentials: blank values are omitted, non-empty sent, cleared keys sent
  draft.clearSecret = false;
  draft.repoCredValues = {
    AWS_ACCESS_KEY_ID: 'AKIA123',
    AWS_SECRET_ACCESS_KEY: '   ',
  };
  draft.repoCredClear = {
    AWS_DEFAULT_REGION: true,
  };
  const withCreds = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(withCreds.ok, true);
  if (!withCreds.ok) return;
  assert.deepEqual(withCreds.body.repoCredentials, { AWS_ACCESS_KEY_ID: 'AKIA123' });
  assert.deepEqual(withCreds.body.clearRepoCredentials, ['AWS_DEFAULT_REGION']);
  assert.equal(withCreds.body.spec.secretName, 'job:job-verify-1:secret');
  assert.equal(withCreds.runChange, true);
});

test('snap.create enforces immutability of shareName and prefix while allowing keepCount/schedule edits', () => {
  const snapJob = {
    id: 'job-snap-1',
    name: 'Daily Media Snap',
    kind: 'snap.create',
    schedule: '0 2 * * *',
    enabled: true,
    spec: { shareName: 'media', prefix: 'daily', keepCount: 14 },
  };

  const draft = jobToEditorState(snapJob, sampleShares, samplePools);
  draft.snapKeepCount = 21;
  const okRes = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(okRes.ok, true);
  if (!okRes.ok) return;
  assert.equal(okRes.body.spec.shareName, 'media');
  assert.equal(okRes.body.spec.prefix, 'daily');
  assert.equal(okRes.body.spec.keepCount, 21);

  draft.shareName = 'docs';
  const badShare = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(badShare.ok, false);

  draft.shareName = 'media';
  draft.snapPrefix = 'weekly';
  const badPrefix = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(badPrefix.ok, false);
});

test('backup.watch preserves and edits tool-specific filters (host, namespace, backupId)', () => {
  const pbsJob = {
    id: 'job-watch-pbs',
    name: 'Watch PBS',
    kind: 'backup.watch',
    schedule: '0 * * * *',
    enabled: true,
    spec: {
      tool: 'pbs',
      repo: 'user@pbs!tok@pbs.local:datastore',
      maxAgeHours: 24,
      namespace: 'prod',
      backupId: 'vm/101',
      secretName: 'job:job-watch-pbs:secret',
    },
  };

  const draft = jobToEditorState(pbsJob, sampleShares, samplePools);
  assert.equal(draft.watchTool, 'pbs');
  assert.equal(draft.watchNamespace, 'prod');
  assert.equal(draft.watchBackupId, 'vm/101');
  assert.deepEqual(jobRepoInfo(pbsJob.kind, pbsJob.spec), {
    tool: 'pbs',
    repo: 'user@pbs!tok@pbs.local:datastore',
  });

  const saved = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(saved.ok, true);
  if (!saved.ok) return;
  assert.equal(saved.runChange, false);
  assert.equal(saved.body.spec.namespace, 'prod');
  assert.equal(saved.body.spec.backupId, 'vm/101');
  assert.equal(saved.body.spec.secretName, 'job:job-watch-pbs:secret');
});

test('backup.pull.ssh resolves share + subdir and also preserves custom destPath', () => {
  const sharePull = {
    id: 'job-pull-1',
    name: 'Pull NAS',
    kind: 'backup.pull.ssh',
    schedule: '0 3 * * *',
    enabled: true,
    spec: {
      sshHost: 'backup@nas.local',
      port: 2222,
      remotePath: '/srv/data',
      destPath: '/srv/backups/nas-copy',
      excludes: ['*.tmp', '.cache/'],
      bandwidthKbps: 5000,
      delete: true,
      secretName: 'job:job-pull-1:secret',
    },
  };

  const d1 = jobToEditorState(sharePull, sampleShares, samplePools);
  assert.equal(d1.pullDestMode, 'share');
  assert.equal(d1.shareName, 'backups');
  assert.equal(d1.pullDestSubdir, 'nas-copy');
  assert.equal(pullDestPreviewForState(d1, sampleShares), '/srv/backups/nas-copy');

  const r1 = buildJobUpdatePayload(d1, sampleShares, samplePools);
  assert.equal(r1.ok, true);
  if (!r1.ok) return;
  assert.equal(r1.runChange, false);
  assert.equal(r1.body.spec.destPath, '/srv/backups/nas-copy');
  assert.deepEqual(r1.body.spec.excludes, ['*.tmp', '.cache/']);
  assert.equal(r1.body.spec.secretName, 'job:job-pull-1:secret');

  const customPull = {
    ...sharePull,
    id: 'job-pull-2',
    spec: { ...sharePull.spec, destPath: '/mnt/external/archive' },
  };
  const d2 = jobToEditorState(customPull, sampleShares, samplePools);
  assert.equal(d2.pullDestMode, 'custom');
  assert.equal(d2.pullDestPath, '/mnt/external/archive');
  assert.equal(pullDestPreviewForState(d2, sampleShares), '/mnt/external/archive');
  const r2 = buildJobUpdatePayload(d2, sampleShares, samplePools);
  assert.equal(r2.ok, true);
  if (!r2.ok) return;
  assert.equal(r2.body.spec.destPath, '/mnt/external/archive');
});

test('asSpecObject handles string JSON, objects, null, and invalid JSON safely', () => {
  assert.deepEqual(asSpecObject('{"a":1}'), { a: 1 });
  assert.deepEqual(asSpecObject({ b: 2 }), { b: 2 });
  assert.deepEqual(asSpecObject(null), {});
  assert.deepEqual(asSpecObject('not-json'), {});
  assert.deepEqual(asSpecObject([1, 2, 3]), {});
});
