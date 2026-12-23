import test from 'node:test';
import assert from 'node:assert/strict';
import { shareGroups } from '../src/lib/overview.ts';
import {
  checkAction,
  coveringJobs,
  jobCoversShare,
  jobToRestoreFrom,
  jobToShow,
  normalizeRepo,
  onlyRepo,
  pathCovers,
  protectionPill,
  jobFacts,
  jobGroup,
  jobWhat,
  jobsPill,
  lastRunPill,
  newestFirst,
  providerWords,
  repoName,
  scheduleChoice,
  defaultScheduleChoice,
  scheduleFor,
  scheduleWords,
  tookWords,
  triggerWords,
  withoutPassword,
} from '../src/lib/protection.ts';

const now = Date.parse('2026-12-14T12:00:00Z');
const shares = [
  { id: 's1', name: 'documents', path: '/srv/documents' },
  { id: 's2', name: 'media', path: '/srv/media/' },
];

test('a schedule reads as a person would say it', () => {
  assert.equal(scheduleWords(''), 'Only when you run it');
  assert.equal(scheduleWords('0 2 * * *'), 'Every night at 2:00');
  assert.equal(scheduleWords('30 2 * * *'), 'Every night at 2:30');
  assert.equal(scheduleWords('0 14 * * *'), 'Every day at 14:00');
  assert.equal(scheduleWords('0 * * * *'), 'Every hour');
  assert.equal(scheduleWords('15 * * * *'), 'Every hour at :15');
  assert.equal(scheduleWords('0 4 * * 0'), 'Every Sunday at 4:00');
  assert.equal(scheduleWords('0 3 * * 6'), 'Every Saturday at 3:00');
  assert.equal(scheduleWords('0 4 1 * *'), 'Every month on the 1st at 4:00');
  assert.equal(scheduleWords('0 4 22 * *'), 'Every month on the 22nd at 4:00');
  assert.equal(scheduleWords('0 4 12 * *'), 'Every month on the 12th at 4:00');
  assert.equal(scheduleWords('@weekly'), 'Every Sunday at 0:00');
  assert.equal(scheduleWords('*/5 * * * *'), 'Custom schedule');
  assert.equal(scheduleWords('0 2 * * 1-5'), 'Custom schedule');
});

test('schedule presets round-trip and Custom keeps the typed text', () => {
  assert.equal(scheduleChoice('0 2 * * *'), 'night');
  assert.equal(scheduleChoice(' 0 * * * * '), 'hour');
  assert.equal(scheduleChoice('30 2 * * *'), 'custom');
  assert.equal(scheduleChoice(''), 'custom');
  assert.equal(scheduleFor('week', 'ignored'), '0 3 * * 0');
  assert.equal(scheduleFor('custom', ' 5 4 * * * '), '5 4 * * *');
  assert.equal(scheduleFor('custom', ''), '');
  assert.equal(scheduleFor('month', ''), '0 3 1 * *');
  assert.equal(scheduleChoice('0 3 1 * *'), 'month');
  assert.equal(scheduleWords('0 3 1 * *'), 'Every month on the 1st at 3:00');
});

test('a new scrub starts monthly, everything else nightly', () => {
  assert.equal(defaultScheduleChoice('maint.scrub'), 'month');
  assert.equal(defaultScheduleChoice('backup.restic'), 'night');
});

test('jobs sit under what they protect against', () => {
  assert.equal(jobGroup('backup.restic'), 'backups');
  assert.equal(jobGroup('mirror.rclone'), 'backups');
  assert.equal(jobGroup('backup.pull.ssh'), 'backups');
  assert.equal(jobGroup('repl.send'), 'backups');
  assert.equal(jobGroup('snap.create'), 'snapshots');
  assert.equal(jobGroup('maint.scrub'), 'upkeep');
  assert.equal(jobGroup('backup.verify'), 'upkeep');
  assert.equal(jobGroup('recycle.prune'), 'upkeep');
  assert.equal(jobGroup('something.new'), 'upkeep');
});

