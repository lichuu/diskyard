import test from 'node:test';
import assert from 'node:assert/strict';

import {
  buildCreateFolderRequest,
  buildDraftShare,
  buildImportRequest,
  buildSetFolderPermsRequest,
  defaultNewFolderPath,
  formatImportConfirmation,
  formatImportResultNotices,
  formatUnraidResultNotices,
  newFilesOwner,
  peopleAccess,
  hasShareRestrictions,
  isShareImportable,
  shareToEditorState,
  summarizeFolderPermsReport,
  summarizePreservedShareSettings,
} from '../src/lib/shares.ts';

test('editing a share preserves all SMB restrictions, advanced options, and NFS settings', () => {
  const existing = {
    id: 'sh-restricted',
    name: 'finance',
    path: '/srv/finance',
    comment: 'Original',
    revision: 7,
    updatedAt: '2026-12-12T10:00:00Z',
    smb: {
      enabled: true,
      browseable: true,
      access: 'private',
      users: { alice: 'rw', bob: 'ro' },
      forceUser: 'alice',
      forceGroup: 'finance',
      createMask: '0660',
      directoryMask: '0770',
      forceCreateMode: '0640',
      forceDirectoryMode: '0750',
      invalidUsers: ['mallory', '@guests'],
      hostsAllow: ['10.0.0.0/24', '192.168.1.10'],
      hostsDeny: ['0.0.0.0/0'],
      vetoFiles: ['.DS_Store', 'Thumbs.db'],
      showDotFiles: true,
      extra: { 'smb encrypt': 'required', 'ea support': 'yes' },
      recycleBin: true,
      recycleRetentionDays: 14,
      timeMachine: false,
      timeMachineMaxGb: 0,
      windowsAcls: true,
      audit: true,
      previousVersions: true,
      previousVersionsBackend: 'zfs',
    },
    nfs: {
      enabled: true,
      fsid: 42,
      clients: [
        { host: '10.0.0.0/24', readOnly: false, squash: 'root', async: false, anonUid: 1000, anonGid: 100 },
        { host: '10.0.1.5', readOnly: true, squash: 'all', async: true, anonUid: 65534, anonGid: 65534 },
      ],
    },
  };

  const editor = shareToEditorState(existing);
  editor.comment = 'Updated description';
  const next = buildDraftShare(editor, existing);

  assert.equal(next.comment, 'Updated description');
  assert.equal(next.id, 'sh-restricted');
  assert.equal(next.revision, 7);
  assert.deepEqual(next.smb.invalidUsers, ['mallory', '@guests']);
  assert.deepEqual(next.smb.hostsAllow, ['10.0.0.0/24', '192.168.1.10']);
  assert.deepEqual(next.smb.hostsDeny, ['0.0.0.0/0']);
  assert.deepEqual(next.smb.vetoFiles, ['.DS_Store', 'Thumbs.db']);
  assert.equal(next.smb.forceUser, 'alice');
  assert.equal(next.smb.forceGroup, 'finance');
  assert.equal(next.smb.createMask, '0660');
  assert.equal(next.smb.directoryMask, '0770');
  assert.equal(next.smb.forceCreateMode, '0640');
  assert.equal(next.smb.forceDirectoryMode, '0750');
  assert.equal(next.smb.showDotFiles, true);
  assert.deepEqual(next.smb.extra, { 'smb encrypt': 'required', 'ea support': 'yes' });
  assert.equal(next.smb.previousVersions, true);
  assert.equal(next.smb.previousVersionsBackend, 'zfs');
  assert.equal(next.nfs.fsid, 42);
  assert.deepEqual(next.nfs.clients, existing.nfs.clients);

  // Mutating the output does not mutate the original base snapshot
  next.smb.invalidUsers?.push('eve');
  assert.deepEqual(existing.smb.invalidUsers, ['mallory', '@guests']);

  assert.equal(hasShareRestrictions(existing), true);
  const summary = summarizePreservedShareSettings(existing);
  assert.ok(summary.some((s) => s.includes('Refused users: mallory, @guests')));
  assert.ok(summary.some((s) => s.includes('Hosts allow: 10.0.0.0/24, 192.168.1.10')));
  assert.ok(summary.some((s) => s.includes('Hosts deny: 0.0.0.0/0')));
  assert.ok(summary.some((s) => s.includes('Blocked files: .DS_Store, Thumbs.db')));
  assert.ok(summary.some((s) => s.includes('NFS fsid: 42')));
});

