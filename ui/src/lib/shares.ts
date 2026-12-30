import type { components } from './api.gen';

export type Share = components['schemas']['Share'];
export type SMBConfig = components['schemas']['SMBConfig'];
export type NFSConfig = components['schemas']['NFSConfig'];
export type NFSClient = components['schemas']['NFSClient'];
export type ShareUser = components['schemas']['ShareUser'];
export type FolderEntry = components['schemas']['FolderEntry'];
export type FolderPerms = components['schemas']['FolderPerms'];
export type ACLEntry = components['schemas']['ACLEntry'];
export type SetFolderPermsRequest = components['schemas']['SetFolderPermsRequest'];
export type FolderPermsReport = components['schemas']['FolderPermsReport'];
export type CreateFolderRequest = components['schemas']['CreateFolderRequest'];
export type ImportableShare = components['schemas']['ImportableShare'];
export type ImportSharesRequest = components['schemas']['ImportSharesRequest'];
export type ImportSharesResult = components['schemas']['ImportSharesResult'];
export type UnraidUser = components['schemas']['UnraidUser'];
export type UnraidOwnership = components['schemas']['UnraidOwnership'];
export type ImportUnraidResult = components['schemas']['ImportUnraidResult'];
export type PermissionWarning = components['schemas']['PermissionWarning'];
export type ShareHistoryEntry = components['schemas']['ShareHistoryEntry'];

export interface ShareEditorState {
  id: string;
  revision: number;
  name: string;
  path: string;
  comment: string;
  quotaGb?: number;
  smbEnabled: boolean;
  browseable: boolean;
  access: string;
  usersText: string;
  recycleBin: boolean;
  recycleRetentionDays: number;
  timeMachine: boolean;
  timeMachineMaxGb: number;
  windowsAcls: boolean;
  audit: boolean;
  previousVersions: boolean;
  nfsEnabled: boolean;
  nfsClients: NFSClient[];
  noBackup?: boolean;
}

export function isShareAccessUserScoped(access: string): boolean {
  return access !== 'public' && access !== 'readonly';
}

export function parseUsersText(text: string): Record<string, string> {
  const out: Record<string, string> = Object.create(null);
  for (const pair of text
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)) {
    const [u, perm = 'rw'] = pair.split(':').map((s) => s.trim());
    if (u) out[u] = perm || 'rw';
  }
  return { ...out };
}

export function shareToEditorState(sh: Share): ShareEditorState {
  return {
    id: sh.id ?? '',
    revision: sh.revision ?? 0,
    name: sh.name,
    path: sh.path,
    comment: sh.comment || '',
    quotaGb: undefined,
    smbEnabled: sh.smb.enabled,
    browseable: sh.smb.browseable,
    access: sh.smb.access || 'public',
    usersText: Object.entries(sh.smb.users ?? {})
      .map(([u, p]) => `${u}:${p}`)
      .join(', '),
    recycleBin: sh.smb.recycleBin,
    recycleRetentionDays: sh.smb.recycleRetentionDays ?? 0,
    timeMachine: sh.smb.timeMachine,
    timeMachineMaxGb: sh.smb.timeMachineMaxGb ?? 0,
    windowsAcls: sh.smb.windowsAcls,
    audit: sh.smb.audit,
    previousVersions: Boolean(sh.smb.previousVersions),
    nfsEnabled: sh.nfs.enabled,
    nfsClients: (sh.nfs.clients ?? []).map((c) => ({ ...c })),
    noBackup: Boolean(sh.noBackup),
  };
}

function cloneStringList(list: readonly string[] | null | undefined): string[] | undefined {
  if (!list || list.length === 0) return undefined;
  return [...list];
}

/**
 * Build a Share payload from editor state while preserving ALL untouched and
 * unsupported SMB/NFS fields (including access restrictions such as
 * invalidUsers, hostsAllow, hostsDeny, vetoFiles, forceUser, forceGroup,
 * masks/modes, showDotFiles, extra, nfs.fsid, and per-client anonUid/anonGid).
 */
