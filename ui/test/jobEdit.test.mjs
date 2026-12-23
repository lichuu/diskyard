import test from 'node:test';
import assert from 'node:assert/strict';

import {
  asSpecObject,
  buildJobUpdatePayload,
  formatCommand,
  parseCommand,
  parseCommandLines,
  parseLvmLines,
  jobRepoInfo,
  jobToEditorState,
  keepWords,
  parseExcludeLines,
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
  draft.backupShareId = 'sh-media';
  const switched = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(switched.ok, true);
  if (!switched.ok) return;
  assert.equal(switched.runChange, true);
  assert.equal(switched.body.spec.shareId, 'sh-media');
  assert.equal('paths' in switched.body.spec, false);
  assert.equal(switched.body.spec.secretName, 'job:job-restic-fixed:secret');
});

test('the schedule is always sent: kept, changed, or "" when cleared', () => {
  const job = {
    id: 'j-sched', name: 'Nightly', kind: 'backup.restic', schedule: '0 2 * * *', enabled: true,
    spec: { repo: '/mnt/backup/restic', paths: ['/srv/media'], keepDaily: 7 },
  };
  const draft = jobToEditorState(job, sampleShares, samplePools);
  // The server keeps a schedule that is left out, so the form never leaves it out.
  draft.name = 'Nightly renamed';
  let res = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(res.ok, true);
  if (!res.ok) return;
  assert.equal(res.body.schedule, '0 2 * * *');
  assert.equal(res.body.enabled, true);

  draft.schedule = '  ';
  res = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(res.ok, true);
  if (!res.ok) return;
  assert.equal('schedule' in res.body, true);
  assert.equal(res.body.schedule, '');
  assert.equal(JSON.parse(JSON.stringify(res.body)).schedule, '');
});

test('the program of a backup, verify or watch job is kept, and written only when it changes', () => {
  for (const [kind, rest] of [
    ['backup.restic', { paths: ['/srv/a'], keepDaily: 7, keepWeekly: 4 }],
    ['backup.verify', { verifyRandomFile: false }],
    ['backup.watch', { tool: 'restic', maxAgeHours: 48 }],
  ]) {
    const edit = (engine, pick) => {
      const spec = { repo: '/mnt/repo', ...rest, ...(engine ? { engine } : {}) };
      const draft = jobToEditorState({ id: 'j', name: 'J', kind, schedule: '', enabled: true, spec }, sampleShares, samplePools);
      const shown = draft.backupProgram;
      if (pick) draft.backupProgram = pick;
      const res = buildJobUpdatePayload(draft, sampleShares, samplePools);
      assert.equal(res.ok, true);
      const { engine: saved, ...others } = res.body.spec;
      assert.deepEqual(others, { repo: '/mnt/repo', ...rest });
      return [shown, saved, res.runChange];
    };
    // A job from 2.0.0 names none: it is restic's and stays as it is.
    assert.deepEqual(edit(undefined), ['restic', undefined, false], kind);
    assert.deepEqual(edit(undefined, 'rustic'), ['restic', 'rustic', true], kind);
    assert.deepEqual(edit('rustic'), ['rustic', 'rustic', false], kind);
    assert.deepEqual(edit('rustic', 'restic'), ['rustic', 'restic', true], kind);
    assert.deepEqual(edit('restic'), ['restic', 'restic', false], kind);
  }
});