const plainShare = (smb) => ({
  id: 'sh-plain', name: 'backups', path: '/srv/backups', comment: '', revision: 1,
  smb: { enabled: true, browseable: true, access: 'private', recycleBin: false, timeMachine: false, windowsAcls: false, audit: false, ...smb },
  nfs: { enabled: false },
});

test('a read-only share sends no users map, even when it had one', () => {
  const share = plainShare({ users: { alice: 'rw' } });
  const draft = { ...shareToEditorState(share), access: 'readonly' };
  assert.equal(draft.usersText, 'alice:rw');
  assert.equal(buildDraftShare(draft, share).smb.users, undefined);
});

test('Time Machine turns off the recycle bin and previous versions', () => {
  const share = plainShare({ users: { alice: 'rw' }, recycleBin: true, recycleRetentionDays: 30, previousVersions: true });
  const { smb } = buildDraftShare({ ...shareToEditorState(share), timeMachine: true }, share);
  assert.equal(smb.timeMachine, true);
  assert.equal(smb.recycleBin, false);
  assert.equal(smb.recycleRetentionDays, 0);
  assert.equal(smb.previousVersions, false);
});

test('import helpers filter unsupported shares, show warnings/restrictions before confirmation, and acknowledge restricted shares', () => {
  const cleanShare = {
    source: '/etc/samba/smb.conf',
    share: {
      name: 'media',
      path: '/srv/media',
      smb: { enabled: true, browseable: true, access: 'public', recycleBin: false, timeMachine: false, windowsAcls: false, audit: false },
      nfs: { enabled: false },
    },
    warnings: ['create mask normalized to 0664'],
    removeFrom: ['/etc/samba/smb.conf'],
  };
  const restrictedShare = {
    source: '/etc/samba/smb.conf',
    share: {
      name: 'legacy',
      path: '/srv/legacy',
      smb: { enabled: true, browseable: true, access: 'private', users: { alice: 'rw' }, recycleBin: false, timeMachine: false, windowsAcls: false, audit: false },
      nfs: { enabled: false },
    },
    restrictions: ['valid users included @staff group, which diskyard cannot enforce'],
    warnings: ['dropped unknown vfs object'],
    removeFrom: ['/etc/samba/smb.conf', '/etc/exports'],
  };
  const unsupportedShare = {
    source: '/etc/exports',
    share: {
      name: 'broken',
      path: '/srv/broken',
      smb: { enabled: false, browseable: false, access: 'public', recycleBin: false, timeMachine: false, windowsAcls: false, audit: false },
      nfs: { enabled: false },
    },
    unsupported: 'uses Kerberos sec=krb5p which diskyard does not manage',
  };

  assert.equal(isShareImportable(cleanShare), true);
  assert.equal(isShareImportable(restrictedShare), true);
  assert.equal(isShareImportable(unsupportedShare), false);

  const req = buildImportRequest([cleanShare, restrictedShare, unsupportedShare]);
  assert.deepEqual(req, {
    names: ['media', 'legacy'],
    acknowledge: ['legacy'],
  });

  const cleanReq = buildImportRequest([cleanShare]);
  assert.deepEqual(cleanReq, { names: ['media'] });

  const confirm = formatImportConfirmation([cleanShare, restrictedShare, unsupportedShare]);
  assert.equal(confirm.danger, true);
  assert.equal(confirm.confirmLabel, 'Acknowledge & Import');
  assert.match(confirm.message, /Access limits diskyard CANNOT enforce/);
  assert.match(confirm.message, /legacy: valid users included @staff/);
  assert.match(confirm.message, /Import warnings: media: create mask normalized/);
  assert.match(confirm.message, /\/etc\/samba\/smb\.conf, \/etc\/exports/);

  const notices = formatImportResultNotices({
    imported: ['media', 'legacy'],
    warnings: ['legacy (acknowledged): valid users included @staff'],
    skipped: ['broken: uses Kerberos sec=krb5p'],
    removeFrom: ['/etc/samba/smb.conf', '/etc/samba/smb.conf', '/etc/exports'],
  });
  assert.equal(notices.message, 'Imported: media, legacy');
  assert.equal(notices.warnings.length, 3);
  assert.match(notices.warnings[1], /^Skipped: broken:/);
  assert.match(notices.warnings[2], /\/etc\/samba\/smb\.conf, \/etc\/exports$/);
});