test('a job says what it does without its kind', () => {
  assert.equal(jobWhat('backup.restic', { repo: 's3:b/nas', paths: ['/srv/documents'] }, shares), 'Backs up documents to b');
  assert.equal(jobWhat('backup.restic', { repo: 'r', shareId: 's2' }, shares), 'Backs up media to r');
  assert.equal(jobWhat('backup.restic', { repo: 'r', shareId: 's2', engine: 'rustic' }, shares), 'Backs up media to r');
  assert.equal(jobWhat('backup.verify', { repo: 'r', engine: 'rustic' }, shares), 'Checks the backup in r');
  assert.equal(jobWhat('backup.restic', { repo: 'r', shareId: 'gone' }, shares), 'Backs up a share that is gone to r');
  assert.equal(jobWhat('backup.restic', { repo: 'r', paths: ['/opt/x'] }, shares), 'Backs up /opt/x to r');
  assert.equal(jobWhat('snap.create', { shareName: 'media', keepCount: 14 }), 'Keeps 14 snapshots of media');
  assert.equal(jobWhat('mirror.rclone', { shareName: 'media', remoteName: 'b2' }), 'Copies media to b2');
  assert.equal(jobWhat('mirror.rclone', { shareName: 'media', remoteName: 'b2', mode: 'sync' }), 'Mirrors media to b2');
  assert.equal(jobWhat('backup.pull.ssh', { sshHost: 'u@h', remotePath: '/data', destPath: '/srv/media' }, shares), 'Pulls u@h:/data into media');
  assert.equal(jobWhat('repl.send', { shareName: 'media', target: 'bk/media', sshHost: 'root@b' }), 'Sends snapshots of media to bk/media on root@b');
  assert.equal(jobWhat('maint.scrub', { kind: 'zfs', pool: 'tank' }), 'Checks tank for damaged data');
  assert.equal(jobWhat('recycle.prune', { shareName: 'media', olderThanDays: 30 }), 'Empties the recycle bin of media after 30 days');
  assert.equal(jobWhat('backup.watch', { repo: 'r', maxAgeHours: 48 }), 'Warns when the backup in r is over 48 hours old');
  assert.equal(jobWhat('backup.watch', { tool: 'restic', repo: 'b2:bucket:nas' }), 'Watches the backup in Backblaze B2');
  assert.equal(jobWhat('backup.watch', { tool: 'borg', repo: 'ssh://nas:pw@h/repo' }), 'Watches the backup in ssh://nas@h/repo');
  assert.equal(jobWhat('odd.kind', null), 'odd.kind');
});

test('a job with many folders names three and counts the rest', () => {
  const paths = ['/srv/documents', '/srv/media', '/a', '/b'];
  const repo = 's3:https://s3.us-east-005.backblazeb2.com/bucket/nas';
  assert.equal(jobWhat('backup.restic', { repo, paths }, shares), 'Backs up documents, media, /a, /b to Backblaze B2');
  assert.equal(
    jobWhat('backup.restic', { repo, engine: 'rustic', paths: [...paths, '/c', '/d'] }, shares),
    'Backs up documents, media, /a and 3 more to Backblaze B2',
  );
  assert.equal(jobWhat('backup.restic', { repo, lvmSnapshots: [{ volume: 'vg0/vm-1' }] }), 'Backs up vg0/vm-1 to Backblaze B2');
  assert.equal(jobWhat('backup.restic', { repo, settings: true }), "Backs up Diskyard's settings to Backblaze B2");
});