test('backup.restic commands before/after and LVM volumes are editable and keep their exact arguments', () => {
  const job = {
    id: 'backup-vms',
    name: 'Backup vms (restic)',
    kind: 'backup.restic',
    schedule: '30 1 * * *',
    enabled: true,
    spec: {
      repo: '/mnt/repo',
      paths: ['/srv/photos'],
      keepDaily: 7,
      keepWeekly: 0,
      before: [['/usr/bin/env', 'DISKYARD_BACKUP=vms', '/usr/bin/systemctl', 'stop', 'app.service']],
      after: [['/usr/local/bin/notify', "it's done", '']],
      lvmSnapshots: [{ volume: 'vg0/vm-101-disk-0' }, { volume: 'vg0/db', mount: '/mnt/snap/db', mountOptions: 'ro,nouuid' }],
    },
  };
  const draft = jobToEditorState(job, sampleShares, samplePools);
  assert.equal(draft.backupBeforeText, '/usr/bin/env DISKYARD_BACKUP=vms /usr/bin/systemctl stop app.service');
  assert.equal(draft.backupAfterText, `/usr/local/bin/notify 'it'\\''s done' ''`);
  assert.equal(draft.backupLvmText, 'vg0/vm-101-disk-0\nvg0/db /mnt/snap/db ro,nouuid');

  // Untouched, every argument comes back exactly: nothing changes.
  const same = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(same.ok, true);
  if (!same.ok) return;
  assert.equal(same.runChange, false);
  assert.deepEqual(same.body.spec.before, job.spec.before);
  assert.deepEqual(same.body.spec.after, job.spec.after);
  assert.deepEqual(same.body.spec.lvmSnapshots, job.spec.lvmSnapshots);

  // Edited: quotes group words, a cleared box removes the field.
  draft.backupBeforeText = '/usr/bin/docker stop "my db"\n\n/usr/bin/sync';
  draft.backupAfterText = '';
  draft.backupLvmText = 'vg0/vm-102 noload';
  const edited = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(edited.ok, true);
  if (!edited.ok) return;
  assert.equal(edited.runChange, true);
  assert.deepEqual(edited.body.spec.before, [['/usr/bin/docker', 'stop', 'my db'], ['/usr/bin/sync']]);
  assert.equal('after' in edited.body.spec, false);
  assert.deepEqual(edited.body.spec.lvmSnapshots, [{ volume: 'vg0/vm-102', mountOptions: 'noload' }]);

  // LVM volumes alone are a source.
  draft.backupPathsText = '';
  const lvmOnly = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(lvmOnly.ok, true);
  if (!lvmOnly.ok) return;
  assert.equal('paths' in lvmOnly.body.spec, false);
  draft.backupLvmText = '';
  assert.equal(buildJobUpdatePayload(draft, sampleShares, samplePools).ok, false);

  // Plain-word errors for what the server would refuse.
  for (const [field, text, want] of [
    ['backupBeforeText', 'systemctl stop app', "full path"],
    ['backupAfterText', '/bin/echo "open', 'quote is not closed'],
    ['backupLvmText', 'vm-101', 'group/volume'],
    ['backupLvmText', 'vg0/a relative/dir opts extra', 'separated by spaces'],
  ]) {
    const bad = jobToEditorState(job, sampleShares, samplePools);
    bad[field] = text;
    const res = buildJobUpdatePayload(bad, sampleShares, samplePools);
    assert.equal(res.ok, false, text);
    if (!res.ok) assert.match(res.error, new RegExp(want), text);
  }
});