test('Unraid import notices report the users created and those needing a password', () => {
  const notices = formatUnraidResultNotices({
    imported: ['films', 'papers'],
    warnings: ['papers: Unraid kept new files on fast storage first'],
    skipped: ['archive: its folder does not exist yet'],
    created: ['ann', 'sam'],
    needsPassword: ['kim'],
  });
  assert.equal(notices.message, 'Imported: films, papers');
  assert.equal(notices.warnings.length, 4);
  assert.match(notices.warnings[1], /^Skipped: archive:/);
  assert.match(notices.warnings[2], /^Created users: ann, sam$/);
  assert.match(notices.warnings[3], /^Needs a password: kim — set one with: diskyard user add NAME$/);
});

test('folder helpers use configured roots, avoid false owner/group updates, and respect aclSupport', () => {
  assert.equal(defaultNewFolderPath(['/mnt/tank/', '/srv']), '/mnt/tank/new-share');
  assert.equal(defaultNewFolderPath([]), '/srv/new-share');

  assert.deepEqual(
    buildCreateFolderRequest({ path: ' /mnt/tank/photos ', owner: '', group: ' users ', mode: ' 2775 ' }),
    { path: '/mnt/tank/photos', group: 'users', mode: '2775' },
  );

  const initialWithAcl = {
    path: '/mnt/tank/photos',
    owner: 'root',
    group: 'users',
    mode: '2775',
    setGid: true,
    mask: 'rwx',
    acl: [{ kind: 'user', name: 'alice', perm: 'rwx' }],
    defaultAcl: [{ kind: 'group', name: 'users', perm: 'r-x' }],
    aclSupport: true,
  };
  const editedRecursive = {
    ...initialWithAcl,
    mode: '2770',
    acl: [{ kind: 'user', name: 'alice', perm: 'r-x' }],
  };
  const req = buildSetFolderPermsRequest(initialWithAcl, editedRecursive, {
    recursive: true,
    includeHardLinks: true,
    dryRun: true,
  });
  // Unchanged root owner and users group are omitted so recursive safety check allows mode/ACL update
  assert.equal('owner' in req, false);
  assert.equal('group' in req, false);
  assert.equal(req.mode, '2770');
  assert.equal(req.mask, 'rwx');
  assert.deepEqual(req.acl, [{ kind: 'user', name: 'alice', perm: 'r-x' }]);
  assert.deepEqual(req.defaultAcl, [{ kind: 'group', name: 'users', perm: 'r-x' }]);
  assert.equal(req.recursive, true);
  assert.equal(req.includeHardLinks, true);
  assert.equal(req.dryRun, true);

  // Emptied lists are sent as such; lists that were empty all along are left out,
  // so that a recursive change of the mode keeps the rights in the subfolders.
  const opts = { recursive: true, includeHardLinks: false, dryRun: false };
  const emptied = buildSetFolderPermsRequest(initialWithAcl, { ...initialWithAcl, acl: [], defaultAcl: [] }, opts);
  assert.deepEqual([emptied.acl, emptied.defaultAcl], [[], []]);
  const plain = { ...initialWithAcl, acl: [], defaultAcl: [], mask: '' };
  const modeOnly = buildSetFolderPermsRequest(plain, { ...plain, mode: '0750' }, opts);
  assert.deepEqual(modeOnly, { path: '/mnt/tank/photos', mode: '0750', recursive: true });

  const initialNoAcl = {
    ...initialWithAcl,
    acl: [],
    defaultAcl: [],
    mask: '',
    aclSupport: false,
  };
  const editedNoAcl = {
    ...initialNoAcl,
    owner: 'alice',
    mode: '0755',
  };
  const reqNoAcl = buildSetFolderPermsRequest(initialNoAcl, editedNoAcl, {
    recursive: false,
    includeHardLinks: true,
    dryRun: false,
  });
  assert.equal(reqNoAcl.owner, 'alice');
  assert.equal('acl' in reqNoAcl, false);
  assert.equal('defaultAcl' in reqNoAcl, false);
  assert.equal('mask' in reqNoAcl, false);
  assert.equal('includeHardLinks' in reqNoAcl, false);
  assert.equal('dryRun' in reqNoAcl, false);

  const summary = summarizeFolderPermsReport({
    path: '/mnt/tank/photos',
    dryRun: true,
    folders: 4,
    files: 12,
    changedFolders: 2,
    changedFiles: 5,
    skipped: 1,
    hardLinks: 2,
    failed: 0,
    changes: [],
    skippedPaths: [],
    failures: [],
  });
  assert.equal(
    summary,
    'Preview /mnt/tank/photos: 2/4 folder(s), 5/12 file(s) changed; 1 skipped; 2 hard link(s) left alone',
  );
});