test('a repository has a short name', () => {
  for (const [repo, name] of [
    ['/mnt/backup/nas', '/mnt/backup/nas'],
    ['/mnt/a:b@c/nas', '/mnt/a:b@c/nas'],
    ['local:/mnt/backup', '/mnt/backup'],
    ['b2:bucket:path', 'Backblaze B2'],
    ['s3:https://s3.us-east-005.backblazeb2.com/bucket/nas', 'Backblaze B2'],
    ['s3:s3.us-east-005.backblazeb2.com/bucket', 'Backblaze B2'],
    ['s3:https://S3.EU-central-003.BackblazeB2.com:443/bucket', 'Backblaze B2'],
    ['s3:s3.amazonaws.com/bucket', 'Amazon S3'],
    ['s3:https://s3.eu-west-1.amazonaws.com/bucket', 'Amazon S3'],
    ['s3:https://bucket.s3-us-west-2.amazonaws.com', 'Amazon S3'],
    ['s3:https://s3.eu-central-1.wasabisys.com/bucket', 'Wasabi'],
    ['s3:https://abc123.r2.cloudflarestorage.com/bucket', 'Cloudflare R2'],
    // Hosts that only look like a provider's.
    ['s3:https://backblazeb2.com.example.org/bucket', 'backblazeb2.com.example.org'],
    ['s3:https://notbackblazeb2.com/bucket', 'notbackblazeb2.com'],
    ['s3:https://example.org/s3.amazonaws.com', 'example.org'],
    ['s3:https://ec2-1-2-3-4.compute-1.amazonaws.com/b', 'ec2-1-2-3-4.compute-1.amazonaws.com'],
    ['s3:https://wasabisys.com@example.org/b', 'example.org'],
    ['s3:http://minio.lan:9000/bucket', 'minio.lan'],
    ['s3:minio.lan:9000/bucket', 'minio.lan'],
    ['s3:https://key:secret@minio.lan/bucket', 'minio.lan'],
    ['s3:key:secret@minio.lan/bucket', 'minio.lan'],
    ['sftp:nas@backup.example:/repo', 'backup.example'],
    ['sftp:backup.example:/repo', 'backup.example'],
    ['sftp:nas:pw@backup.example:/repo', 'backup.example'],
    ['sftp://nas@backup.example:2222//repo', 'backup.example'],
    ['sftp:nas@[fd00::1]:/repo', '[fd00::1]'],
    ['rest:https://nas:p@ss@backup.example:8000/nas', 'backup.example'],
    ['rest:https://nas:p/w@backup.example:8000/nas', 'backup.example'],
    ['rest:http://[fd00::1]:8000/', '[fd00::1]'],
    ['azure:container:/nas', 'Azure Blob Storage'],
    ['gs:bucket:/nas', 'Google Cloud Storage'],
    ['rclone:offsite:nas', 'offsite'],
    ['swift:container:/nas', 'swift:container:/nas'],
    ['', ''],
  ]) assert.equal(repoName(repo), name, repo);
  // Another tool's address stays whole, without a password.
  assert.equal(repoName('ssh://nas:pw@h:22/./repo', 'borg'), 'ssh://nas@h:22/./repo');
  assert.equal(repoName('nas@h:repo', 'borg'), 'nas@h:repo');
  assert.equal(repoName('nas:pw@h:repo', 'borg'), 'nas@h:repo');
  assert.equal(repoName('root@pam!diskyard@pbs.lan:8007:store', 'pbs'), 'root@pam!diskyard@pbs.lan:8007:store');
  assert.equal(repoName('default', 'kopia'), 'default');
});

test('an address loses its password and nothing else', () => {
  for (const [repo, shown] of [
    ['rest:https://nas:pw@h:8000/nas', 'rest:https://nas@h:8000/nas'],
    ['rest:https://:pw@h/nas', 'rest:https://h/nas'],
    ['rest:https://nas:p@ss@h/a@b', 'rest:https://nas@h/a@b'],
    ['rest:https://nas:p/w#x@h/nas', 'rest:https://nas@h/nas'],
    ['rest:https://h:8000/a@b', 'rest:https://h:8000/a@b'],
    ['rest:http://[fd00::1]:8000/a@b', 'rest:http://[fd00::1]:8000/a@b'],
    ['sftp:nas:pw@h:/repo', 'sftp:nas@h:/repo'],
    ['sftp:nas@h:/repo', 'sftp:nas@h:/repo'],
    ['rclone:offsite:me@home:x', 'rclone:offsite:me@home:x'],
    ['b2:bucket:me@home', 'b2:bucket:me@home'],
  ]) assert.equal(withoutPassword(repo), shown, repo);
});