export function buildDraftShare(draft: ShareEditorState, base?: Share | null): Share {
  let parsedUsers: Record<string, string> | undefined;
  if (isShareAccessUserScoped(draft.access)) {
    parsedUsers = parseUsersText(draft.usersText);
  }

  const baseSmb = base?.smb;
  const baseNfs = base?.nfs;
  const recycleEnabled = draft.recycleBin && !draft.timeMachine;
  const previousVersions = Boolean(draft.previousVersions) && !draft.timeMachine;

  const smb: SMBConfig = {
    ...(baseSmb ? { ...baseSmb } : {}),
    enabled: draft.smbEnabled,
    browseable: draft.browseable,
    access: draft.access,
    users: parsedUsers,
    forceUser: baseSmb?.forceUser,
    forceGroup: baseSmb?.forceGroup,
    createMask: baseSmb?.createMask,
    directoryMask: baseSmb?.directoryMask,
    forceCreateMode: baseSmb?.forceCreateMode,
    forceDirectoryMode: baseSmb?.forceDirectoryMode,
    invalidUsers: cloneStringList(baseSmb?.invalidUsers),
    hostsAllow: cloneStringList(baseSmb?.hostsAllow),
    hostsDeny: cloneStringList(baseSmb?.hostsDeny),
    vetoFiles: cloneStringList(baseSmb?.vetoFiles),
    showDotFiles: baseSmb?.showDotFiles,
    extra: baseSmb?.extra ? { ...baseSmb.extra } : undefined,
    recycleBin: recycleEnabled,
    recycleRetentionDays: recycleEnabled ? Number(draft.recycleRetentionDays) : 0,
    timeMachine: draft.timeMachine,
    timeMachineMaxGb: draft.timeMachine ? Number(draft.timeMachineMaxGb) : 0,
    windowsAcls: draft.windowsAcls,
    audit: draft.audit,
    previousVersions,
    previousVersionsBackend: baseSmb?.previousVersionsBackend,
  };

  const nfs: NFSConfig = {
    ...(baseNfs ? { ...baseNfs } : {}),
    enabled: draft.nfsEnabled,
    fsid: baseNfs?.fsid,
    clients: draft.nfsClients.length
      ? draft.nfsClients.map((c) => ({ ...c, host: c.host.trim() }))
      : undefined,
  };

  return {
    ...(base ? { ...base } : {}),
    id: draft.id || base?.id || undefined,
    name: draft.name.trim(),
    path: draft.path,
    comment: draft.comment.trim(),
    revision: draft.revision,
    smb,
    nfs,
    noBackup: draft.noBackup ?? Boolean(base?.noBackup),
  };
}

/**
 * Summarize non-form share settings/restrictions that are preserved when
 * editing a share in the UI.
 */
export function summarizePreservedShareSettings(sh: Share | null | undefined): string[] {
  if (!sh) return [];
  const items: string[] = [];
  const smb = sh.smb;
  if (smb.invalidUsers && smb.invalidUsers.length > 0) {
    items.push(`Refused users: ${smb.invalidUsers.join(', ')}`);
  }
  if (smb.hostsAllow && smb.hostsAllow.length > 0) {
    items.push(`Hosts allow: ${smb.hostsAllow.join(', ')}`);
  }
  if (smb.hostsDeny && smb.hostsDeny.length > 0) {
    items.push(`Hosts deny: ${smb.hostsDeny.join(', ')}`);
  }
  if (smb.vetoFiles && smb.vetoFiles.length > 0) {
    items.push(`Blocked files: ${smb.vetoFiles.join(', ')}`);
  }
  if (smb.forceUser) items.push(`Force user: ${smb.forceUser}`);
  if (smb.forceGroup) items.push(`Force group: ${smb.forceGroup}`);
  if (smb.createMask) items.push(`Create mask: ${smb.createMask}`);
  if (smb.directoryMask) items.push(`Directory mask: ${smb.directoryMask}`);
  if (smb.forceCreateMode) items.push(`Force create mode: ${smb.forceCreateMode}`);
  if (smb.forceDirectoryMode) items.push(`Force directory mode: ${smb.forceDirectoryMode}`);
  if (smb.showDotFiles) items.push('Show dot files');
  const extraKeys = Object.keys(smb.extra ?? {});
  if (extraKeys.length > 0) {
    items.push(`Extra Samba options (${extraKeys.length}): ${extraKeys.join(', ')}`);
  }
  if (sh.nfs.fsid) {
    items.push(`NFS fsid: ${sh.nfs.fsid}`);
  }
  const anonClients = (sh.nfs.clients ?? []).filter(
    (c) => c.anonUid !== undefined || c.anonGid !== undefined,
  );
  if (anonClients.length > 0) {
    items.push(
      `NFS anon IDs on ${anonClients.map((c) => c.host).join(', ')}`,
    );
  }
  return items;
}