test('a share marked as needing no backup keeps the mark through an edit and can drop it', () => {
  const existing = {
    id: 'sh-scratch', name: 'scratch', path: '/srv/scratch', comment: '', revision: 3, noBackup: true,
    smb: { enabled: true, browseable: true, access: 'public', recycleBin: false, timeMachine: false, windowsAcls: false, audit: false },
    nfs: { enabled: false },
  };
  const editor = shareToEditorState(existing);
  assert.equal(editor.noBackup, true);
  editor.comment = 'temp files';
  assert.equal(buildDraftShare(editor, existing).noBackup, true);
  // Editor state without the field (an older caller) keeps the saved mark.
  const { noBackup: _drop, ...older } = editor;
  assert.equal(buildDraftShare(older, existing).noBackup, true);
  assert.equal(buildDraftShare({ ...editor, noBackup: false }, existing).noBackup, false);
});

test('an Unraid import says who new files belong to and which account it created', () => {
  const own = { uid: 99, gid: 100, user: 'unraid-nobody', userExists: false, group: 'users', fileMode: '0666', directoryMode: '0777' };
  assert.equal(newFilesOwner(own, false), 'Connecting user');
  assert.equal(newFilesOwner(own, true), 'unraid-nobody:users (99:100), files 0666, folders 0777');
  const notices = formatUnraidResultNotices({ imported: ['films'], createdOwner: 'unraid-nobody' });
  assert.deepEqual(notices.warnings, ['Created account: unraid-nobody (user ID 99)']);
});

test('turning a protocol off and back on preserves its access rules', () => {
  const share = {
    name: 'accounts', path: '/srv/accounts',
    smb: { enabled: true, access: 'private', users: { alice: 'ro', bob: 'rw' } },
    nfs: { enabled: true, clients: [{ host: '192.0.2.5', readOnly: true, squash: 'all', anonUid: 65534, anonGid: 65534 }] },
  };
  for (const field of ['smbEnabled', 'nfsEnabled']) {
    const draft = shareToEditorState(share);
    draft[field] = false;
    const disabled = buildDraftShare(draft, share);
    assert.equal(disabled.smb.enabled, field !== 'smbEnabled');
    assert.equal(disabled.nfs.enabled, field !== 'nfsEnabled');
    const reopen = shareToEditorState(JSON.parse(JSON.stringify(disabled)));
    reopen[field] = true;
    const saved = buildDraftShare(reopen, disabled);
    assert.deepEqual(saved.smb.users, share.smb.users);
    assert.deepEqual(saved.nfs.clients, share.nfs.clients);
  }
});

test('a description edit leaves the exact NFS folder name intact', () => {
  const share = {
    name: 'archive', path: '/srv/archive ',
    smb: { enabled: false },
    nfs: { enabled: true, clients: [{ host: '192.0.2.5', readOnly: true, squash: 'root' }] },
  };
  const draft = shareToEditorState(share);
  draft.comment = 'Archive';
  assert.equal(buildDraftShare(draft, share).path, share.path);
});

test('account names that are also object properties retain explicit access only', () => {
  const users = { ['__proto__']: 'ro', constructor: 'rw' };
  const share = {
    name: 'accounts', path: '/srv/accounts',
    smb: { enabled: true, access: 'private', users },
    nfs: { enabled: false },
  };
  assert.deepEqual(buildDraftShare(shareToEditorState(share), share).smb.users, users);
  assert.deepEqual(peopleAccess('', Object.keys(users)), [
    { name: '__proto__', perm: '' }, { name: 'constructor', perm: '' },
  ]);
});
