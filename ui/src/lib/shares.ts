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
}

export function isShareAccessUserScoped(access: string): boolean {
  return access !== 'public' && access !== 'readonly';
}

export function parseUsersText(text: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const pair of text
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)) {
    const [u, perm = 'rw'] = pair.split(':').map((s) => s.trim());
    if (u) out[u] = perm || 'rw';
  }
  return out;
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
  if (draft.smbEnabled && isShareAccessUserScoped(draft.access)) {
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
    clients: draft.nfsEnabled
      ? draft.nfsClients.map((c) => ({ ...c, host: c.host.trim() }))
      : undefined,
  };

  return {
    ...(base ? { ...base } : {}),
    id: draft.id || base?.id || undefined,
    name: draft.name.trim(),
    path: draft.path.trim(),
    comment: draft.comment.trim(),
    revision: draft.revision,
    smb,
    nfs,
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
    req.acl = (current.acl ?? []).map((e) => ({
      kind: e.kind,
      name: e.name.trim(),
      perm: e.perm,
    }));
    req.defaultAcl = (current.defaultAcl ?? []).map((e) => ({
      kind: e.kind,
      name: e.name.trim(),
      perm: e.perm,
    }));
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
