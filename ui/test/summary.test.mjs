// The one-line summaries of who can reach a share.
import test from 'node:test';
import assert from 'node:assert/strict';
import { list, nfsSummary, smbSummary } from '../src/lib/summary.ts';

const smb = (over) => ({ enabled: true, browseable: true, access: 'private', users: {}, forceUser: '', forceGroup: '', createMask: '', directoryMask: '', recycleBin: false, ...over });
const client = (host, readOnly = false) => ({ host, readOnly, squash: 'root', anonUid: null, anonGid: null, async: false });

test('list', () => {
  assert.equal(list([]), '');
  assert.equal(list(['ana']), 'ana');
  assert.equal(list(['ana', 'ben']), 'ana and ben');
  assert.equal(list(['ana', 'ben', 'cy']), 'ana, ben and cy');
  assert.equal(list(['ana', 'ben', 'cy', 'di', 'ed']), 'ana, ben and 3 more');
});

test('smb: off, public, secure', () => {
  assert.deepEqual(smbSummary(smb({ enabled: false })), { on: false, main: 'Off', detail: '' });
  assert.deepEqual(smbSummary(smb({ access: 'public' })), { on: true, main: 'Everyone reads and writes', detail: 'No sign-in needed' });
  assert.equal(smbSummary(smb({ access: 'public', browseable: false })).detail, 'Hidden from network browsing');
  assert.equal(smbSummary(smb({ access: 'secure' })).detail, 'Nobody can write');
  assert.equal(smbSummary(smb({ access: 'secure', users: { zoe: 'rw' }, browseable: false })).detail, 'zoe can write. Hidden from network browsing');
});

test('smb: private names people in order', () => {
  const s = smbSummary(smb({ users: { zoe: 'rw', ana: 'ro', ben: 'rw' } }));
  assert.equal(s.main, 'Only ana, ben and zoe');
  assert.equal(s.detail, 'ben and zoe can write, ana can read');
});

test('smb: private with nobody chosen says so', () => {
  const s = smbSummary(smb({}));
  assert.equal(s.main, 'Nobody yet');
  assert.equal(s.detail, 'No users chosen');
});

test('nfs', () => {
  assert.deepEqual(nfsSummary({ enabled: false, clients: [], fsid: 0 }), { on: false, main: 'Off', detail: '' });
  assert.deepEqual(nfsSummary({ enabled: true, clients: [client('*')], fsid: 0 }), { on: true, main: 'any host', detail: 'Read and write' });
  assert.equal(nfsSummary({ enabled: true, clients: [client('192.0.2.5', true)], fsid: 0 }).detail, 'Read-only');
  assert.equal(nfsSummary({ enabled: true, clients: [client('a', true), client('b'), client('c')], fsid: 0 }).detail, '1 read-only, 2 read and write');
  assert.deepEqual(nfsSummary({ enabled: true, clients: [], fsid: 0 }), { on: true, main: 'No hosts yet', detail: '' });
});