export function hasShareRestrictions(sh: Share): boolean {
  return Boolean(
    (sh.smb.invalidUsers && sh.smb.invalidUsers.length > 0) ||
      (sh.smb.hostsAllow && sh.smb.hostsAllow.length > 0) ||
      (sh.smb.hostsDeny && sh.smb.hostsDeny.length > 0) ||
      (sh.smb.vetoFiles && sh.smb.vetoFiles.length > 0),
  );
}

// --- Share Import helpers ---

export function isShareImportable(imp: ImportableShare): boolean {
  return !imp.unsupported;
}

export function buildImportRequest(
  selected: ReadonlyArray<ImportableShare>,
): ImportSharesRequest {
  const names: string[] = [];
  const acknowledge: string[] = [];
  for (const imp of selected) {
    if (!isShareImportable(imp)) continue;
    names.push(imp.share.name);
    if (imp.restrictions && imp.restrictions.length > 0) {
      acknowledge.push(imp.share.name);
    }
  }
  const req: ImportSharesRequest = { names };
  if (acknowledge.length > 0) {
    req.acknowledge = acknowledge;
  }
  return req;
}

export function formatImportConfirmation(selected: ReadonlyArray<ImportableShare>): {
  title: string;
  message: string;
  confirmLabel: string;
  danger: boolean;
} {
  const importable = selected.filter(isShareImportable);
  const single = importable.length === 1 ? importable[0] : null;
  const title = single
    ? `Import share "${single.share.name}"?`
    : `Import ${importable.length} shares?`;

  const lines: string[] = [];
  const restrictions: string[] = [];
  const warnings: string[] = [];
  const removeFrom = new Set<string>();

  for (const imp of importable) {
    for (const r of imp.restrictions ?? []) {
      restrictions.push(`${imp.share.name}: ${r}`);
    }
    for (const w of imp.warnings ?? []) {
      warnings.push(`${imp.share.name}: ${w}`);
    }
    for (const f of imp.removeFrom ?? []) {
      if (f) removeFrom.add(f);
    }
  }

  if (restrictions.length > 0) {
    lines.push(
      `Access limits diskyard CANNOT enforce (confirming acknowledges these will be dropped): ${restrictions.join('; ')}.`,
    );
  }
  if (warnings.length > 0) {
    lines.push(`Import warnings: ${warnings.join('; ')}.`);
  }
  if (removeFrom.size > 0) {
    lines.push(
      `After importing, remove the original definitions from: ${Array.from(removeFrom).join(', ')}.`,
    );
  }
  if (lines.length === 0) {
    lines.push(
      single
        ? `Import "${single.share.name}" (${single.share.path}) from ${single.source} into diskyard?`
        : `Import ${importable.map((i) => i.share.name).join(', ')} into diskyard?`,
    );
  }

  return {
    title,
    message: lines.join(' '),
    confirmLabel: restrictions.length > 0 ? 'Acknowledge & Import' : 'Import',
    danger: restrictions.length > 0,
  };
}

export function formatImportResultNotices(res: ImportSharesResult): {
  message: string;
  warnings: string[];
} {
  const imported = res.imported ?? [];
  const warnings: string[] = [...(res.warnings ?? [])];
  for (const s of res.skipped ?? []) {
    warnings.push(`Skipped: ${s}`);
  }
  const removeFrom = Array.from(new Set((res.removeFrom ?? []).filter(Boolean)));
  if (removeFrom.length > 0) {
    warnings.push(
      `Remove the old hand-written share stanzas from: ${removeFrom.join(', ')}`,
    );
  }
  const message =
    imported.length > 0
      ? `Imported: ${imported.join(', ')}`
      : 'No shares were imported.';
  return { message, warnings };
}