test('an opened job says what it works on', () => {
  assert.deepEqual(
    jobFacts('backup.restic', {
      repo: 'rest:https://nas:pw@h/nas',
      engine: 'rustic',
      paths: ['/srv/documents', '/etc'],
      lvmSnapshots: [{ volume: 'vg0/vm-1' }, { volume: 'vg0/vm-2', mount: '/x' }],
      exclude: ['*.tmp', '*.bak'],
    }, shares),
    [
      { label: 'Folders', values: ['documents', '/etc'] },
      { label: 'LVM volumes', values: ['vg0/vm-1', 'vg0/vm-2'], code: true },
      { label: 'Repository', values: ['rest:https://nas@h/nas'], code: true },
      { label: 'Program', values: ['Rustic'] },
      { label: 'Excluded', values: ['2 patterns'] },
    ],
  );
  assert.deepEqual(jobFacts('backup.restic', { repo: '/r', shareId: 's2', exclude: ['x'] }, shares), [
    { label: 'Folders', values: ['media'] },
    { label: 'Repository', values: ['/r'], code: true },
    { label: 'Program', values: ['restic'] },
    { label: 'Excluded', values: ['1 pattern'] },
  ]);
  assert.deepEqual(jobFacts('backup.verify', { repo: '/r', engine: 'rustic' }), [
    { label: 'Repository', values: ['/r'], code: true },
    { label: 'Program', values: ['Rustic'] },
  ]);
  assert.deepEqual(jobFacts('backup.watch', { tool: 'restic', repo: '/r', engine: 'rustic' }), [
    { label: 'Repository', values: ['/r'], code: true },
    { label: 'Program', values: ['Rustic'] },
  ]);
  assert.deepEqual(jobFacts('backup.watch', { tool: 'borg', repo: 'nas@h:r' }), [{ label: 'Repository', values: ['nas@h:r'], code: true }]);
  assert.deepEqual(jobFacts('maint.scrub', { pool: 'tank' }), []);
  assert.deepEqual(jobFacts('backup.restic', null), [{ label: 'Program', values: ['restic'] }]);
});

test('the last-run pill says how it went and when', () => {
  assert.deepEqual(lastRunPill(undefined, now), { text: 'Never run', tone: '' });
  assert.deepEqual(lastRunPill({ status: 'running', startedAt: '2026-12-14T11:00:00Z' }, now), { text: 'Running now', tone: 'on' });
  assert.deepEqual(lastRunPill({ status: 'ok', startedAt: '2026-12-14T05:00:00Z', finishedAt: '2026-12-14T06:00:00Z' }, now), { text: 'Successful, 6 hours ago', tone: 'on' });
  assert.deepEqual(lastRunPill({ status: 'failed', startedAt: '2026-12-13T10:00:00Z' }, now), { text: 'Failed, yesterday', tone: 'broken' });
  assert.deepEqual(lastRunPill({ status: 'canceled', startedAt: 'bad' }, now), { text: 'Stopped', tone: 'hold' });
});

test('durations, triggers, providers and snapshot order', () => {
  assert.equal(tookWords(0), 'under 1 s');
  assert.equal(tookWords(42_400), '42 s');
  assert.equal(tookWords(180_000), '3 min');
  assert.equal(tookWords(185_000), '3 min 5 s');
  assert.equal(tookWords(3_900_000), '1 h 5 min');
  assert.equal(triggerWords('schedule'), 'On schedule');
  assert.equal(triggerWords('manual'), 'By hand');
  assert.equal(triggerWords('other'), 'other');
  assert.equal(providerWords('b2'), 'Backblaze B2');
  assert.equal(providerWords('ftp'), 'ftp');
  const sorted = newestFirst([{ createdAt: '2026-01-01' }, { createdAt: '2026-03-01' }, { createdAt: '2026-02-01' }]);
  assert.deepEqual(sorted.map((s) => s.createdAt), ['2026-03-01', '2026-02-01', '2026-01-01']);
});

