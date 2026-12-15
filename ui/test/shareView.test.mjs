import test from 'node:test';
import assert from 'node:assert/strict';

import {
  accessPill,
  advancedSummary,
  applyModeChoice,
  modeChoice,
  modeWords,
  namedPeopleLine,
  nfsSummary,
  peopleAccess,
  recycleSummary,
  setPersonAccess,
  shareExtras,
  timeMachineSummary,
} from '../src/lib/shares.ts';
import { shareConnectAddresses, splitAddresses } from '../src/lib/shareConnect.ts';

test('who can use a share reads as a plain pill', () => {
  assert.equal(accessPill('public'), 'Everyone');
  assert.equal(accessPill('readonly'), 'Everyone reads');
  assert.equal(accessPill('secure'), 'Named people write');
  assert.equal(accessPill('private'), 'Named people');
  assert.equal(accessPill('odd'), 'odd');
});

test('the access list shows every share user and keeps names typed by hand', () => {
  assert.deepEqual(peopleAccess('bob:ro, @family:rw', ['alice', 'bob']), [
    { name: 'alice', perm: '' },
    { name: 'bob', perm: 'ro' },
    { name: '@family', perm: 'rw' },
  ]);
});

test('setting one person leaves the others as written', () => {
  assert.equal(setPersonAccess('alice:rw, bob:ro', 'bob', 'rw'), 'alice:rw, bob:rw');
  assert.equal(setPersonAccess('alice:rw', 'bob', 'ro'), 'alice:rw, bob:ro');
  assert.equal(setPersonAccess('alice:rw, bob:ro', 'alice', ''), 'bob:ro');
  assert.equal(setPersonAccess('', 'alice', ''), '');
});

test('named people and extras read as short words', () => {
  assert.equal(namedPeopleLine({ alice: 'rw', bob: 'ro' }), 'alice can change, bob can read');
  assert.equal(namedPeopleLine(undefined), '');
  const smb = { enabled: true, recycleBin: true, recycleRetentionDays: 30, timeMachine: false, windowsAcls: true, previousVersions: false, audit: true };
  assert.deepEqual(shareExtras({ smb }), ['Recycle bin, 30 days', 'Windows ACLs', 'Audit log']);
  assert.deepEqual(shareExtras({ smb: { ...smb, enabled: false } }), []);
});

test('closed sections summarise what is set', () => {
  assert.equal(recycleSummary(true, 30, false), 'On, emptied after 30 days');
  assert.equal(recycleSummary(true, 0, false), 'On, never emptied');
  assert.equal(recycleSummary(true, 30, true), 'Off while used for Time Machine');
  assert.equal(recycleSummary(false, 30, false), 'Off');
  assert.equal(timeMachineSummary(false, 0), 'Off');
  assert.equal(timeMachineSummary(true, 500), 'On, up to 500 GB');
  assert.equal(timeMachineSummary(true, 0), 'On, no size limit');
  assert.equal(nfsSummary(false, []), 'Off');
  assert.equal(nfsSummary(true, [{ host: '192.0.2.0/24', readOnly: true }]), 'On for 192.0.2.0/24 (read only)');
  assert.equal(
    nfsSummary(true, [{ host: 'pc', readOnly: false, anonUid: 99 }], '7'),
    'On for pc (read and write), 2 kept settings',
  );
});

test('advanced summary never hides a kept limit', () => {
  const plain = { smbEnabled: true, browseable: true, windowsAcls: false, previousVersions: false, audit: false, comment: '', quotaGb: null, access: 'public', usersText: '' };
  assert.equal(advancedSummary(plain, []), 'Nothing changed');
  assert.equal(
    advancedSummary(plain, ['Hosts allow: 192.0.2.1', 'Refused users: eve']),
    'Limits kept: Hosts allow, Refused users',
  );
  assert.equal(
    advancedSummary({ ...plain, browseable: false, audit: true, comment: 'x', quotaGb: 0 }, []),
    'Hidden, Audit log, Size limit removed',
  );
  assert.equal(advancedSummary({ ...plain, smbEnabled: false, audit: true }, []), 'SMB off');
  assert.equal(advancedSummary({ ...plain, access: 'private', usersText: 'alice:full' }, []), 'Hand-written access');
  assert.equal(advancedSummary({ ...plain, noBackup: true }, []), 'No backup needed');
});

test('folder modes map to plain choices and keep their special digit', () => {
  assert.equal(modeChoice('2775'), '775');
  assert.equal(modeChoice('0755'), '755');
  assert.equal(modeChoice('700'), '700');
  assert.equal(modeChoice('2751'), '');
  assert.equal(modeChoice('rwx'), '');
  assert.equal(applyModeChoice('2775', '700'), '2700');
  assert.equal(applyModeChoice('755', '775'), '0775');
  assert.equal(modeWords('2775'), 'Group can write');
  assert.equal(modeWords('0750'), 'Group can read');
  assert.equal(modeWords('2751'), 'Custom (2751)');
});

test('the address for the reader comes first', () => {
  const both = shareConnectAddresses({ name: 'media', path: '/srv/media', smb: { enabled: true }, nfs: { enabled: true } }, 'nas');
  const win = splitAddresses(both, 'Mozilla/5.0 (Windows NT 10.0; Win64; x64)');
  assert.equal(win.main?.id, 'windows');
  assert.deepEqual(win.others.map((a) => a.id), ['smb', 'nfs']);
  const mac = splitAddresses(both, 'Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0)');
  assert.equal(mac.main?.id, 'smb');
  assert.deepEqual(mac.others.map((a) => a.id), ['windows', 'nfs']);
  const nfs = shareConnectAddresses({ name: 'x', path: '/srv/x', smb: { enabled: false }, nfs: { enabled: true } }, 'nas');
  assert.equal(splitAddresses(nfs, 'Windows').main?.id, 'nfs');
  assert.deepEqual(splitAddresses([], 'Windows'), { main: null, others: [] });
});