// formatUnraidResultNotices adds the share users an Unraid import created or
// could not create to the hand-written import's notices.
export function formatUnraidResultNotices(res: ImportUnraidResult): {
  message: string;
  warnings: string[];
} {
  const out = formatImportResultNotices(res);
  if (res.createdOwner) {
    out.warnings.push(`Created account: ${res.createdOwner} (user ID 99)`);
  }
  if (res.created && res.created.length > 0) {
    out.warnings.push(`Created users: ${res.created.join(', ')}`);
  }
  if (res.needsPassword && res.needsPassword.length > 0) {
    out.warnings.push(
      `Needs a password: ${res.needsPassword.join(', ')} — set one with: diskyard user add NAME`,
    );
  }
  return out;
}

// newFilesOwner says who new files over SMB belong to after an Unraid
// import: the connecting user, or Unraid's owner, group and modes.
export function newFilesOwner(own: UnraidOwnership | null, keep: boolean): string {
  if (!keep || !own) return 'Connecting user';
  return `${own.user}:${own.group ?? own.gid} (${own.uid}:${own.gid}), files ${own.fileMode}, folders ${own.directoryMode}`;
}

// --- Folder & POSIX ACL helpers ---

export function defaultNewFolderPath(roots: ReadonlyArray<string>): string {
  const first = roots.find((r) => r.trim().length > 0)?.trim().replace(/\/+$/, '');
  return first ? `${first}/new-share` : '/srv/new-share';
}

export function buildCreateFolderRequest(input: {
  path: string;
  owner?: string;
  group?: string;
  mode?: string;
}): CreateFolderRequest {
  const req: CreateFolderRequest = {
    path: input.path.trim(),
  };
  const owner = (input.owner ?? '').trim();
  const group = (input.group ?? '').trim();
  const mode = (input.mode ?? '').trim();
  if (owner) req.owner = owner;
  if (group) req.group = group;
  if (mode) req.mode = mode;
  return req;
}

/**
 * Build a SetFolderPermsRequest without falsely flagging unchanged owner/group
 * (so editing mode/ACLs recursively on a root-owned folder does not trip
 * CheckFolderPermsSafety), and omitting ACL fields on filesystems without
 * POSIX ACL support.
 */
export function buildSetFolderPermsRequest(
  initial: FolderPerms,
  current: FolderPerms,
  opts: { recursive: boolean; includeHardLinks: boolean; dryRun: boolean },
): SetFolderPermsRequest {
  const req: SetFolderPermsRequest = {
    path: initial.path,
    recursive: Boolean(opts.recursive),
  };

  const nextOwner = current.owner.trim();
  if (nextOwner && nextOwner !== initial.owner) {
    req.owner = nextOwner;
  }

  const nextGroup = current.group.trim();
  if (nextGroup && nextGroup !== initial.group) {
    req.group = nextGroup;
  }

  const nextMode = current.mode.trim();
  if (nextMode) {
    req.mode = nextMode;
  }

  if (initial.aclSupport) {
    // An empty list takes every such right away, with recursive also in the
    // subfolders, so it is sent only by someone who emptied it.
    if (current.acl?.length || initial.acl?.length) {
      req.acl = (current.acl ?? []).map((e) => ({
        kind: e.kind,
        name: e.name.trim(),
        perm: e.perm,
      }));
    }
    if (current.defaultAcl?.length || initial.defaultAcl?.length) {
      req.defaultAcl = (current.defaultAcl ?? []).map((e) => ({
        kind: e.kind,
        name: e.name.trim(),
        perm: e.perm,
      }));
    }
    const nextMask = (current.mask ?? '').trim();
    if (nextMask) {
      req.mask = nextMask;
    }
  }

  if (opts.recursive && opts.includeHardLinks) {
    req.includeHardLinks = true;
  }
  if (opts.dryRun) {
    req.dryRun = true;
  }

  return req;
}

