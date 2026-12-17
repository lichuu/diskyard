import test from 'node:test';
import assert from 'node:assert/strict';
import {
  jobGroup,
  jobWhat,
  jobsPill,
  lastRunPill,
  newestFirst,
  providerWords,
  scheduleChoice,
  defaultScheduleChoice,
  scheduleFor,
  scheduleWords,
  tookWords,
  triggerWords,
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
  assert.equal(jobWhat('backup.restic', { repo: 's3:b/nas', paths: ['/srv/documents'] }, shares), 'Backs up documents to s3:b/nas');
  assert.equal(jobWhat('backup.restic', { repo: 'r', shareId: 's2' }, shares), 'Backs up media to r');
  assert.equal(jobWhat('backup.restic', { repo: 'r', shareId: 's2', engine: 'rustic' }, shares), 'Backs up media to r with Rustic');
  assert.equal(jobWhat('backup.verify', { repo: 'r', engine: 'rustic' }, shares), 'Checks the backup in r with Rustic');
  assert.equal(jobWhat('backup.restic', { repo: 'r', shareId: 'gone' }, shares), 'Backs up a share that is gone to r');
  assert.equal(jobWhat('backup.restic', { repo: 'r', paths: ['/opt/x'] }, shares), 'Backs up /opt/x to r');
  assert.equal(jobWhat('snap.create', { shareName: 'media', keepCount: 14 }), 'Keeps 14 snapshots of media');
  assert.equal(jobWhat('mirror.rclone', { shareName: 'media', remoteName: 'b2' }), 'Copies media to b2');
  assert.equal(jobWhat('mirror.rclone', { shareName: 'media', remoteName: 'b2', mode: 'sync' }), 'Mirrors media to b2');
  assert.equal(jobWhat('backup.pull.ssh', { sshHost: 'u@h', remotePath: '/data', destPath: '/srv/media' }, shares), 'Pulls u@h:/data into media');
  assert.equal(jobWhat('repl.send', { shareName: 'media', target: 'bk/media', sshHost: 'root@b' }), 'Sends snapshots of media to bk/media on root@b');
  assert.equal(jobWhat('maint.scrub', { kind: 'zfs', pool: 'tank' }), 'Checks tank for damaged data');
  assert.equal(jobWhat('recycle.prune', { shareName: 'media', olderThanDays: 30 }), 'Empties the recycle bin of media after 30 days');
  assert.equal(jobWhat('backup.watch', { repo: 'r', maxAgeHours: 48 }), 'Warns when r is over 48 hours old');
  assert.equal(jobWhat('odd.kind', null), 'odd.kind');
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