test('the jobs together are successful only when every active one succeeded', () => {
  const job = (status, enabled = true) => ({ enabled, lastRun: status ? { status } : null });
  assert.deepEqual(jobsPill([job('ok'), job('ok'), job('failed', false)]), { text: 'All jobs successful', tone: 'on' });
  assert.deepEqual(jobsPill([job('ok'), job('failed'), job('')]), { text: '1 failed', tone: 'broken' });
  for (const other of ['', 'running', 'canceled']) assert.equal(jobsPill([job('ok'), job(other)]), null);
  assert.equal(jobsPill([]), null);
});

const media = { id: 's2', name: 'media', path: '/srv/media' };
const restic = (id, spec, more = {}) => ({ id, kind: 'backup.restic', enabled: true, spec, ...more });
const verify = (id, repo, more = {}) => ({ id, kind: 'backup.verify', enabled: true, spec: { repo }, ...more });
const watch = (id, spec, more = {}) => ({ id, kind: 'backup.watch', enabled: true, spec, ...more });

test('repositories and folders are compared as the server compares them', () => {
  assert.equal(normalizeRepo(' s3:host/nas// '), 's3:host/nas');
  assert.equal(normalizeRepo('/'), '/');
  assert.ok(pathCovers('/srv/media/', '/srv/media'));
  assert.ok(pathCovers('/srv//./media', '/srv/media/films'));
  assert.ok(pathCovers('/', '/srv/media'));
  assert.ok(!pathCovers('/srv/med', '/srv/media'));
  assert.ok(!pathCovers('/srv/media/films', '/srv/media'));
  assert.ok(!pathCovers('/srv/x/../media', '/srv/media'));
  assert.ok(!pathCovers('srv', '/srv'));
  assert.ok(!pathCovers('', '/srv'));
});

test('a job covers a share by its ID, or else by a folder at or above it', () => {
  assert.ok(jobCoversShare(restic('a', { shareId: 's2' }), media));
  // An ID decides alone, whatever the paths say.
  assert.ok(!jobCoversShare(restic('a', { shareId: 's1', paths: ['/srv/media'] }), media));
  assert.ok(!jobCoversShare(restic('a', { shareId: 's2' }), { path: '/srv/media' }));
  assert.ok(jobCoversShare(restic('a', { paths: ['/srv/docs', '/srv'] }), media));
  assert.ok(jobCoversShare(watch('w', { paths: ['/srv/media'] }), media));
  assert.ok(!jobCoversShare(watch('w', { shareId: 's2' }), media));
  assert.ok(!jobCoversShare(watch('w', {}), media));
  assert.ok(!jobCoversShare({ id: 'm', kind: 'mirror.rclone', enabled: true, spec: { paths: ['/srv'] } }, media));
  assert.ok(!jobCoversShare(restic('a', null), media));
  const jobs = [watch('w', { paths: ['/srv'] }), restic('off', { shareId: 's2' }, { enabled: false }), restic('on', { shareId: 's2' })];
  assert.deepEqual(coveringJobs(jobs, media).map((j) => j.id), ['on', 'off', 'w']);
});

test('the job shown is the one that failed, and a restore comes from the newest that worked', () => {
  const run = (status, finishedAt) => ({ lastRun: { status, finishedAt } });
  const jobs = [
    restic('old', { shareId: 's2' }, run('ok', '2026-12-10T02:00:00Z')),
    restic('new', { shareId: 's2' }, run('ok', '2026-12-13T02:00:00Z')),
    restic('bad', { shareId: 's2' }, run('failed', '2026-12-14T02:00:00Z')),
  ];
  assert.equal(jobToShow(jobs, media).id, 'bad');
  assert.equal(jobToShow(jobs.slice(0, 1), media).id, 'old');
  assert.equal(jobToShow(jobs, { id: 's1', path: '/srv/documents' }), undefined);
  assert.equal(jobToRestoreFrom(jobs, media).id, 'new');
  assert.equal(jobToRestoreFrom([watch('w', { tool: 'borg', paths: ['/srv'] })], media), undefined);
});