export function summarizeFolderPermsReport(rep: FolderPermsReport): string {
  const verb = rep.dryRun ? 'Preview' : 'Updated';
  const parts = [
    `${verb} ${rep.path}: ${rep.changedFolders}/${rep.folders} folder(s), ${rep.changedFiles}/${rep.files} file(s) changed`,
  ];
  if (rep.skipped > 0) parts.push(`${rep.skipped} skipped`);
  if (rep.hardLinks > 0) parts.push(`${rep.hardLinks} hard link(s) left alone`);
  if (rep.failed > 0) parts.push(`${rep.failed} failed`);
  return parts.join('; ');
}

// --- Plain words for the Shares screen ---
export interface AccessChoice {
  value: string;
  label: string;
  pill: string;
}

export const ACCESS_CHOICES: AccessChoice[] = [
  { value: 'public', label: 'Everyone, read and write', pill: 'Everyone' },
  { value: 'readonly', label: 'Everyone, read only', pill: 'Everyone reads' },
  { value: 'secure', label: 'Everyone reads, named people write', pill: 'Named people write' },
  { value: 'private', label: 'Only named people', pill: 'Named people' },
];

export function accessPill(access: string): string {
  return ACCESS_CHOICES.find((c) => c.value === access)?.pill ?? access;
}

export function permWords(perm: string): string {
  if (perm === 'rw') return 'read and write';
  if (perm === 'ro') return 'read';
  return perm;
}

export interface PersonAccess {
  name: string;
  perm: string; // '' (no access), 'ro', 'rw', or something written by hand
}

/**
 * The people shown in the editor's access list: every share user, then any
 * other name already in the access text (a group, or someone not yet added),
 * each with what the text gives them.
 */
export function peopleAccess(usersText: string, userNames: readonly string[]): PersonAccess[] {
  const given = parseUsersText(usersText);
  const out: PersonAccess[] = userNames.map((name) => ({ name, perm: Object.hasOwn(given, name) ? given[name] : '' }));
  for (const [name, perm] of Object.entries(given)) {
    if (!userNames.includes(name)) out.push({ name, perm });
  }
  return out;
}

/** Sets one person's access in the text, keeping everyone else as written. */
export function setPersonAccess(usersText: string, name: string, perm: string): string {
  const pairs = Object.entries(parseUsersText(usersText));
  const idx = pairs.findIndex(([n]) => n === name);
  if (perm === '') {
    if (idx >= 0) pairs.splice(idx, 1);
  } else if (idx >= 0) {
    pairs[idx] = [name, perm];
  } else {
    pairs.push([name, perm]);
  }
  return pairs.map(([n, p]) => `${n}:${p}`).join(', ');
}

/** "alice can change, bob can read" for the names on a share. */
export function namedPeopleLine(users: Record<string, string> | null | undefined): string {
  return Object.entries(users ?? {})
    .map(([n, p]) => `${n} ${p === 'rw' ? 'can change' : p === 'ro' ? 'can read' : `(${p})`}`)
    .join(', ');
}

interface ShareLike {
  smb: {
    enabled: boolean;
    recycleBin?: boolean;
    recycleRetentionDays?: number;
    timeMachine?: boolean;
    windowsAcls?: boolean;
    previousVersions?: boolean;
    audit?: boolean;
  };
}

/** The extras switched on for a share, in plain words. */
export function shareExtras(sh: ShareLike): string[] {
  const out: string[] = [];
  if (!sh.smb.enabled) return out;
  if (sh.smb.recycleBin) out.push(sh.smb.recycleRetentionDays ? `Recycle bin, ${sh.smb.recycleRetentionDays} days` : 'Recycle bin');
  if (sh.smb.timeMachine) out.push('Time Machine');
  if (sh.smb.windowsAcls) out.push('Windows ACLs');
  if (sh.smb.previousVersions) out.push('Previous versions');
  if (sh.smb.audit) out.push('Audit log');
  return out;
}

export function recycleSummary(on: boolean, days: number, timeMachine: boolean): string {
  if (timeMachine) return 'Off while used for Time Machine';
  if (!on) return 'Off';
  return Number(days) > 0 ? `On, emptied after ${days} days` : 'On, never emptied';
}

