<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import { isReadOnlySession, type SessionLike } from '../lib/access';
  import { quotaToApply, shareChangeMessage } from '../lib/helpers';
  import {
    buildCreateFolderRequest,
    buildDraftShare,
    buildImportRequest,
    buildSetFolderPermsRequest,
    defaultNewFolderPath,
    formatImportConfirmation,
    formatImportResultNotices,
    formatUnraidResultNotices,
    hasShareRestrictions,
    isShareAccessUserScoped,
    isShareImportable,
    shareToEditorState,
    summarizeFolderPermsReport,
    summarizePreservedShareSettings,
    type ACLEntry,
    type FolderEntry,
    type FolderPerms,
    type FolderPermsReport,
    type ImportableShare,
    type NFSClient,
    type PermissionWarning,
    type Share,
    type ShareHistoryEntry,
    type ShareUser,
    type UnraidUser,
    ACCESS_CHOICES,
    MODE_CHOICES,
    accessPill,
    advancedSummary,
    applyModeChoice,
    modeChoice,
    modeWords,
    namedPeopleLine,
    nfsSummary,
    peopleAccess,
    permWords,
    recycleSummary,
    setPersonAccess,
    shareExtras,
    timeMachineSummary,
  } from '../lib/shares';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import { clearDirty, confirmDiscard, setDirty, trackDirty } from '../lib/dirty.svelte';
  import { folderBreadcrumbs, parentFolderPath } from '../lib/folderBrowser';
  import { copyText, shareConnectAddresses, splitAddresses } from '../lib/shareConnect';
  import FolderPicker from '../components/FolderPicker.svelte';
  import MoreMenu from '../components/MoreMenu.svelte';

  type SharesTab = 'shares' | 'users' | 'folders';

  let {
    liveTick = 0,
    liveTopic = '',
    openNewShareRequest = false,
    onConsumedNewShare,
    readOnly,
    tab,
    onSelectTab,
  }: {
    liveTick?: number;
    liveTopic?: string;
    openNewShareRequest?: boolean;
    onConsumedNewShare?: () => void;
    readOnly?: boolean;
    tab?: SharesTab;
    onSelectTab?: (tab: SharesTab) => unknown;
  } = $props();

  let session = $state<SessionLike | null>(null);
  const isReadOnly = $derived(readOnly ?? isReadOnlySession(session));

  let localSubtab = $state<SharesTab>('shares');
  const subtab = $derived(tab ?? localSubtab);
  async function selectSubtab(next: SharesTab) {
    if (next === subtab) return;
    if (onSelectTab) await onSelectTab(next);
    else if (await confirmDiscard()) localSubtab = next;
  }
  // Clients connect to System > Share Hostname when it is set, else to the
  // host name this console was reached on.
  let shareHost = $state('');
  const connectHost = $derived(shareHost.trim() || window.location.hostname);
  let shares = $state<Share[]>([]);
  let users = $state<ShareUser[]>([]);
  let folders = $state<FolderEntry[]>([]);
  let folderRoots = $state<string[]>([]);
  let importable = $state<ImportableShare[]>([]);
  let showImport = $state(false);
  let importing = $state(false);
  let importSource = $state<'files' | 'unraid'>('files');
  let unraidDir = $state('');
  let unraidRoot = $state('/mnt/user');
  let unraidUsers = $state<UnraidUser[]>([]);
  let unraidNotes = $state<string[]>([]);
  let pickingUnraidFolder = $state(false);
  let loadingUnraid = $state(false);
  let smbText = $state('');
  let nfsText = $state('');
  let msg = $state('');
  let warnings = $state<string[]>([]);
  let err = $state('');
  let previewText = $state('');

  // Share create / edit editor — preserves ALL untouched/unsupported fields & ALL NFS clients
  let editorOpen = $state(false);
  let editingExisting = $state(false);
  let editingBase = $state<Share | null>(null);
  let eId = $state('');
  let editRev = $state(0);
  let eName = $state('');
  let ePath = $state('/srv/media');
  let eComment = $state('');
  let eQuotaGb = $state<number | null>(null);
  let eSmbEnabled = $state(true);
  let eBrowseable = $state(true);
  let eAccess = $state('public');
  let eUsersText = $state(''); // e.g. "alice:rw, bob:ro"
  let eRecycle = $state(true);
  let eRetention = $state(30);
  let eTimeMachine = $state(false);
  let eTmMaxGB = $state(0);
  let eWinACLs = $state(false);
  let eAudit = $state(false);
  let ePrevVersions = $state(false);
  let eNfs = $state(false);
  let eNfsClients = $state<NFSClient[]>([]);
  let permWarnings = $state<PermissionWarning[]>([]);
  let pickingFolder = $state(false);
  let editorBaseline = $state('');

  const preservedSettings = $derived(summarizePreservedShareSettings(editingBase));
  const importableReady = $derived(importable.filter(isShareImportable));
  // Each share that loses limits on import needs its own tick first.
  let importAccepted = $state<Record<string, boolean>>({});
  const needsAccept = (imp: ImportableShare) => (imp.restrictions?.length ?? 0) > 0;
  const importAllowed = (imp: ImportableShare) => isShareImportable(imp) && (!needsAccept(imp) || !!importAccepted[imp.share.name]);
  const userAgent = typeof navigator === 'undefined' ? '' : navigator.userAgent;
  const people = $derived(peopleAccess(eUsersText, users.map((u) => u.name)));
  const userScoped = $derived(isShareAccessUserScoped(eAccess));

  // A person's access in the editor; a value written by hand stays offered.
  // When everyone reads anyway, leaving someone off the list means read.
  function personOptions(perm: string, access: string) {
    const opts = access === 'secure'
      ? [
          { value: '', label: 'Read' },
          { value: 'rw', label: 'Read and write' },
        ]
      : [
          { value: '', label: 'No access' },
          { value: 'ro', label: 'Read' },
          { value: 'rw', label: 'Read and write' },
        ];
    return opts.some((o) => o.value === perm) ? opts : [...opts, { value: perm, label: perm }];
  }

  const ACL_PERMS = [
    { value: 'rwx', label: 'Read and write' },
    { value: 'r-x', label: 'Read' },
    { value: 'r--', label: 'See names only' },
    { value: '---', label: 'No access' },
  ];
  const aclPermWords = (perm: string) => ACL_PERMS.find((p) => p.value === perm)?.label ?? perm;

  // Share Change History & Rollback
  let historyShare = $state('');
  let historyEntries = $state<ShareHistoryEntry[]>([]);
  let historyLoading = $state(false);
  let historyErr = $state('');
  let rollingBackId = $state<number | null>(null);

  // Users
  let uName = $state('');
  let uPass = $state('');
  let resetTarget = $state('');
  let resetPass = $state('');
  let linkTarget = $state('');
  let linkEmail = $state('');

  // Folders & POSIX ACL editor; the list shows one level, browsePath's children
  let folderBrowsePath = $state('');
  const folderCrumbs = $derived(folderBreadcrumbs(folderBrowsePath, folderRoots));
  let fPath = $state('/srv/new-share');
  let fPathTouched = $state(false);
  let fOwner = $state('');
  let fGroup = $state('users');
  let fMode = $state('2775');
  let permsInitial = $state<FolderPerms | null>(null);
  let permsTarget = $state<FolderPerms | null>(null);
  let permsRecursive = $state(false);
  let permsIncludeHardLinks = $state(false);
  let permsBusy = $state(false);
  let permsReport = $state<FolderPermsReport | null>(null);
  let newAclKind = $state<'user' | 'group'>('user');
  let newAclName = $state('');
  let newAclPerm = $state('rwx');
  let newDefAclKind = $state<'user' | 'group'>('user');
  let newDefAclName = $state('');
  let newDefAclPerm = $state('rwx');

  async function loadAll(silent = false) {
    if (!silent) err = '';
    const [sessRes, sRes, uRes, fRes, cRes] = await Promise.all([
      api.GET('/api/v1/session'),
      api.GET('/api/v1/shares'),
      api.GET('/api/v1/users'),
      api.GET('/api/v1/folders', folderBrowsePath ? { params: { query: { path: folderBrowsePath } } } : {}),
      api.GET('/api/v1/config'),
    ]);
    if (cRes.data) shareHost = cRes.data.shareHost ?? '';
    if (sessRes.data) {
      session = sessRes.data;
    }
    if (sRes.data) {
      shares = sRes.data.shares ?? [];
      smbText = sRes.data.smbText;
      nfsText = sRes.data.nfsText;
    } else if (sRes.error && !silent) {
      err = apiErr(sRes.error);
    }
    if (uRes.data) users = uRes.data.users ?? [];
    if (fRes.data) {
      folders = fRes.data.folders ?? [];
      folderRoots = fRes.data.roots ?? [];
      if (!fPathTouched) {
        fPath = folderBrowsePath ? `${folderBrowsePath}/new-folder` : defaultNewFolderPath(folderRoots);
      }
    } else if (fRes.error && folderBrowsePath) {
      // The folder being browsed went away: back to the share roots.
      folderBrowsePath = '';
      if (!silent) err = apiErr(fRes.error);
    }
  }

  async function browseFolders(path: string) {
    folderBrowsePath = path;
    await loadAll(true);
  }

  async function openImport() {
    if (isReadOnly) return;
    err = '';
    importSource = 'files';
    unraidDir = '';
    unraidRoot = '/mnt/user';
    unraidUsers = [];
    unraidNotes = [];
    const res = await api.GET('/api/v1/shares/import/preview');
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      importable = res.data.importable ?? [];
      importAccepted = {};
      showImport = true;
    }
  }

  // The import panel reads either hand-written Samba/NFS files or an Unraid
  // config folder; switching sources reloads that source's preview.
  async function setImportSource(src: 'files' | 'unraid') {
    if (isReadOnly || importSource === src) return;
    importSource = src;
    importAccepted = {};
    err = '';
    if (src === 'files') {
      const res = await api.GET('/api/v1/shares/import/preview');
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
      } else {
        importable = res.data.importable ?? [];
        unraidUsers = [];
        unraidNotes = [];
      }
    } else {
      importable = [];
      unraidUsers = [];
      unraidNotes = [];
    }
  }

  async function loadUnraidShares() {
    if (isReadOnly || loadingUnraid || !unraidDir.trim()) return;
    err = '';
    loadingUnraid = true;
    try {
      const res = await api.POST('/api/v1/shares/import/unraid/preview', {
        body: { dir: unraidDir.trim(), root: unraidRoot.trim() || undefined },
      });
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
        return;
      }
      importable = res.data.importable ?? [];
      unraidUsers = res.data.users ?? [];
      unraidNotes = res.data.notes ?? [];
      importAccepted = {};
    } finally {
      loadingUnraid = false;
    }
  }

  // Posts the selected shares for the current source; null when the request
  // failed, with err and the toast already set.
  async function postImport(ready: ImportableShare[]): Promise<{ message: string; warnings: string[] } | null> {
    if (importSource === 'unraid') {
      const dir = unraidDir.trim();
      const res = await api.POST('/api/v1/shares/import/unraid', {
        body: {
          ...buildImportRequest(ready),
          dir,
          root: unraidRoot.trim() || undefined,
          // The config folder's own smbpasswd keeps the users' passwords.
          passwordsFile: `${dir.replace(/\/+$/, '')}/smbpasswd`,
        },
      });
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
        return null;
      }
      return formatUnraidResultNotices(res.data);
    }
    const res = await api.POST('/api/v1/shares/import', { body: buildImportRequest(ready) });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
      return null;
    }
    return formatImportResultNotices(res.data);
  }

  async function doImport(selected: ImportableShare[]) {
    if (isReadOnly || importing) return;
    const ready = selected.filter(isShareImportable);
    if (ready.length === 0) return;
    const ok = await confirmAction(formatImportConfirmation(ready));
    if (!ok) return;

    err = '';
    msg = '';
    warnings = [];
    importing = true;
    try {
      const notices = await postImport(ready);
      if (!notices) return;
      msg = notices.message;
      warnings = notices.warnings;
      toast.ok(msg);
      if (warnings.length > 0) toast.warn(warnings[0]);
      showImport = false;
      await loadAll();
    } finally {
      importing = false;
    }
  }

  // Everything the editor holds, to tell whether it has unsaved edits.
  function editorSnapshot(): string {
    return JSON.stringify([editorFields(), eQuotaGb]);
  }

  function markEditorClean() {
    editorBaseline = editorSnapshot();
  }

  async function closeEditor() {
    if (!(await confirmDiscard(['share-editor']))) return;
    editorOpen = false;
    pickingFolder = false;
  }

  async function openNewShare() {
    if (isReadOnly || !(await confirmDiscard(['share-editor']))) return;
    editingExisting = false;
    editingBase = null;
    eId = '';
    editRev = 0;
    eName = '';
    ePath = folders[0]?.path || defaultNewFolderPath(folderRoots);
    eComment = '';
    eQuotaGb = null;
    eSmbEnabled = true;
    eBrowseable = true;
    eAccess = 'public';
    eUsersText = users[0] ? `${users[0].name}:rw` : '';
    eRecycle = true;
    eRetention = 30;
    eTimeMachine = false;
    eTmMaxGB = 0;
    eWinACLs = false;
    eAudit = false;
    ePrevVersions = false;
    eNfs = false;
    eNfsClients = [];
    permWarnings = [];
    previewText = '';
    pickingFolder = false;
    editorOpen = true;
    markEditorClean();
  }

  async function openEditShare(sh: Share) {
    if (isReadOnly || !(await confirmDiscard(['share-editor']))) return;
    const snap = $state.snapshot(sh);
    editingExisting = true;
    editingBase = snap;
    const state = shareToEditorState(snap);
    eId = state.id;
    editRev = state.revision;
    eName = state.name;
    ePath = state.path;
    eComment = state.comment;
    eQuotaGb = null;
    eSmbEnabled = state.smbEnabled;
    eBrowseable = state.browseable;
    eAccess = state.access;
    eUsersText = state.usersText;
    eRecycle = state.recycleBin;
    eRetention = state.recycleRetentionDays;
    eTimeMachine = state.timeMachine;
    eTmMaxGB = state.timeMachineMaxGb;
    eWinACLs = state.windowsAcls;
    eAudit = state.audit;
    ePrevVersions = state.previousVersions;
    eNfs = state.nfsEnabled;
    eNfsClients = state.nfsClients;
    permWarnings = [];
    previewText = '';
    pickingFolder = false;
    editorOpen = true;
    markEditorClean();
    void loadPermWarnings(snap.name);
  }

  async function loadPermWarnings(shareName: string) {
    const res = await api.GET('/api/v1/shares/{name}/perm-warnings', {
      params: { path: { name: shareName } },
    });
    if (res.data && eName === shareName) {
      permWarnings = res.data.warnings ?? [];
    }
  }

  async function openHistory(shareName: string) {
    historyShare = shareName;
    historyLoading = true;
    historyErr = '';
    const res = await api.GET('/api/v1/shares/{name}/history', {
      params: { path: { name: shareName } },
    });
    historyLoading = false;
    if (res.error) {
      historyErr = apiErr(res.error);
      historyEntries = [];
      toast.err(historyErr);
    } else {
      historyEntries = res.data.entries ?? [];
    }
  }

  async function rollbackEntry(entry: ShareHistoryEntry) {
    if (isReadOnly || !historyShare || rollingBackId !== null) return;
    const ok = await confirmAction({
      title: `Put "${historyShare}" back to version ${entry.revision}?`,
      message: `The share goes back to how ${entry.actor || 'admin'} left it on ${entry.createdAt.slice(0, 16).replace('T', ' ')}.`,
      confirmLabel: 'Restore',
      danger: false,
    });
    if (!ok) return;
    rollingBackId = entry.id;
    historyErr = '';
    try {
      const res = await api.POST('/api/v1/shares/{name}/history/{id}/rollback', {
        params: { path: { name: historyShare, id: entry.id } },
      });
      if (res.error) {
        historyErr = apiErr(res.error);
        toast.err(historyErr);
      } else {
        msg = `Rolled back share "${historyShare}" to revision ${entry.revision}.`;
        warnings = res.data.warnings ?? [];
        toast.ok(msg);
        await loadAll();
        await openHistory(historyShare);
      }
    } finally {
      rollingBackId = null;
    }
  }

  function addNfsClient() {
    eNfsClients = [...eNfsClients, { host: '192.0.2.0/24', readOnly: true, squash: 'root', async: false }];
  }

  function removeNfsClient(idx: number) {
    eNfsClients = eNfsClients.filter((_, i) => i !== idx);
  }

  function editorFields() {
    return {
        id: eId,
        revision: editRev,
        name: eName,
        path: ePath,
        comment: eComment,
        quotaGb: eQuotaGb ?? undefined,
        smbEnabled: eSmbEnabled,
        browseable: eBrowseable,
        access: eAccess,
        usersText: eUsersText,
        recycleBin: eRecycle,
        recycleRetentionDays: eRetention,
        timeMachine: eTimeMachine,
        timeMachineMaxGb: eTmMaxGB,
        windowsAcls: eWinACLs,
        audit: eAudit,
        previousVersions: ePrevVersions,
        nfsEnabled: eNfs,
        nfsClients: $state.snapshot(eNfsClients),
    };
  }

  function currentDraftShare(): Share {
    const base = editingBase ? $state.snapshot(editingBase) : null;
    return buildDraftShare(editorFields(), base);
  }

  async function previewDraft() {
    err = '';
    const res = await api.POST('/api/v1/shares/preview', { body: currentDraftShare() });
    if (res.error) {
      previewText = '';
      err = apiErr(res.error);
      toast.err(err);
      return;
    }
    previewText = `# Samba\n${res.data.smbText}\n# NFS\n${res.data.nfsText}`;
  }

  async function saveShare(e: SubmitEvent) {
    e.preventDefault();
    if (isReadOnly) return;
    err = '';
    msg = '';
    warnings = [];
    const body = currentDraftShare();
    if (editingBase && editingBase.path !== body.path && !(await confirmShareChange(editingBase, body.path))) return;
    const res = editingExisting
      ? await api.PUT('/api/v1/shares/{name}', { params: { path: { name: editingBase?.name || body.name } }, body })
      : await api.POST('/api/v1/shares', { body });
    if (res.error) {
      previewText = '';
      err = apiErr(res.error);
      toast.err(err);
      return;
    }
    warnings = res.data.warnings ?? [];
    const quota = quotaToApply(eQuotaGb, editingExisting);
    if (quota !== null) {
      const qRes = await api.POST('/api/v1/shares/{name}/quota', {
        params: { path: { name: body.name } },
        body: { quotaGb: quota },
      });
      if (qRes.error) {
        const label = quota === 0 ? 'clearing the quota' : `quota (${quota} GB)`;
        warnings = [...warnings, `Share saved, but ${label} failed: ${apiErr(qRes.error)}`];
      }
    }
    msg = editingExisting
      ? `Share "${body.name}" updated (rev ${res.data.share.revision}).`
      : `Share "${body.name}" created and applied.`;
    toast.ok(msg);
    if (warnings.length > 0) toast.warn(warnings[0]);
    clearDirty('share-editor');
    editorOpen = false;
    previewText = '';
    await loadAll();
  }

  async function confirmShareChange(sh: Share, nextPath?: string) {
    if (!sh.id || !sh.revision) {
      toast.err('Refresh shares before changing this share.');
      return false;
    }
    const jobs = await api.GET('/api/v1/jobs');
    if (!jobs.data) {
      toast.err('Could not check affected jobs. Refresh and try again.');
      return false;
    }
    return confirmAction({
      title: nextPath ? `Change folder for "${sh.name}"?` : `Remove share "${sh.name}"?`,
      message: shareChangeMessage({ id: sh.id, name: sh.name, path: sh.path }, jobs.data.jobs ?? [], nextPath),
      confirmLabel: nextPath ? 'Change folder' : 'Remove Share',
      danger: true,
    });
  }

  async function copyAddress(address: string) {
    if (await copyText(address)) toast.ok(`Copied ${address}`);
    else toast.err('Could not copy. Select the address and copy it by hand.');
  }

  async function removeShare(sh: Share) {
    if (isReadOnly) return;
    if (!(await confirmShareChange(sh)) || !sh.id || !sh.revision) return;
    const res = await api.DELETE('/api/v1/shares/{name}', {
      params: { path: { name: sh.name }, query: { revision: sh.revision, id: sh.id } },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Share "${sh.name}" removed.`;
      toast.ok(msg);
      await loadAll();
    }
  }

  async function createUser(e: SubmitEvent) {
    e.preventDefault();
    if (isReadOnly) return;
    err = '';
    msg = '';
    const res = await api.POST('/api/v1/users', { body: { name: uName.trim(), password: uPass } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `User "${uName.trim()}" created.`;
      toast.ok(msg);
      uName = '';
      uPass = '';
      clearDirty('share-user-create');
      await loadAll();
    }
  }

  async function resetUserPassword(e: SubmitEvent) {
    e.preventDefault();
    if (isReadOnly || !resetTarget) return;
    err = '';
    const target = resetTarget;
    const res = await api.PUT('/api/v1/users/{name}/password', {
      params: { path: { name: target } },
      body: { password: resetPass },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Password updated for "${target}".`;
      toast.ok(msg);
      resetTarget = '';
      resetPass = '';
    }
  }

  async function removeUser(name: string) {
    if (isReadOnly) return;
    const ok = await confirmAction({
      title: `Delete share user "${name}"?`,
      message: `${name} can no longer sign in to shares. Their files stay.`,
      confirmLabel: 'Delete user',
      danger: true,
    });
    if (!ok) return;
    const res = await api.DELETE('/api/v1/users/{name}', { params: { path: { name } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `User "${name}" deleted.`;
      toast.ok(msg);
      await loadAll();
    }
  }

  async function saveUserLink(e: SubmitEvent) {
    e.preventDefault();
    if (isReadOnly || !linkTarget) return;
    err = '';
    const target = linkTarget;
    const email = linkEmail.trim();
    const res = await api.PUT('/api/v1/users/{name}/link', {
      params: { path: { name: target } },
      body: { email },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Linked "${target}" to ${res.data.email || email}.`;
      toast.ok(msg);
      linkTarget = '';
      linkEmail = '';
      await loadAll();
    }
  }

  async function unlinkUser(name: string, currentEmail?: string) {
    if (isReadOnly) return;
    const ok = await confirmAction({
      title: `Unlink ${currentEmail || 'the email'} from "${name}"?`,
      message: `${name} can no longer reset this password themselves.`,
      confirmLabel: 'Unlink email',
      danger: false,
    });
    if (!ok) return;
    err = '';
    const res = await api.DELETE('/api/v1/users/{name}/link', {
      params: { path: { name } },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Unlinked SSO email from "${name}".`;
      toast.ok(msg);
      if (linkTarget === name) {
        linkTarget = '';
        linkEmail = '';
      }
      await loadAll();
    }
  }

  async function createFolder(e: SubmitEvent) {
    e.preventDefault();
    if (isReadOnly) return;
    err = '';
    msg = '';
    const body = buildCreateFolderRequest({
      path: fPath,
      owner: fOwner,
      group: fGroup,
      mode: fMode,
    });
    const res = await api.POST('/api/v1/folders', { body });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Folder "${body.path}" created.`;
      toast.ok(msg);
      clearDirty('folder-create');
      fPathTouched = false;
      await loadAll();
    }
  }

  function cloneFolderPerms(fp: FolderPerms): FolderPerms {
    return {
      ...fp,
      mask: fp.mask ?? '',
      acl: (fp.acl ?? []).map((e) => ({ ...e })),
      defaultAcl: (fp.defaultAcl ?? []).map((e) => ({ ...e })),
    };
  }

  function permsSnapshot(): string {
    return JSON.stringify([permsTarget, permsRecursive, permsIncludeHardLinks]);
  }
  let permsBaseline = $state('');

  async function closePerms() {
    if (!(await confirmDiscard(['folder-perms']))) return;
    permsTarget = null;
    permsInitial = null;
    permsReport = null;
  }

  async function openPerms(path: string) {
    if (!(await confirmDiscard(['folder-perms']))) return;
    err = '';
    permsRecursive = false;
    permsIncludeHardLinks = false;
    permsReport = null;
    const res = await api.GET('/api/v1/folders/perms', { params: { query: { path } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      permsInitial = cloneFolderPerms(res.data);
      permsTarget = cloneFolderPerms(res.data);
      permsBaseline = permsSnapshot();
    }
  }

  function upsertAclEntry(list: ACLEntry[] | null | undefined, entry: ACLEntry): ACLEntry[] {
    const items = [...(list ?? [])];
    const idx = items.findIndex((e) => e.kind === entry.kind && e.name === entry.name);
    if (idx >= 0) {
      items[idx] = entry;
      return items;
    }
    return [...items, entry];
  }

  function addAclRow() {
    if (isReadOnly || !permsTarget || !permsTarget.aclSupport || !newAclName.trim()) return;
    const entry: ACLEntry = { kind: newAclKind, name: newAclName.trim(), perm: newAclPerm };
    permsTarget = { ...permsTarget, acl: upsertAclEntry(permsTarget.acl, entry) };
    newAclName = '';
  }

  function removeAclRow(idx: number) {
    if (isReadOnly || !permsTarget) return;
    permsTarget = { ...permsTarget, acl: (permsTarget.acl ?? []).filter((_, i) => i !== idx) };
  }

  function addDefaultAclRow() {
    if (isReadOnly || !permsTarget || !permsTarget.aclSupport || !newDefAclName.trim()) return;
    const entry: ACLEntry = { kind: newDefAclKind, name: newDefAclName.trim(), perm: newDefAclPerm };
    permsTarget = { ...permsTarget, defaultAcl: upsertAclEntry(permsTarget.defaultAcl, entry) };
    newDefAclName = '';
  }

  function removeDefaultAclRow(idx: number) {
    if (isReadOnly || !permsTarget) return;
    permsTarget = { ...permsTarget, defaultAcl: (permsTarget.defaultAcl ?? []).filter((_, i) => i !== idx) };
  }

  async function submitPerms(dryRun: boolean) {
    if (isReadOnly || !permsTarget || !permsInitial || permsBusy) return;
    // A name typed into an entry row counts without pressing Add.
    if (newAclName.trim()) addAclRow();
    if (newDefAclName.trim()) addDefaultAclRow();
    err = '';
    permsBusy = true;
    try {
      const body = buildSetFolderPermsRequest(
        $state.snapshot(permsInitial),
        $state.snapshot(permsTarget),
        {
          recursive: permsRecursive,
          includeHardLinks: permsIncludeHardLinks,
          dryRun,
        },
      );
      const res = await api.PUT('/api/v1/folders/perms', { body });
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
      } else {
        permsReport = res.data;
        const summary = summarizeFolderPermsReport(res.data);
        if (dryRun) {
          toast.ok(summary);
        } else {
          msg = summary;
          if (res.data.failed > 0) {
            toast.warn(summary);
          } else {
            toast.ok(summary);
          }
          await loadAll();
          if (res.data.failed === 0 && res.data.skipped === 0 && res.data.hardLinks === 0) {
            permsTarget = null;
            permsInitial = null;
            permsReport = null;
          } else {
            const refreshed = await api.GET('/api/v1/folders/perms', {
              params: { query: { path: body.path } },
            });
            if (refreshed.data) {
              permsInitial = cloneFolderPerms(refreshed.data);
              permsTarget = cloneFolderPerms(refreshed.data);
              permsBaseline = permsSnapshot();
            }
          }
        }
      }
    } finally {
      permsBusy = false;
    }
  }

  async function savePerms(e: SubmitEvent) {
    e.preventDefault();
    await submitPerms(false);
  }

  // Non-destructive live refresh: silently updates lists without closing or clobbering open editors/forms.
  let seenTick = -1;
  $effect(() => {
    const tick = liveTick;
    const topic = liveTopic;
    if (seenTick === -1) {
      seenTick = tick;
      untrack(() => void loadAll(false));
      return;
    }
    if (tick !== seenTick) {
      seenTick = tick;
      if (!topic || topic === 'shares' || topic === 'users' || topic === 'config') {
        untrack(() => void loadAll(true));
      }
    }
  });

  // Unsaved edits: the editors count as dirty while they differ from what they opened with.
  $effect(() => {
    setDirty('share-editor', editorOpen && editorSnapshot() !== editorBaseline, 'the share editor', () => {
      editorOpen = false;
    });
  });
  $effect(() => {
    setDirty('folder-perms', permsTarget !== null && permsSnapshot() !== permsBaseline, 'folder permissions', () => {
      permsTarget = null;
      permsInitial = null;
      permsReport = null;
    });
  });
  $effect(() => () => {
    clearDirty('share-editor');
    clearDirty('folder-perms');
  });

  // Handle "New Share" command triggered from the Cmd+K Command Palette.
  $effect(() => {
    if (openNewShareRequest) {
      untrack(() => {
        if (!tab) localSubtab = 'shares';
        onConsumedNewShare?.();
        if (!isReadOnly) void openNewShare();
      });
    }
  });
</script>

<div class="page-head head">
  <h1>Shares</h1>
  <div class="head-acts">
    {#if subtab === 'shares' && !isReadOnly}
      {#if !editorOpen}
        <button class="btn primary" type="button" onclick={openNewShare}>New share</button>
      {/if}
      <MoreMenu
        actions={[
          { id: 'import', label: 'Import existing shares', hint: 'Bring in shares set up by hand or by Unraid' },
          { id: 'refresh', label: 'Refresh', hint: 'Load the latest from the server' },
        ]}
        onPick={(id) => (id === 'import' ? openImport() : loadAll(false))}
      />
    {:else}
      <button class="btn" type="button" onclick={() => loadAll(false)}>Refresh</button>
    {/if}
  </div>
</div>

<div class="subtabs">
  <button class="subtab {subtab === 'shares' ? 'active' : ''}" onclick={() => selectSubtab('shares')}>Shares ({shares.length})</button>
  <button class="subtab {subtab === 'users' ? 'active' : ''}" onclick={() => selectSubtab('users')}>Share users ({users.length})</button>
  <button class="subtab {subtab === 'folders' ? 'active' : ''}" onclick={() => selectSubtab('folders')}>Folders</button>
</div>

{#if isReadOnly}
  <div class="notice">View only. You can look around but not change anything.</div>
{/if}
{#if err && !(subtab === 'shares' && editorOpen)}<div class="notice bad" role="alert">{err}</div>{/if}
{#each warnings as w}<div class="notice warn-line">{w}</div>{/each}

{#if subtab === 'shares'}
  <div class="stack">
    {#if showImport && !isReadOnly}
      <section class="card stack panel" aria-label="Import existing shares">
        <div class="between">
          <h2>Import existing shares</h2>
          <div class="row">
            {#if importableReady.length > 1}
              <button
                class="btn primary sm"
                type="button"
                disabled={importing || !importableReady.every(importAllowed)}
                onclick={() => doImport(importableReady)}
              >
                {importing ? 'Importing…' : `Import all (${importableReady.length})`}
              </button>
            {/if}
            <button class="btn sm" type="button" onclick={() => (showImport = false)}>Close</button>
          </div>
        </div>
        <div class="row" role="group" aria-label="Import source">
          <button class="btn sm {importSource === 'files' ? 'primary' : ''}" type="button" onclick={() => setImportSource('files')}>Set up by hand</button>
          <button class="btn sm {importSource === 'unraid' ? 'primary' : ''}" type="button" onclick={() => setImportSource('unraid')}>Unraid config folder</button>
        </div>
        {#if importSource === 'unraid'}
          <div class="lead">
            <div class="with-browse">
              <label class="field">Unraid config folder<input type="text" bind:value={unraidDir} placeholder="/boot/config" autocomplete="off" spellcheck="false" /></label>
              <button type="button" class="btn" aria-expanded={pickingUnraidFolder} onclick={() => (pickingUnraidFolder = !pickingUnraidFolder)}>Browse</button>
            </div>
            <label class="field">Imported folders live under<input type="text" bind:value={unraidRoot} placeholder="/mnt/user" autocomplete="off" spellcheck="false" /></label>
          </div>
          {#if pickingUnraidFolder}
            <FolderPicker
              roots={folderRoots}
              currentPath={unraidDir}
              onSelect={(p) => { unraidDir = p; pickingUnraidFolder = false; }}
              onClose={() => (pickingUnraidFolder = false)}
            />
          {/if}
          <div class="row">
            <button class="btn primary sm" type="button" disabled={loadingUnraid || !unraidDir.trim()} onclick={loadUnraidShares}>{loadingUnraid ? 'Loading…' : 'Load shares'}</button>
          </div>
          {#each unraidNotes as n}<div class="notice">{n}</div>{/each}
          {#if unraidUsers.length > 0}
            <p class="muted small">Share users: {unraidUsers.map((u) => u.exists ? `${u.name} (already a diskyard user)` : u.hasPassword ? `${u.name} (password kept)` : `${u.name} (needs a password)`).join(', ')}</p>
          {/if}
        {/if}
        {#if importable.length === 0}
          <p class="muted">{importSource === 'unraid' ? 'Name the config folder, then load its shares.' : 'No shares set up outside Diskyard.'}</p>
        {:else}
          <ul class="cards-grid">
            {#each importable as imp (imp.share.name)}
              <li class="card" data-import={imp.share.name}>
                <div class="card-top">
                  <span class="card-title">{imp.share.name}</span>
                  <span class="pills">
                    {#if imp.unsupported}
                      <span class="badge state broken">Can't import</span>
                    {:else if needsAccept(imp)}
                      <span class="badge state hold">Loses limits</span>
                    {:else}
                      <span class="badge state on">Ready</span>
                    {/if}
                  </span>
                </div>
                {#if imp.share.path}
                  <div class="well">
                    <span class="well-name">Folder</span>
                    <span class="path">{imp.share.path}</span>
                  </div>
                {/if}
                {#if imp.unsupported}
                  <p class="muted small">{imp.unsupported}</p>
                {/if}
                {#if needsAccept(imp)}
                  <div class="notice warn-line limits">
                    <strong>Will lose these limits</strong>
                    <ul class="facts">
                      {#each imp.restrictions ?? [] as r, i (i)}<li>{r}</li>{/each}
                    </ul>
                  </div>
                  <label class="tick">
                    <input type="checkbox" bind:checked={importAccepted[imp.share.name]} />
                    <span>Import without these limits</span>
                  </label>
                {/if}
                {#if !imp.unsupported}
                  <details class="reveal">
                    <summary>Details</summary>
                    <ul class="facts small">
                      <li>From <code>{imp.source}</code></li>
                      {#each imp.warnings ?? [] as w, i (i)}<li>{w}</li>{/each}
                      {#if imp.removeFrom && imp.removeFrom.length > 0}
                        <li>Remove afterwards: <code>{imp.removeFrom.join(', ')}</code></li>
                      {/if}
                    </ul>
                  </details>
                  <div class="card-acts">
                    <button class="btn primary" type="button" disabled={importing || !importAllowed(imp)} onclick={() => doImport([imp])}>Import</button>
                  </div>
                {/if}
              </li>
            {/each}
          </ul>
        {/if}
      </section>
    {/if}

    {#if editorOpen && !isReadOnly}
      <form class="card stack panel editor" onsubmit={saveShare}>
        <div class="between">
          <h2>{editingExisting ? `Edit ${eName}` : 'New share'}</h2>
          <button class="btn sm" type="button" onclick={closeEditor}>Close</button>
        </div>

        <div class="lead">
          <label class="field">Name<input type="text" bind:value={eName} disabled={editingExisting} placeholder="projects" autocomplete="off" spellcheck="false" required /></label>
          <div class="with-browse">
            <label class="field">Folder<input type="text" bind:value={ePath} placeholder="/mnt/tank/family" autocomplete="off" spellcheck="false" required /></label>
            <button type="button" class="btn" aria-expanded={pickingFolder} onclick={() => (pickingFolder = !pickingFolder)}>Browse</button>
          </div>
        </div>
        {#if pickingFolder}
          <FolderPicker
            roots={folderRoots}
            currentPath={ePath}
            onSelect={(p) => { ePath = p; pickingFolder = false; }}
            onClose={() => (pickingFolder = false)}
          />
        {/if}
        {#each permWarnings as pw, i (i)}
          <div class="notice warn-line">{pw.message}</div>
        {/each}

        {#if eSmbEnabled}
          <div>
            <span class="field-title">Who can use it</span>
            <div class="choices">
              {#each ACCESS_CHOICES as c (c.value)}
                <label class="choice" class:picked={eAccess === c.value}>
                  <input type="radio" name="share-access" value={c.value} bind:group={eAccess} />
                  <span class="choice-text"><span>{c.label}</span><span class="muted small">{c.hint}</span></span>
                </label>
              {/each}
            </div>
          </div>

          {#if userScoped}
            <div>
              <span class="field-title">People</span>
              {#if people.length === 0}
                <p class="muted small">No share users yet. Add them in Share users.</p>
              {:else}
                <ul class="people">
                  {#each people as p (p.name)}
                    <li class="person">
                      <span class="person-name">{p.name}</span>
                      <span class="seg" role="radiogroup" aria-label={`Access for ${p.name}`}>
                        {#each personOptions(p.perm, eAccess) as o (o.value)}
                          <label class:picked={p.perm === o.value}>
                            <input
                              type="radio"
                              name={`person-${p.name}`}
                              checked={p.perm === o.value}
                              onchange={() => (eUsersText = setPersonAccess(eUsersText, p.name, o.value))}
                            />
                            {o.label}
                          </label>
                        {/each}
                      </span>
                    </li>
                  {/each}
                </ul>
              {/if}
            </div>
          {/if}
        {:else}
          <p class="muted small">Windows and Mac sharing is off. Turn it on in Advanced.</p>
        {/if}

        <div class="sections">
          {#if eSmbEnabled}
            <details class="reveal section">
              <summary><span class="sec-name">Recycle bin</span><span class="muted small">{recycleSummary(eRecycle, eRetention, eTimeMachine)}</span></summary>
              <div class="stack sec-body">
                <label class="tick"><input type="checkbox" bind:checked={eRecycle} disabled={eTimeMachine} /><span>Keep deleted files in a recycle bin</span></label>
                {#if eRecycle && !eTimeMachine}
                  <label class="field narrow">Empty after (days, 0 = never)<input type="number" bind:value={eRetention} min="0" /></label>
                {/if}
              </div>
            </details>

            <details class="reveal section">
              <summary><span class="sec-name">Apple Time Machine</span><span class="muted small">{timeMachineSummary(eTimeMachine, eTmMaxGB)}</span></summary>
              <div class="stack sec-body">
                <label class="tick"><input type="checkbox" bind:checked={eTimeMachine} /><span>Macs can back up here</span></label>
                {#if eTimeMachine}
                  <label class="field narrow">Largest backup (GB, 0 = no limit)<input type="number" bind:value={eTmMaxGB} min="0" /></label>
                {/if}
              </div>
            </details>
          {/if}

          <details class="reveal section">
            <summary><span class="sec-name">Linux and NFS</span><span class="muted small">{nfsSummary(eNfs, eNfsClients, editingBase?.nfs.fsid)}</span></summary>
            <div class="stack sec-body">
              <label class="tick">
                <input type="checkbox" bind:checked={eNfs} onchange={() => { if (eNfs && eNfsClients.length === 0) addNfsClient(); }} />
                <span>Linux computers can connect over NFS</span>
              </label>
              {#if eNfs}
                {#each eNfsClients as cl, idx (idx)}
                  <div class="well nfs-client">
                    <div class="nfs-top">
                      <label class="field">Computer or network<input type="text" bind:value={cl.host} placeholder="192.0.2.0/24 or *" required /></label>
                      <button type="button" class="btn sm" aria-label={`Remove ${cl.host || 'this computer'}`} onclick={() => removeNfsClient(idx)}>Remove</button>
                    </div>
                    <div class="row">
                      <label class="tick"><input type="checkbox" bind:checked={cl.readOnly} /><span>Read only</span></label>
                      <label class="tick"><input type="checkbox" bind:checked={cl.async} /><span>Faster, less safe writes</span></label>
                    </div>
                    <label class="field">Their root user
                      <select bind:value={cl.squash}>
                        <option value="root">Treated as a guest (usual)</option>
                        <option value="none">Keeps full power</option>
                        <option value="all">Everyone is a guest</option>
                      </select>
                    </label>
                  </div>
                {/each}
                <div><button type="button" class="btn sm" onclick={addNfsClient}>Add a computer</button></div>
              {/if}
            </div>
          </details>

          <details class="reveal section">
            <summary>
              <span class="sec-name">Advanced</span>
              <span class="muted small" class:kept={preservedSettings.length > 0}>
                {advancedSummary({ smbEnabled: eSmbEnabled, browseable: eBrowseable, windowsAcls: eWinACLs, previousVersions: ePrevVersions, audit: eAudit, comment: eComment, quotaGb: eQuotaGb, access: eAccess, usersText: eUsersText }, preservedSettings)}
              </span>
            </summary>
            <div class="stack sec-body">
              <label class="tick"><input type="checkbox" bind:checked={eSmbEnabled} /><span>Windows and Mac can connect</span></label>
              {#if eSmbEnabled}
                <label class="tick"><input type="checkbox" bind:checked={eBrowseable} /><span>Show in the network list</span></label>
                <label class="tick"><input type="checkbox" bind:checked={eWinACLs} /><span>Windows permissions (ACLs)</span></label>
                <label class="tick"><input type="checkbox" bind:checked={ePrevVersions} disabled={eTimeMachine} /><span>Windows previous versions</span></label>
                <label class="tick"><input type="checkbox" bind:checked={eAudit} /><span>Log every change (audit)</span></label>
                {#if userScoped}
                  <label class="field">Access as text<input type="text" bind:value={eUsersText} placeholder="alice:rw, bob:ro" spellcheck="false" /></label>
                {/if}
              {/if}
              <div class="grid-2">
                <label class="field">Description<input type="text" bind:value={eComment} placeholder="Optional" /></label>
                <label class="field">Size limit (GB)<input type="number" bind:value={eQuotaGb} min="0" step="1" placeholder={editingExisting ? 'unchanged' : 'none'} /></label>
              </div>
              {#if editingExisting}<span class="muted small">Empty leaves the size limit as it is. 0 removes it.</span>{/if}
              {#if preservedSettings.length > 0}
                <div>
                  <span class="field-title">Kept as they are</span>
                  <ul class="facts small">
                    {#each preservedSettings as s, i (i)}<li>{s}</li>{/each}
                  </ul>
                </div>
              {/if}
              <div><button type="button" class="btn sm" onclick={previewDraft}>Show the config files</button></div>
              {#if previewText}<pre>{previewText}</pre>{/if}
            </div>
          </details>
        </div>

        {#if err}<div class="notice bad" role="alert">{err}</div>{/if}
        <div class="row">
          <button class="btn primary" type="submit">{editingExisting ? 'Save changes' : 'Create share'}</button>
          <button class="btn" type="button" onclick={closeEditor}>Cancel</button>
        </div>
      </form>
    {/if}

    {#if historyShare}
      <section class="card stack panel" aria-label={`History of ${historyShare}`}>
        <div class="between">
          <h2>History of {historyShare}</h2>
          <div class="row">
            <button class="btn sm" type="button" onclick={() => openHistory(historyShare)} disabled={historyLoading}>Refresh</button>
            <button class="btn sm" type="button" onclick={() => { historyShare = ''; historyEntries = []; historyErr = ''; }}>Close</button>
          </div>
        </div>
        {#if historyErr}<div class="notice bad" role="alert">{historyErr}</div>{/if}
        {#if historyLoading}
          <p class="muted" role="status">Loading…</p>
        {:else if historyEntries.length === 0}
          <p class="muted">No changes recorded yet.</p>
        {:else}
          <div class="table-wrap">
            <table class="cards">
              <thead><tr><th>Version</th><th>Change</th><th>By</th><th>When</th>{#if !isReadOnly}<th></th>{/if}</tr></thead>
              <tbody>
                {#each historyEntries as entry (entry.id)}
                  <tr>
                    <td><strong>Version {entry.revision}</strong></td>
                    <td data-label="Change">{entry.action}</td>
                    <td data-label="By">{entry.actor || '—'}</td>
                    <td data-label="When" class="muted small">{entry.createdAt.slice(0, 16).replace('T', ' ')}</td>
                    {#if !isReadOnly}
                      <td class="actions">
                        <button class="btn sm" type="button" disabled={rollingBackId !== null} onclick={() => rollbackEntry(entry)}>
                          {rollingBackId === entry.id ? 'Restoring…' : 'Restore'}
                        </button>
                      </td>
                    {/if}
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
        {/if}
      </section>
    {/if}

    {#if shares.length === 0}
      <div class="card empty">
        <strong>No shares yet</strong>
        <span class="muted">Share a folder so your computers can open it.</span>
        {#if !isReadOnly && !editorOpen}
          <button class="btn primary" type="button" onclick={openNewShare}>Share a folder</button>
        {/if}
      </div>
    {:else}
      <ul class="cards-grid">
        {#each shares as sh (sh.name)}
          {@const addrs = splitAddresses(shareConnectAddresses(sh, connectHost), userAgent)}
          {@const extras = shareExtras(sh)}
          <li class="card" data-share={sh.name}>
            <div class="card-top">
              <div class="title-block">
                <span class="card-title">{sh.name}</span>
                {#if sh.comment}<span class="muted small">{sh.comment}</span>{/if}
              </div>
              <span class="pills">
                {#if sh.smb.enabled}<span class="badge">Windows &amp; Mac</span>{/if}
                {#if sh.nfs.enabled}<span class="badge">NFS</span>{/if}
                {#if !sh.smb.enabled && !sh.nfs.enabled}<span class="badge state hold">Not shared</span>{/if}
                {#if sh.smb.enabled}<span class="badge state on">{accessPill(sh.smb.access)}</span>{/if}
                {#if hasShareRestrictions(sh)}<span class="badge state hold">Extra limits</span>{/if}
              </span>
            </div>

            <div class="well">
              <span class="well-name">Folder</span>
              <span class="path">{sh.path}</span>
            </div>

            {#if addrs.main}
              {@const main = addrs.main}
              <div class="well">
                <span class="well-name">{main.label} address</span>
                <div class="addr">
                  <code class="path">{main.address}</code>
                  <button class="btn sm" type="button" aria-label={`Copy ${main.label} address for ${sh.name}`} onclick={() => copyAddress(main.address)}>Copy</button>
                </div>
                {#if addrs.others.length > 0}
                  <details class="reveal">
                    <summary>Other addresses</summary>
                    <div class="connect">
                      {#each addrs.others as a (a.id)}
                        <span class="muted small">{a.label}</span>
                        <code class="path">{a.address}</code>
                        <button class="btn sm" type="button" aria-label={`Copy ${a.label} address for ${sh.name}`} onclick={() => copyAddress(a.address)}>Copy</button>
                      {/each}
                    </div>
                  </details>
                {/if}
              </div>
            {/if}

            <div class="notes muted small">
              {#if sh.smb.enabled && isShareAccessUserScoped(sh.smb.access) && namedPeopleLine(sh.smb.users)}
                <span>{namedPeopleLine(sh.smb.users)}</span>
              {/if}
              {#if sh.nfs.enabled}
                <span>{nfsSummary(true, sh.nfs.clients ?? []).replace(/^On for/, 'NFS for').replace(/^On,/, 'NFS:')}</span>
              {/if}
              {#if extras.length > 0}<span>{extras.join(', ')}</span>{/if}
            </div>

            <div class="card-acts">
              {#if isReadOnly}
                <button class="btn" type="button" onclick={() => openHistory(sh.name)}>History</button>
              {:else}
                <button class="btn primary" type="button" onclick={() => openEditShare(sh)}>Edit</button>
                <MoreMenu
                  actions={[
                    { id: 'history', label: 'History', hint: 'See and undo past changes' },
                    { id: 'delete', label: 'Delete', hint: 'Stop sharing; the files stay', danger: true },
                  ]}
                  onPick={(id) => (id === 'history' ? openHistory(sh.name) : removeShare(sh))}
                />
              {/if}
            </div>
          </li>
        {/each}
      </ul>
    {/if}

    <details class="reveal">
      <summary>Show the generated Samba and NFS files</summary>
      <div class="grid-2 gen">
        <div><span class="field-title">Samba</span><pre>{smbText}</pre></div>
        <div><span class="field-title">NFS</span><pre>{nfsText}</pre></div>
      </div>
    </details>
  </div>
{:else if subtab === 'users'}
  <div class="stack">
    {#if users.length === 0}
      <div class="card empty">
        <strong>No share users yet</strong>
        <span class="muted">Add someone so they can open shares for named people.</span>
      </div>
    {:else}
      <ul class="cards-grid">
        {#each users as u (u.name)}
          {@const named = shares.filter((s) => s.smb.enabled && isShareAccessUserScoped(s.smb.access) && s.smb.users && u.name in s.smb.users)}
          {@const open = shares.filter((s) => s.smb.enabled && !isShareAccessUserScoped(s.smb.access)).length}
          <li class="card" data-user={u.name}>
            <div class="card-top">
              <span class="card-title">{u.name}</span>
              <span class="pills">
                {#if !u.managed}<span class="badge">System account</span>{/if}
                {#if u.linkedEmail}<span class="badge state on">Email linked</span>{/if}
              </span>
            </div>
            <div class="well">
              <span class="well-name">Can reach</span>
              {#if named.length > 0}
                <ul class="reach">
                  {#each named as s (s.name)}
                    <li><strong>{s.name}</strong> <span class="muted small">{permWords(s.smb.users?.[u.name] ?? '')}</span></li>
                  {/each}
                </ul>
              {/if}
              {#if open > 0 || named.length === 0}
                <span class="muted small">{named.length > 0 ? 'and ' : ''}{open === 0 ? 'Not named on any share' : `${open} share${open === 1 ? '' : 's'} open to everyone`}</span>
              {/if}
            </div>
            {#if u.linkedEmail}<p class="muted small line">Resets their own password from {u.linkedEmail}</p>{/if}

            {#if !isReadOnly && resetTarget === u.name}
              <form class="stack" onsubmit={resetUserPassword} use:trackDirty={{ id: 'share-user-password', label: 'the share user password', onDiscard: () => { resetTarget = ''; } }}>
                <label class="field">New password<input type="password" bind:value={resetPass} minlength="8" autocomplete="new-password" required /></label>
                <div class="row">
                  <button class="btn primary sm" type="submit">Save password</button>
                  <button class="btn sm" type="button" onclick={() => (resetTarget = '')}>Cancel</button>
                </div>
              </form>
            {:else if !isReadOnly && linkTarget === u.name}
              <form class="stack" onsubmit={saveUserLink} use:trackDirty={{ id: 'share-user-link', label: 'the SSO email link', onDiscard: () => { linkTarget = ''; } }}>
                <label class="field">Their sign-in email<input type="text" bind:value={linkEmail} placeholder="alice@example.com" required /></label>
                <div class="row">
                  <button class="btn primary sm" type="submit">Save email</button>
                  <button class="btn sm" type="button" onclick={() => { linkTarget = ''; linkEmail = ''; }}>Cancel</button>
                </div>
              </form>
            {:else if !isReadOnly}
              <div class="card-acts">
                <button class="btn primary" type="button" onclick={() => { linkTarget = ''; resetTarget = u.name; resetPass = ''; }}>Set password</button>
                <MoreMenu
                  actions={[
                    { id: 'link', label: u.linkedEmail ? 'Change email' : 'Link email', hint: 'Lets them reset it themselves' },
                    ...(u.linkedEmail ? [{ id: 'unlink', label: 'Unlink email', hint: 'Stops self-service resets' }] : []),
                    { id: 'delete', label: 'Delete', hint: 'Removes their share login', danger: true },
                  ]}
                  onPick={(id) => {
                    if (id === 'link') { resetTarget = ''; linkTarget = u.name; linkEmail = u.linkedEmail || ''; }
                    else if (id === 'unlink') unlinkUser(u.name, u.linkedEmail);
                    else removeUser(u.name);
                  }}
                />
              </div>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}

    {#if !isReadOnly}
      <form class="card stack" onsubmit={createUser} use:trackDirty={{ id: 'share-user-create', label: 'the new share user' }}>
        <h2>Add a share user</h2>
        <div class="grid-2">
          <label class="field">Name<input type="text" bind:value={uName} placeholder="scanner" autocomplete="off" required /></label>
          <label class="field">Password (8 or more characters)<input type="password" bind:value={uPass} minlength="8" autocomplete="new-password" required /></label>
        </div>
        <div><button class="btn primary" type="submit">Add user</button></div>
      </form>
    {/if}
  </div>
{:else}
  <div class="stack">
    {#if permsTarget}
      {@const pickedMode = modeChoice(permsTarget.mode)}
      {@const extraCount = (permsTarget.acl ?? []).length + (permsTarget.defaultAcl ?? []).length}
      <form class="card stack panel" onsubmit={savePerms}>
        <div class="between">
          <h2>Permissions for <span class="path">{permsTarget.path}</span></h2>
          <button class="btn sm" type="button" onclick={closePerms}>Close</button>
        </div>
        <fieldset class="stack plain" disabled={isReadOnly || permsBusy}>
          <div class="grid-2">
            <label class="field">Owner<input type="text" bind:value={permsTarget.owner} /></label>
            <label class="field">Group<input type="text" bind:value={permsTarget.group} /></label>
          </div>
          <div>
            <span class="field-title">Who can use it</span>
            <div class="choices">
              {#each MODE_CHOICES as c (c.value)}
                <label class="choice" class:picked={pickedMode === c.value}>
                  <input
                    type="radio"
                    name="perm-mode"
                    checked={pickedMode === c.value}
                    onchange={() => { if (permsTarget) permsTarget.mode = applyModeChoice(permsTarget.mode, c.value); }}
                  />
                  <span>{c.label}</span>
                </label>
              {/each}
            </div>
            {#if !pickedMode}<p class="muted small">Now: {modeWords(permsTarget.mode)}</p>{/if}
          </div>

          <details class="reveal">
            <summary>Exact permissions, mode {permsTarget.mode}{extraCount > 0 ? `, ${extraCount} extra entr${extraCount === 1 ? 'y' : 'ies'}` : ''}</summary>
            <div class="stack">
              <div class="grid-2">
                <label class="field">Mode (octal)<input type="text" bind:value={permsTarget.mode} spellcheck="false" /></label>
                {#if permsTarget.aclSupport}
                  <label class="field">ACL mask (optional)<input type="text" bind:value={permsTarget.mask} placeholder="auto" spellcheck="false" /></label>
                {/if}
              </div>
              {#if !permsTarget.aclSupport}
                <p class="muted small">This disk can't hold extra entries. Owner, group and mode still work.</p>
              {:else}
                <div class="acl">
                  <span class="field-title">Extra entries</span>
                  {#if (permsTarget.acl ?? []).length === 0}<span class="muted small">None</span>{/if}
                  {#each permsTarget.acl ?? [] as entry, idx (idx)}
                    <div class="row acl-row">
                      <span>{entry.name} <span class="muted small">{entry.kind}, {aclPermWords(entry.perm)}</span></span>
                      {#if !isReadOnly}<button class="btn sm" type="button" aria-label={`Remove ${entry.kind} ${entry.name}`} onclick={() => removeAclRow(idx)}>Remove</button>{/if}
                    </div>
                  {/each}
                  {#if !isReadOnly}
                    <div class="row acl-add">
                      <select aria-label="Person or group" bind:value={newAclKind}><option value="user">Person</option><option value="group">Group</option></select>
                      <input type="text" aria-label="Name" bind:value={newAclName} placeholder="alice" />
                      <select aria-label="Access" bind:value={newAclPerm}>{#each ACL_PERMS as p (p.value)}<option value={p.value}>{p.label}</option>{/each}</select>
                      <button class="btn sm" type="button" onclick={addAclRow}>Add</button>
                    </div>
                  {/if}
                </div>
                <div class="acl">
                  <span class="field-title">Extra entries for new files and folders</span>
                  {#if (permsTarget.defaultAcl ?? []).length === 0}<span class="muted small">None</span>{/if}
                  {#each permsTarget.defaultAcl ?? [] as entry, idx (idx)}
                    <div class="row acl-row">
                      <span>{entry.name} <span class="muted small">{entry.kind}, {aclPermWords(entry.perm)}</span></span>
                      {#if !isReadOnly}<button class="btn sm" type="button" aria-label={`Remove new-file ${entry.kind} ${entry.name}`} onclick={() => removeDefaultAclRow(idx)}>Remove</button>{/if}
                    </div>
                  {/each}
                  {#if !isReadOnly}
                    <div class="row acl-add">
                      <select aria-label="Person or group for new files" bind:value={newDefAclKind}><option value="user">Person</option><option value="group">Group</option></select>
                      <input type="text" aria-label="Name for new files" bind:value={newDefAclName} placeholder="alice" />
                      <select aria-label="Access for new files" bind:value={newDefAclPerm}>{#each ACL_PERMS as p (p.value)}<option value={p.value}>{p.label}</option>{/each}</select>
                      <button class="btn sm" type="button" onclick={addDefaultAclRow}>Add</button>
                    </div>
                  {/if}
                </div>
              {/if}
            </div>
          </details>

          {#if !isReadOnly}
            <label class="tick"><input type="checkbox" bind:checked={permsRecursive} /><span>Also change everything inside</span></label>
            {#if permsRecursive}
              <label class="tick"><input type="checkbox" bind:checked={permsIncludeHardLinks} /><span>Include files with hard links</span></label>
            {/if}
          {/if}
        </fieldset>

        {#if permsReport}
          <div class="notice {permsReport.failed > 0 ? 'bad' : ''} report">
            <strong>{summarizeFolderPermsReport(permsReport)}</strong>
            {#if (permsReport.failures ?? []).length > 0}
              <ul class="facts small">
                {#each (permsReport.failures ?? []).slice(0, 8) as fl, i (i)}<li><code>{fl.path}</code>: {fl.reason}</li>{/each}
              </ul>
            {/if}
            {#if (permsReport.changes ?? []).length > 0 || (permsReport.skippedPaths ?? []).length > 0}
              <details class="reveal">
                <summary>Show what changes</summary>
                <ul class="facts small">
                  {#each (permsReport.changes ?? []).slice(0, 8) as ch, i (i)}<li><code>{ch.path}</code>: {ch.before} → {ch.after}</li>{/each}
                  {#each (permsReport.skippedPaths ?? []).slice(0, 8) as sk, i (i)}<li>Skipped <code>{sk.path}</code>: {sk.reason}</li>{/each}
                </ul>
              </details>
            {/if}
          </div>
        {/if}

        {#if !isReadOnly}
          <div class="row">
            <button class="btn primary" type="submit" disabled={permsBusy}>{permsBusy ? 'Applying…' : 'Apply'}</button>
            <button class="btn" type="button" disabled={permsBusy} onclick={() => submitPerms(true)}>{permsBusy ? 'Working…' : 'Preview'}</button>
          </div>
        {/if}
      </form>
    {/if}

    <nav class="row crumbs" aria-label="Folder path">
      {#each folderCrumbs as c, idx (c.path)}
        {#if idx > 0}<span class="muted">/</span>{/if}
        <button type="button" class="btn sm" disabled={c.path === folderBrowsePath} onclick={() => browseFolders(c.path)}>{c.label}</button>
      {/each}
      {#if folderBrowsePath}
        <button type="button" class="btn sm" onclick={() => browseFolders(parentFolderPath(folderBrowsePath, folderRoots))}>Up</button>
      {/if}
    </nav>

    {#if folders.length === 0}
      <div class="card empty">
        <strong>{folderBrowsePath ? 'No folders in here' : 'No folders yet'}</strong>
        {#if !isReadOnly}<span class="muted">Make one below.</span>{/if}
      </div>
    {:else}
      <ul class="cards-grid folders">
        {#each folders as f (f.path)}
          <li class="card" data-folder={f.path}>
            <div class="card-top">
              <span class="card-title path">{f.path}</span>
              {#if f.hasAcls}<span class="pills"><span class="badge">Extra entries</span></span>{/if}
            </div>
            <p class="muted small line">{modeWords(f.mode)}, owner {f.owner}, group {f.group}</p>
            <div class="card-acts">
              <button class="btn primary" type="button" onclick={() => openPerms(f.path)}>Permissions</button>
              <button class="btn" type="button" onclick={() => browseFolders(f.path)}>Open</button>
            </div>
          </li>
        {/each}
      </ul>
    {/if}

    {#if !isReadOnly}
      {@const pickedNew = modeChoice(fMode)}
      <form class="card stack" onsubmit={createFolder} use:trackDirty={{ id: 'folder-create', label: 'the new folder' }}>
        <h2>New folder</h2>
        <label class="field">Folder
          <input type="text" bind:value={fPath} oninput={() => (fPathTouched = true)} spellcheck="false" required />
        </label>
        {#if folderRoots.length > 0}<span class="muted small">Inside {folderRoots.join(' or ')}</span>{/if}
        <div class="grid-2">
          <label class="field">Owner (optional)<input type="text" bind:value={fOwner} placeholder="root" /></label>
          <label class="field">Group (optional)<input type="text" bind:value={fGroup} placeholder="users" /></label>
        </div>
        <div>
          <span class="field-title">Who can use it</span>
          <div class="choices">
            {#each MODE_CHOICES as c (c.value)}
              <label class="choice" class:picked={pickedNew === c.value}>
                <input type="radio" name="new-folder-mode" checked={pickedNew === c.value} onchange={() => (fMode = applyModeChoice(fMode, c.value))} />
                <span>{c.label}</span>
              </label>
            {/each}
          </div>
        </div>
        <details class="reveal">
          <summary>Exact mode, {fMode}</summary>
          <label class="field">Mode (octal)<input type="text" bind:value={fMode} spellcheck="false" required /></label>
        </details>
        <div><button class="btn primary" type="submit">Create folder</button></div>
      </form>
    {/if}
  </div>
{/if}

<style>
  .head { margin-bottom: 12px; align-items: center; }
  .head h1 { margin: 0; }
  .head-acts { display: flex; gap: 8px; align-items: center; }
  /* The header menu sits at the right edge, so it opens leftwards. */
  .head-acts :global(.menu) { left: auto; right: 0; }
  h2 { margin: 0; }
  .stack > .reveal { margin-top: 4px; }
  .warn-line { border-color: var(--warn); color: var(--warn); }
  .notice { margin: 0; }
  .limits { display: flex; flex-direction: column; gap: 4px; }
  .line { margin: 0; overflow-wrap: anywhere; }
  .notes { display: flex; flex-direction: column; gap: 3px; overflow-wrap: anywhere; }
  .notes:empty { display: none; }
  .title-block { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
  .addr { display: flex; gap: 8px; align-items: center; justify-content: space-between; }
  .addr code { min-width: 0; user-select: all; }
  .connect { display: grid; grid-template-columns: max-content minmax(0, 1fr) max-content; align-items: center; gap: 6px 10px; }
  .connect code { user-select: all; }
  .reach { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 2px; }
  .gen pre { margin: 0; }
  .choice-text { display: flex; flex-direction: column; gap: 2px; min-width: 0; }

  /* Name and folder side by side on a wide screen. */
  .lead { display: grid; gap: 12px; grid-template-columns: repeat(auto-fit, minmax(min(100%, 280px), 1fr)); align-items: end; }

  .people { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 6px; }
  .person { display: flex; justify-content: space-between; align-items: center; gap: 10px; flex-wrap: wrap; padding: 8px 12px; border: 1px solid var(--border); border-radius: 9px; }
  .person-name { font-weight: 600; overflow-wrap: anywhere; min-width: 0; }
  .seg { display: inline-flex; border: 1px solid var(--border); border-radius: 8px; overflow: hidden; }
  .seg label { display: flex; align-items: center; gap: 4px; padding: 5px 10px; font-size: 12.5px; cursor: pointer; border-left: 1px solid var(--border); }
  .seg label:first-child { border-left: 0; }
  .seg label.picked { background: color-mix(in srgb, var(--accent) 14%, transparent); color: var(--accent); font-weight: 600; }
  .seg input { position: absolute; opacity: 0; width: 1px; height: 1px; }
  .seg label:has(input:focus-visible) { outline: 2px solid var(--accent); outline-offset: -2px; }

  /* The editor's closed sections: a name and what is set, one line each. */
  .sections { display: flex; flex-direction: column; border-top: 1px solid var(--border); }
  .section { border-bottom: 1px solid var(--border); padding: 10px 0; }
  .section > summary { display: flex; gap: 10px; align-items: baseline; flex-wrap: wrap; }
  .section[open] > summary { margin-bottom: 10px; }
  .sec-name { color: var(--text); font-weight: 600; font-size: 14px; }
  .sec-body { padding-left: 2px; }
  .kept { color: var(--warn); }
  .narrow { max-width: 260px; }
  .nfs-client { gap: 8px; }
  .nfs-top { display: flex; gap: 8px; align-items: flex-end; }
  .nfs-top .field { flex: 1 1 auto; min-width: 0; }

  fieldset.plain { border: 0; padding: 0; margin: 0; min-width: 0; }
  .acl { display: flex; flex-direction: column; gap: 6px; }
  .acl-row { justify-content: space-between; flex-wrap: nowrap; }
  .acl-add select { width: auto; }
  .acl-add input { flex: 1 1 120px; min-width: 0; width: auto; }
  .report { display: flex; flex-direction: column; gap: 6px; }
  .crumbs { gap: 4px; }
  .crumbs .btn { overflow-wrap: anywhere; }

  @media (max-width: 520px) {
    .connect { grid-template-columns: minmax(0, 1fr) max-content; row-gap: 2px; }
    .connect .muted { grid-column: 1 / -1; margin-top: 4px; }
    .seg { width: 100%; }
    .seg label { flex: 1 1 auto; justify-content: center; padding: 6px 4px; }
  }
</style>