test('checking shares runs each check of their repositories once, or adds the one missing', () => {
  const docs = { id: 's1', path: '/srv/documents' };
  const jobs = [
    restic('a', { shareId: 's2', repo: 's3:h/nas/' }),
    restic('b', { shareId: 's1', repo: 's3:h/nas' }),
    verify('v1', 's3:h/nas'),
    verify('v2', '/mnt/elsewhere'),
  ];
  assert.deepEqual(checkAction(jobs, [media, docs]), { kind: 'run', jobs: [jobs[2]] });
  // No check of that repository: the address as the backup job has it.
  assert.deepEqual(checkAction(jobs.slice(0, 2), [media, docs]), { kind: 'add', repo: 's3:h/nas/' });
  // The only one is paused.
  const paused = verify('v', 's3:h/nas', { enabled: false });
  assert.deepEqual(checkAction([jobs[0], paused], [media]), { kind: 'show', job: paused });
  // A watched restic repository can be checked, another tool's cannot.
  assert.deepEqual(checkAction([watch('w', { tool: 'restic', repo: '/r', paths: ['/srv'] })], [media]), { kind: 'add', repo: '/r' });
  assert.equal(checkAction([watch('w', { tool: 'borg', repo: '/r', paths: ['/srv'] }), verify('v', '/r')], [media]), null);
});

test('a new backup goes where all the others go, when that is one place', () => {
  assert.equal(onlyRepo([]), '');
  assert.equal(onlyRepo([restic('a', { repo: '/r/' }), restic('b', { repo: '/r' }), verify('v', '/other')]), '/r/');
  assert.equal(onlyRepo([restic('a', { repo: '/r' }), restic('b', { repo: '/q' })]), '');
});

test('the page pill is good only when the shares and the jobs both are', () => {
  const job = (status, enabled = true) => ({ enabled, lastRun: status ? { status } : null });
  const good = [job('ok')];
  const bad = [job('failed')];
  const safe = { name: 'a', status: 'protected', backedUp: true };
  const open = (n) => Array.from({ length: n }, (_, i) => ({ name: `o${i}`, status: 'at_risk', backedUp: false }));
  const pill = (jobs, shares) => protectionPill(jobs, shareGroups(shares));
  assert.deepEqual(pill(good, [safe, ...open(9)]), { text: '9 shares not backed up', tone: 'hold' });
  assert.deepEqual(pill(good, open(1)), { text: '1 share not backed up', tone: 'hold' });
  // The shares give the words, the worse of the two the tone.
  assert.deepEqual(pill(bad, open(2)), { text: '2 shares not backed up', tone: 'broken' });
  assert.deepEqual(pill(bad, [safe]), { text: '1 failed', tone: 'broken' });
  assert.deepEqual(pill(good, [safe]), { text: '1 share backed up', tone: 'on' });
  assert.equal(pill([job(null)], [safe]), null);
  assert.deepEqual(pill(good, [{ name: 'x', status: 'not_needed' }]), { text: 'All jobs successful', tone: 'on' });
  // Never green while a group needs something.
  for (const s of [
    { status: 'at_risk', backedUp: false, lastBackupStatus: 'failed' },
    { status: 'at_risk', backedUp: true },
    { status: 'warning', backedUp: true },
    { status: 'warning', backedUp: true, lastVerifiedAt: '2026-12-01T00:00:00Z' },
  ]) assert.notEqual(pill(good, [safe, { name: 's', ...s }]).tone, 'on');
  // Not read yet: the jobs' words. Not readable: no all-clear.
  assert.deepEqual(protectionPill(good, null), { text: 'All jobs successful', tone: 'on' });
  assert.equal(protectionPill(good, null, true), null);
  assert.deepEqual(protectionPill(bad, null, true), { text: '1 failed', tone: 'broken' });
});
