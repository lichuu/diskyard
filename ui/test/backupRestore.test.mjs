import test from 'node:test';
import assert from 'node:assert/strict';

import {
  backupBreadcrumbs,
  buildRestoreBody,
  cleanPath,
  describeRestore,
  fmtSnapshotTime,
  parentPath,
  snapshotsToShow,
  startFolder,
} from '../src/lib/backupRestore.ts';

const one = { id: 'a1b2c3d4', time: '2026-12-11T02:00:03Z', paths: ['/srv/docs'], tags: ['diskyard-job:j1'] };
const other = { id: 'e5f60718', time: '2026-12-10T02:00:00Z', paths: ['/srv/media'], tags: ['diskyard-job:j2'] };
const multi = { id: 'ffff0000', time: '2026-12-09T02:00:00Z', paths: ['/srv/a', '/srv/b'] };

test('a job lists its own snapshots, others on request or when it has none', () => {
  assert.deepEqual(snapshotsToShow('j1', [one, other], false), { list: [one], others: 1 });
  assert.deepEqual(snapshotsToShow('j1', [one, other], true), { list: [one, other], others: 1 });
  assert.deepEqual(snapshotsToShow('new', [one, other], false), { list: [one, other], others: 2 });
});

test('paths: clean, parent, breadcrumbs and where a snapshot opens', () => {
  assert.equal(cleanPath('/srv//docs/'), '/srv/docs');
  assert.equal(cleanPath(''), '/');
  assert.equal(parentPath('/srv/docs/a.txt'), '/srv/docs');
  assert.equal(parentPath('/srv'), '/');
  assert.equal(parentPath('/'), '/');
  assert.deepEqual(backupBreadcrumbs('/srv/docs'), [
    { label: '/', path: '/' },
    { label: 'srv', path: '/srv' },
    { label: 'docs', path: '/srv/docs' },
  ]);
  assert.deepEqual(backupBreadcrumbs('/'), [{ label: '/', path: '/' }]);
  assert.equal(startFolder(one), '/srv/docs');
  assert.equal(startFolder(multi), '/');
  assert.equal(fmtSnapshotTime('2026-12-11T02:00:03.123Z'), '2026-12-11 02:00');
});

test('restore beside the original by default, nothing else sent', () => {
  const r = buildRestoreBody({ path: '/srv/docs/a.txt', mode: 'new', targetDir: '', confirmed: false }, one);
  assert.deepEqual(r, { ok: true, body: { path: '/srv/docs/a.txt' } });
  assert.match(describeRestore({ path: '/srv/docs/a.txt', mode: 'new', targetDir: '', confirmed: false }, one), /new folder .* in \/srv\/docs \(beside the original\)\. Nothing is overwritten/);
  const elsewhere = buildRestoreBody({ path: '/srv/docs/a.txt', mode: 'new', targetDir: '/srv/restore/', confirmed: false }, one);
  assert.deepEqual(elsewhere, { ok: true, body: { path: '/srv/docs/a.txt', targetDir: '/srv/restore' } });
  assert.equal(buildRestoreBody({ path: '/srv/docs/a.txt', mode: 'new', targetDir: 'srv', confirmed: false }, one).ok, false);
});

test('the whole snapshot of one folder restores that folder; of several needs a folder', () => {
  assert.deepEqual(buildRestoreBody({ path: '', mode: 'new', targetDir: '', confirmed: false }, one), { ok: true, body: {} });
  assert.match(describeRestore({ path: '', mode: 'new', targetDir: '', confirmed: false }, one), /in \/srv \(beside the original\)/);
  const r = buildRestoreBody({ path: '', mode: 'new', targetDir: '', confirmed: false }, multi);
  assert.equal(r.ok, false);
  assert.deepEqual(buildRestoreBody({ path: '', mode: 'new', targetDir: '/srv/x', confirmed: false }, multi), { ok: true, body: { targetDir: '/srv/x' } });
});

test('over the original only when confirmed, and never for several folders at once', () => {
  const unconfirmed = buildRestoreBody({ path: '/srv/docs/a.txt', mode: 'inplace', targetDir: '/ignored', confirmed: false }, one);
  assert.equal(unconfirmed.ok, false);
  assert.match(unconfirmed.error, /confirm/);
  assert.deepEqual(buildRestoreBody({ path: '/srv/docs/a.txt', mode: 'inplace', targetDir: '/ignored', confirmed: true }, one), {
    ok: true,
    body: { path: '/srv/docs/a.txt', inPlace: true, confirmOverwrite: true },
  });
  assert.match(describeRestore({ path: '/srv/docs/a.txt', mode: 'inplace', targetDir: '', confirmed: true }, one), /replaces \/srv\/docs\/a\.txt\. The current version is kept beside it as "a\.txt\.before-restore-…"/);
  assert.equal(buildRestoreBody({ path: '', mode: 'inplace', targetDir: '', confirmed: true }, multi).ok, false);
  assert.deepEqual(buildRestoreBody({ path: '', mode: 'inplace', targetDir: '', confirmed: true }, one), {
    ok: true,
    body: { path: '/srv/docs', inPlace: true, confirmOverwrite: true },
  });
});

test('restore sends the exact folder shown, including a trailing space', () => {
  const choice = { path: '/srv/docs/notes ', mode: 'new', targetDir: '/srv/restore ', confirmed: false };
  assert.match(describeRestore(choice, one), /in \/srv\/restore \./);
  assert.deepEqual(buildRestoreBody(choice, one), { ok: true, body: { path: choice.path, targetDir: choice.targetDir } });
  assert.equal(buildRestoreBody({ ...choice, targetDir: '  ' }, one).ok, false);
});