export function timeMachineSummary(on: boolean, maxGb: number): string {
  if (!on) return 'Off';
  return Number(maxGb) > 0 ? `On, up to ${maxGb} GB` : 'On, no size limit';
}

export interface NfsClientLike {
  host: string;
  readOnly: boolean;
  squash?: string;
  async?: boolean;
  anonUid?: number;
  anonGid?: number;
}

export function nfsSummary(on: boolean, clients: readonly NfsClientLike[], fsid?: string | number): string {
  if (!on) return 'Off';
  const who = clients.map((c) => `${c.host.trim() || '?'} (${c.readOnly ? 'read only' : 'read and write'})`);
  const parts = [who.length ? `On for ${who.join(', ')}` : 'On, no computers allowed yet'];
  const kept = clients.filter((c) => c.anonUid !== undefined || c.anonGid !== undefined).length + (fsid ? 1 : 0);
  if (kept > 0) parts.push(`${kept} kept setting${kept === 1 ? '' : 's'}`);
  return parts.join(', ');
}

export interface AdvancedState {
  smbEnabled: boolean;
  browseable: boolean;
  windowsAcls: boolean;
  previousVersions: boolean;
  audit: boolean;
  comment: string;
  quotaGb: number | null | undefined;
  access: string;
  usersText: string;
  noBackup?: boolean;
}

/**
 * What the closed Advanced section holds that is not the default. Limits
 * kept from the saved share (hosts allow, refused users, ...) are always
 * named, so a restriction is never hidden behind a closed section.
 */
export function advancedSummary(s: AdvancedState, kept: readonly string[]): string {
  const parts: string[] = [];
  if (kept.length > 0) {
    parts.push(`Limits kept: ${kept.map((k) => k.split(':')[0]).join(', ')}`);
  }
  if (!s.smbEnabled) parts.push('SMB off');
  else {
    if (!s.browseable) parts.push('Hidden');
    if (s.windowsAcls) parts.push('Windows ACLs');
    if (s.previousVersions) parts.push('Previous versions');
    if (s.audit) parts.push('Audit log');
  }
  if (s.quotaGb !== null && s.quotaGb !== undefined && String(s.quotaGb) !== '') {
    parts.push(Number(s.quotaGb) === 0 ? 'Size limit removed' : `Size limit ${s.quotaGb} GB`);
  }
  if (s.smbEnabled && isShareAccessUserScoped(s.access)) {
    const known = Object.values(parseUsersText(s.usersText)).filter((p) => p !== 'rw' && p !== 'ro').length;
    if (known > 0) parts.push('Hand-written access');
  }
  if (s.noBackup) parts.push('No backup needed');
  return parts.length ? parts.join(', ') : 'Nothing changed';
}

// --- Folder permissions in plain words ---

export interface ModeChoice {
  value: string; // the last three octal digits
  label: string;
}

export const MODE_CHOICES: ModeChoice[] = [
  { value: '755', label: 'Everyone can read' },
  { value: '775', label: 'Group can write' },
  { value: '700', label: 'Only the owner' },
];

/** The plain choice a mode matches, or '' when it matches none. */
export function modeChoice(mode: string): string {
  const m = (mode || '').trim();
  if (!/^[0-7]{3,4}$/.test(m)) return '';
  const last = m.slice(-3);
  return MODE_CHOICES.some((c) => c.value === last) ? last : '';
}

/** Applies a plain choice, keeping the special first digit (such as 2 for setgid). */
export function applyModeChoice(mode: string, choice: string): string {
  const m = (mode || '').trim();
  const special = /^[0-7]{4}$/.test(m) ? m[0] : '0';
  return `${special}${choice}`;
}

/** A short phrase for a folder's mode in a card. */
export function modeWords(mode: string): string {
  const c = modeChoice(mode);
  if (c) return MODE_CHOICES.find((x) => x.value === c)!.label;
  const m = (mode || '').trim();
  if (!/^[0-7]{3,4}$/.test(m)) return mode;
  const last = m.slice(-3);
  if (last === '777') return 'Everyone can write';
  if (last === '770') return 'Owner and group only';
  if (last === '750') return 'Group can read';
  return `Custom (${m})`;
}