test('commands round-trip through one line each', () => {
  for (const argv of [
    ['/usr/bin/systemctl', 'stop', 'app.service'],
    ['/bin/sh', '-c', 'pg_dump db > "/srv/dump $(date).sql"'],
    ['/usr/bin/printf', "a'b", '', 'tab\there', 'back\\slash'],
  ]) {
    assert.deepEqual(parseCommand(formatCommand(argv)).argv, argv);
  }
  assert.deepEqual(parseCommandLines('  /a b  \n\n/c').commands, [['/a', 'b'], ['/c']]);
  assert.deepEqual(parseLvmLines('vg/a /mnt/x ro\nvg/b').sources, [
    { volume: 'vg/a', mount: '/mnt/x', mountOptions: 'ro' },
    { volume: 'vg/b' },
  ]);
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

test('backup.watch keeps, changes and drops the folders it covers', () => {
  const job = {
    id: 'w', name: 'Watch', kind: 'backup.watch', schedule: '0 4 * * *', enabled: true,
    spec: { tool: 'restic', repo: 's3:bkt/nas', maxAgeHours: 48, paths: ['/srv/photos'] },
  };
  const save = (text) => {
    const draft = jobToEditorState(job, sampleShares, samplePools);
    if (text !== undefined) draft.watchPathsText = text;
    return buildJobUpdatePayload(draft, sampleShares, samplePools);
  };
  assert.equal(save().runChange, false);
  assert.deepEqual(save('/srv/photos\n\n /srv/docs ').body.spec.paths, ['/srv/photos', '/srv/docs']);
  assert.equal('paths' in save('').body.spec, false);
  const other = jobToEditorState({ ...job, spec: { ...job.spec, engine: 'rustic' } }, sampleShares, samplePools);
  other.watchTool = 'borg';
  assert.equal('engine' in buildJobUpdatePayload(other, sampleShares, samplePools).body.spec, false);
  assert.equal(save('photos').ok, false);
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

test('restic retention reads as a short list without the counts that are 0', () => {
  assert.equal(keepWords(7, 4, 6), '7 daily, 4 weekly, 6 monthly');
  assert.equal(keepWords(7, 4, 0), '7 daily, 4 weekly');
  assert.equal(keepWords(7, 4), '7 daily, 4 weekly');
});

test('exclude patterns are one per line and refuse what restic would misread', () => {
  assert.deepEqual(parseExcludeLines(' *.tmp \n\n/srv/media/cache\n'), { patterns: ['*.tmp', '/srv/media/cache'] });
  assert.match(parseExcludeLines('!keep.me').error, /includes again/);
  assert.match(parseExcludeLines('/**').error, /leave out everything/);
});

test('restic edit sends monthly retention, weekly prune, excludes and settings, and keeps unknown fields', () => {
  const job = {
    id: 'job-r', name: 'Nightly', kind: 'backup.restic', schedule: '0 2 * * *', enabled: true,
    spec: {
      repo: '/mnt/repo', shareId: 'sh-media', keepDaily: 7, keepWeekly: 4,
      lvmSnapshots: [{ volume: 'vg0/db', mount: '/mnt/snap/db' }],
      report: { type: 'gatus', url: 'https://status.example/api/v1/endpoints/x/external', hasToken: true },
      futureField: { a: 1 },
    },
  };
  const draft = jobToEditorState(job, sampleShares, samplePools);
  assert.equal(draft.keepMonthly, 0);
  assert.equal(draft.pruneEvery, '');
  assert.equal(draft.backupSettings, false);
  assert.equal(draft.reportType, 'gatus');
  assert.equal(draft.reportHasToken, true);

  const same = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(same.ok, true);
  assert.equal(same.runChange, false);
  assert.deepEqual(same.body.spec, job.spec);
  assert.equal(same.body.reportToken, undefined);

  draft.keepMonthly = 6;
  draft.pruneEvery = 'week';
  draft.backupExcludeText = '*.tmp\n/srv/media/cache';
  draft.backupSettings = true;
  const res = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(res.ok, true);
  assert.deepEqual(res.body.spec, {
    ...job.spec,
    keepMonthly: 6,
    pruneEvery: 'week',
    exclude: ['*.tmp', '/srv/media/cache'],
    settings: true,
  });

  // Back to the defaults removes the fields again.
  Object.assign(draft, { keepMonthly: 0, pruneEvery: '', backupExcludeText: '', backupSettings: false });
  const back = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.deepEqual(back.body.spec, job.spec);
  assert.equal(back.runChange, false);

  draft.backupExcludeText = '!nope';
  assert.equal(buildJobUpdatePayload(draft, sampleShares, samplePools).ok, false);
});

test("a restic backup can hold only Diskyard's settings", () => {
  const draft = jobToEditorState({ id: 'j', name: 'Settings', kind: 'backup.restic', schedule: '', enabled: true, spec: { repo: '/mnt/repo', paths: ['/srv/x'] } }, sampleShares, samplePools);
  draft.backupPathsText = '';
  assert.equal(buildJobUpdatePayload(draft, sampleShares, samplePools).ok, false);
  draft.backupSettings = true;
  const res = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(res.ok, true);
  assert.deepEqual(res.body.spec, { repo: '/mnt/repo', settings: true });
});

test('a report is kept, changed, sent a token or removed, on any kind', () => {
  const job = {
    id: 'j2', name: 'Scrub', kind: 'maint.scrub', schedule: '0 3 1 * *', enabled: true,
    spec: { kind: 'zfs', pool: 'tank', report: { type: 'healthchecks', url: 'https://hc-ping.com/abc', hasToken: true } },
  };
  const draft = jobToEditorState(job, sampleShares, samplePools);
  // A new token for the same address goes beside the spec.
  draft.reportToken = ' s3cret ';
  let res = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(res.body.reportToken, 's3cret');
  assert.deepEqual(res.body.spec.report, job.spec.report);
  assert.equal(res.runChange, true);

  // Another address does not claim the stored token.
  draft.reportToken = '';
  draft.reportUrl = 'https://hc-ping.com/def';
  res = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.deepEqual(res.body.spec.report, { type: 'healthchecks', url: 'https://hc-ping.com/def' });
  assert.equal(res.body.reportToken, undefined);

  draft.reportUrl = 'ftp://nope';
  assert.equal(buildJobUpdatePayload(draft, sampleShares, samplePools).ok, false);

  // None removes the report, and a typed token is not sent.
  draft.reportType = '';
  draft.reportToken = 'ignored';
  res = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.equal(res.ok, true);
  assert.equal('report' in res.body.spec, false);
  assert.equal(res.body.reportToken, undefined);

  // A job without one gets one.
  const plain = jobToEditorState({ ...job, spec: { kind: 'zfs', pool: 'tank' } }, sampleShares, samplePools);
  assert.equal(plain.reportType, '');
  plain.reportType = 'gatus';
  plain.reportUrl = 'https://status.example/api/v1/endpoints/x/external';
  plain.reportToken = 'tok';
  res = buildJobUpdatePayload(plain, sampleShares, samplePools);
  assert.deepEqual(res.body.spec.report, { type: 'gatus', url: 'https://status.example/api/v1/endpoints/x/external' });
  assert.equal(res.body.reportToken, 'tok');
});

test('a report of a type this console does not know survives an edit', () => {
  const job = { id: 'j3', name: 'X', kind: 'maint.snapraid.sync', schedule: '', enabled: true, spec: { report: { type: 'ntfy', url: 'https://ntfy.example/t', extra: 1 } } };
  const draft = jobToEditorState(job, sampleShares, samplePools);
  const res = buildJobUpdatePayload(draft, sampleShares, samplePools);
  assert.deepEqual(res.body.spec, job.spec);
});

test('renaming a sparse job never opts into pruning, deletion, or a different source', () => {
  for (const [kind, spec] of [
    ['snap.create', { shareName: 'media' }],
    ['backup.restic', { repo: '/mnt/repo', settings: true }],
    ['backup.restic', { repo: '/mnt/repo', lvmSnapshots: [{ volume: 'vg/data' }] }],
    ['backup.restic', { repo: '/mnt/repo', shareId: 'sh-gone' }],
    ['backup.restic', { repo: '/mnt/repo', paths: ['/srv/shared'] }],
    ['mirror.rclone', { remoteName: 'archive', shareName: 'docs', mode: 'sync' }],
    ['backup.pull.ssh', { sshHost: 'example.test', remotePath: '/srv/docs', destPath: '/srv/backups/data', excludes: ['private,old/**'] }],
  ]) {
    const draft = jobToEditorState({ id: 'a', name: 'A', kind, schedule: '', enabled: true, spec }, sampleShares);
    draft.name = 'B';
    const saved = buildJobUpdatePayload(draft, sampleShares);
    assert.equal(saved.ok, true, kind);
    assert.deepEqual(saved.body.spec, spec, kind);
    assert.equal(saved.runChange, false, kind);
  }
});

test('a share that disappeared or was recreated never silently replaces the saved ID', () => {
  const job = { id: 's', name: 'S', kind: 'backup.restic', schedule: '', enabled: true,
    spec: { repo: '/mnt/repo', shareId: 'sh-media' }, updatedAt: '2026-12-19T11:22:33.456Z' };
  const draft = jobToEditorState(job, sampleShares);
  job.updatedAt = '2026-12-19T11:23:00Z';
  draft.keepDaily = 2;
  const updated = buildJobUpdatePayload(draft, [{ name: 'media', id: 'new', path: '/srv/other' }]);
  assert.equal(updated.body.expectedUpdatedAt, '2026-12-19T11:22:33.456Z');
  assert.deepEqual(updated.body.spec, { ...job.spec, keepDaily: 2 });
});

test('settings-only jobs require an explicit selection when switching to a share', () => {
  const job = { id: 's', name: 'S', kind: 'backup.restic', schedule: '', enabled: true,
    spec: { repo: '/mnt/repo', settings: true } };
  const draft = jobToEditorState(job, sampleShares);
  assert.equal(draft.backupSourceMode, 'paths');
  assert.equal(draft.keepDaily, 0);
  assert.equal(draft.keepWeekly, 0);
  draft.backupSourceMode = 'share';
  assert.equal(buildJobUpdatePayload(draft, sampleShares).ok, false);
  draft.backupShareId = 'sh-docs';
  assert.equal(buildJobUpdatePayload(draft, sampleShares).body.spec.shareId, 'sh-docs');
});

test('a sync mirror with no deletion allowance keeps its original root and zero limit', () => {
  const draft = jobToEditorState({ id: 'm', name: 'Mirror', kind: 'mirror.rclone', schedule: '', enabled: true,
    spec: { remoteName: 'archive', shareName: 'docs', mode: 'sync' } }, sampleShares);
  assert.equal(draft.maxDelete, 0);
  draft.dryRun = true;
  const saved = buildJobUpdatePayload(draft, sampleShares);
  assert.deepEqual(saved.body.spec, { ...draft.originalSpec, dryRun: true });
});
