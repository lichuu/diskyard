<script lang="ts">
  import DocsLink from '../components/DocsLink.svelte';
  import { untrack } from 'svelte';
  import { api, apiErr, requestError } from '../lib/client';
  import { isReadOnlySession, type SessionLike } from '../lib/access';
  import { quotaToApply, shareChangeMessage } from '../lib/helpers';
  import { answerOrder } from '../lib/latest';
  import { refreshNotices } from '../lib/notices.svelte';
  import { setNoBackup } from '../lib/noBackup.svelte';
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
    type UnraidOwnership,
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
  import { confirmAction, submitOnce, toast } from '../lib/ui.svelte';
  import { clearDirty, confirmDiscard, setDirty, trackDirty } from '../lib/dirty.svelte';
  import { folderBreadcrumbs, parentFolderPath } from '../lib/folderBrowser';
  import { copyText, shareConnectAddresses, splitAddresses } from '../lib/shareConnect';
  import FolderPicker from '../components/FolderPicker.svelte';
  import { DropdownMenu } from 'bits-ui';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import Ellipsis from '@lucide/svelte/icons/ellipsis';
  import { onOutsideTap } from '../lib/outsideTap';
  import CopyIcon from '@lucide/svelte/icons/copy';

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
  let unraidOwnership = $state<UnraidOwnership | null>(null);
  let keepOwnership = $state(false);
  let createOwner = $state(false);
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
  let eNoBackup = $state(false);
  let permWarnings = $state<PermissionWarning[]>([]);
  let pickingFolder = $state(false);
  let editorBaseline = $state('');

  const preservedSettings = $derived(summarizePreservedShareSettings(editingBase));
  const importableReady = $derived(importable.filter(isShareImportable));
  // Each share that loses limits on import needs its own tick first.
  let importAccepted = $state<Record<string, boolean>>({});
  const needsAccept = (imp: ImportableShare) => (imp.restrictions?.length ?? 0) > 0;
  // Keeping Unraid's ownership waits for the account to be confirmed.
  const ownerReady = $derived(
    importSource !== 'unraid' || !keepOwnership || (!!unraidOwnership && !unraidOwnership.problem && (unraidOwnership.userExists || createOwner)),
  );
  const importAllowed = (imp: ImportableShare) => ownerReady && isShareImportable(imp) && (!needsAccept(imp) || !!importAccepted[imp.share.name]);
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

  const loadOrder = answerOrder();
  // The folder whose contents the list shows.
  let listedPath = '';
  async function loadAll(silent = false) {
    if (!silent) {
      err = '';
      loadOrder.forget();
    }
    const newest = loadOrder.ask();
    const browsing = folderBrowsePath;
    const [sessRes, sRes, uRes, fRes, cRes] = await Promise.all([
      api.GET('/api/v1/session').catch(requestError),
      api.GET('/api/v1/shares').catch(requestError),
      api.GET('/api/v1/users').catch(requestError),
      api.GET('/api/v1/folders', browsing ? { params: { query: { path: browsing } } } : {}).catch(requestError),
      api.GET('/api/v1/config').catch(requestError),
    ]);
    if (!newest()) return;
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
    // Another folder may have been opened while this one was being read.
    if (browsing !== folderBrowsePath) return;
    if (fRes.data) {
      listedPath = browsing;
      folders = fRes.data.folders ?? [];
      folderRoots = fRes.data.roots ?? [];
      if (!fPathTouched) {
        fPath = folderBrowsePath ? `${folderBrowsePath}/new-folder` : defaultNewFolderPath(folderRoots);
      }
    } else if (fRes.error && !('response' in fRes)) {
      // No answer at all: stay in the folder the list shows.
      if (!silent || browsing !== listedPath) err = apiErr(fRes.error);
      folderBrowsePath = listedPath;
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

  let importRequest = 0;
  function clearPreview() {
    importRequest++;
    loadingUnraid = false;
    importable = [];
    importAccepted = {};
    unraidUsers = [];
    unraidNotes = [];
    unraidOwnership = null;
    keepOwnership = false;
    createOwner = false;
  }

  async function openImport() {
    if (isReadOnly || importing) return;
    unraidDir = '';
    unraidRoot = '/mnt/user';
    await setImportSource('files', true);
  }

  async function setImportSource(src: 'files' | 'unraid', opening = false) {
    if (isReadOnly || importing || (!opening && importSource === src)) return;
    importSource = src;
    clearPreview();
    err = '';
    if (src === 'unraid') return;
    const request = importRequest;
    const res = await api.GET('/api/v1/shares/import/preview').catch(requestError);
    if (request !== importRequest) return;
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      importable = res.data.importable ?? [];
      showImport = true;
    }
  }

  async function loadUnraidShares() {
    if (isReadOnly || loadingUnraid || !unraidDir.trim()) return;
    err = '';
    clearPreview();
    const request = importRequest;
    loadingUnraid = true;
    try {
      const res = await api.POST('/api/v1/shares/import/unraid/preview', {
        body: { dir: unraidDir.trim(), root: unraidRoot.trim() || undefined },
      }).catch(requestError);
      if (request !== importRequest) return;
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
        return;
      }
      importable = res.data.importable ?? [];
      unraidUsers = res.data.users ?? [];
      unraidNotes = res.data.notes ?? [];
      unraidOwnership = res.data.ownership;
    } finally {
      if (request === importRequest) loadingUnraid = false;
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
          keepOwnership: keepOwnership || undefined,
          createOwner: (keepOwnership && createOwner) || undefined,
        },
      }).catch(requestError);
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
        return null;
      }
      return formatUnraidResultNotices(res.data);
    }
    const res = await api.POST('/api/v1/shares/import', { body: buildImportRequest(ready) }).catch(requestError);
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

  async function closeEditor(): Promise<boolean> {
    if (savingShare || !(await confirmDiscard(['share-editor']))) return false;
    editorOpen = false;
    pickingFolder = false;
    return true;
  }

  async function openNewShare() {
    if (isReadOnly || savingShare || !(await confirmDiscard(['share-editor']))) return;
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
    eUsersText = '';
    eRecycle = true;
    eRetention = 30;
    eTimeMachine = false;
    eTmMaxGB = 0;
    eWinACLs = false;
    eAudit = false;
    ePrevVersions = false;
    eNfs = false;
    eNfsClients = [];
    eNoBackup = false;
    permWarnings = [];
    previewText = '';
    pickingFolder = false;
    editorOpen = true;
    markEditorClean();
  }

  async function openEditShare(sh: Share) {
    if (isReadOnly || savingShare || !(await confirmDiscard(['share-editor']))) return;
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
    eNoBackup = Boolean(state.noBackup);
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
    }).catch(requestError);
    if (res.data && eName === shareName) {
      permWarnings = res.data.warnings ?? [];
    }
  }

  let historyRequest = 0;
  async function openHistory(shareName: string) {
    const request = ++historyRequest;
    historyShare = shareName;
    historyLoading = true;
    historyErr = '';
    const res = await api.GET('/api/v1/shares/{name}/history', {
      params: { path: { name: shareName } },
    }).catch(requestError);
    if (request !== historyRequest) return;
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
    const name = historyShare;
    const request = historyRequest;
    const ok = await confirmAction({
      title: `Put "${name}" back to version ${entry.revision}?`,
      message: `The share goes back to how ${entry.actor || 'admin'} left it on ${entry.createdAt.slice(0, 16).replace('T', ' ')}.`,
      confirmLabel: 'Restore',
      danger: false,
    });
    if (!ok || request !== historyRequest) return;
    rollingBackId = entry.id;
    historyErr = '';
    try {
      const res = await api.POST('/api/v1/shares/{name}/history/{id}/rollback', {
        params: { path: { name, id: entry.id } },
      }).catch(requestError);
      if (res.error) {
        if (request === historyRequest) historyErr = apiErr(res.error);
        toast.err(apiErr(res.error));
      } else {
        msg = `Rolled back share "${name}" to revision ${entry.revision}.`;
        warnings = res.data.warnings ?? [];
        toast.ok(msg);
        await loadAll();
        if (request === historyRequest) await openHistory(name);
      }
    } finally {
      rollingBackId = null;
    }
  }

  function addNfsClient() {
    eNfsClients = [...eNfsClients, { host: '', readOnly: true, squash: 'root', async: false }];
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
        noBackup: eNoBackup,
    };
  }

  function currentDraftShare(): Share {
    const base = editingBase ? $state.snapshot(editingBase) : null;
    return buildDraftShare(editorFields(), base);
  }

  let previewRequest = 0;
  async function previewDraft() {
    const request = ++previewRequest;
    const draft = editorSnapshot();
    err = '';
    const res = await api.POST('/api/v1/shares/preview', { body: currentDraftShare() }).catch(requestError);
    if (request !== previewRequest || !editorOpen || draft !== editorSnapshot()) return;
    if (res.error) {
      previewText = '';
      err = apiErr(res.error);
      toast.err(err);
      return;
    }
    previewText = `# Samba\n${res.data.smbText}\n# NFS\n${res.data.nfsText}`;
  }

  let savingShare = $state(false);
  async function saveShare(e: SubmitEvent) {
    e.preventDefault();
    if (isReadOnly || savingShare) return;
    savingShare = true;
    try {
      await saveDraft();
    } catch (error) {
      err = apiErr(error);
      toast.err(err);
    } finally {
      savingShare = false;
    }
  }

  async function saveDraft() {
    err = '';
    msg = '';
    warnings = [];
    const body = currentDraftShare();
    const quota = quotaToApply(eQuotaGb, editingExisting);
    if (editingBase && editingBase.path !== body.path && !(await confirmShareChange(editingBase, body.path))) return;
    const res = editingExisting
      ? await api.PUT('/api/v1/shares/{name}', { params: { path: { name: editingBase?.name || body.name } }, body }).catch(requestError)
      : await api.POST('/api/v1/shares', { body }).catch(requestError);
    if (res.error) {
      previewText = '';
      err = apiErr(res.error);
      toast.err(err);
      return;
    }
    warnings = res.data.warnings ?? [];
    if (quota !== null) {
      const qRes = await api.POST('/api/v1/shares/{name}/quota', {
        params: { path: { name: body.name } },
        body: { quotaGb: quota },
      }).catch(requestError);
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
    if (Boolean(editingBase?.noBackup) !== Boolean(body.noBackup)) void refreshNotices(true);
    // The share just made opens, so its address is right there to copy.
    if (!editingExisting) openShares = { ...openShares, [body.name]: true };
    await loadAll();
  }

  async function confirmShareChange(sh: Share, nextPath?: string) {
    if (!sh.id || !sh.revision) {
      toast.err('Refresh shares before changing this share.');
      return false;
    }
    const jobs = await api.GET('/api/v1/jobs').catch(requestError);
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

  async function toggleNoBackup(sh: Share) {
    if (isReadOnly) return;
    const failed = await setNoBackup(sh, !sh.noBackup);
    if (failed) {
      err = failed;
      return;
    }
    await loadAll();
  }

  async function removeShare(sh: Share) {
    if (isReadOnly) return;
    if (!(await confirmShareChange(sh)) || !sh.id || !sh.revision) return;
    const res = await api.DELETE('/api/v1/shares/{name}', {
      params: { path: { name: sh.name }, query: { revision: sh.revision, id: sh.id } },
    }).catch(requestError);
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
    const res = await api.POST('/api/v1/users', { body: { name: uName.trim(), password: uPass } }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `User "${uName.trim()}" created.`;
      toast.ok(msg);
      uName = '';
      uPass = '';
      clearDirty('share-user-create');
      showAddUser = false;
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
    }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Password updated for "${target}".`;
      toast.ok(msg);
      // Another user's form may be open by now.
      if (resetTarget === target) {
        resetTarget = '';
        resetPass = '';
      }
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
    const res = await api.DELETE('/api/v1/users/{name}', { params: { path: { name } } }).catch(requestError);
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
    }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Linked "${target}" to ${res.data.email || email}.`;
      toast.ok(msg);
      if (linkTarget === target) {
        linkTarget = '';
        linkEmail = '';
      }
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
    }).catch(requestError);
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
    const res = await api.POST('/api/v1/folders', { body }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Folder "${body.path}" created.`;
      toast.ok(msg);
      clearDirty('folder-create');
      fPathTouched = false;
      showNewFolder = false;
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
    return JSON.stringify([permsTarget, permsRecursive, permsIncludeHardLinks, newAclName, newDefAclName]);
  }
  let permsBaseline = $state('');

  async function closePerms(): Promise<boolean> {
    if (permsBusy || !(await confirmDiscard(['folder-perms']))) return false;
    permsTarget = null;
    permsInitial = null;
    permsReport = null;
    return true;
  }

  let permsRequest = 0;
  async function openPerms(path: string) {
    if (!(await closePerms())) return;
    const request = ++permsRequest;
    newAclName = newDefAclName = '';
    newAclKind = newDefAclKind = 'user';
    newAclPerm = newDefAclPerm = 'rwx';
    err = '';
    permsRecursive = false;
    permsIncludeHardLinks = false;
    const res = await api.GET('/api/v1/folders/perms', { params: { query: { path } } }).catch(requestError);
    if (request !== permsRequest) return;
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
      const res = await api.PUT('/api/v1/folders/perms', { body }).catch(requestError);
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
            }).catch(requestError);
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

  // ---- Rows: one line per share, user and folder; details when opened. ----
  type MenuEntry = { label: string; run: () => unknown; danger?: boolean };

  let openShares = $state<Record<string, boolean>>({});
  let openUsers = $state<Record<string, boolean>>({});
  let showGenerated = $state(false);
  let showAddUser = $state(false);
  let showNewFolder = $state(false);

  // The editor and the history of an existing share open inside its row; a
  // new share (or one that has gone from the list) gets a panel at the top.
  const editorInRow = $derived(
    editorOpen && editingExisting && editingBase && shares.some((s) => s.name === editingBase?.name) ? editingBase.name : '',
  );
  const historyInRow = $derived(historyShare && shares.some((s) => s.name === historyShare) ? historyShare : '');
  const permsInRow = $derived(permsTarget && folders.some((f) => f.path === permsTarget?.path) ? permsTarget.path : '');

  const shareIsOpen = (name: string) => !!openShares[name] || editorInRow === name || historyInRow === name;
  const userIsOpen = (name: string) => !!openUsers[name] || resetTarget === name || linkTarget === name;

  // A click on the row's line toggles it, unless it landed on a control or
  // ended a text selection (copying a path should not close the row).
  function lineClick(e: MouseEvent, toggle: () => unknown) {
    const target = e.target as Element | null;
    if (target?.closest('button, a, input, select, textarea, label, summary, [role="menuitem"]')) return;
    if (window.getSelection()?.toString()) return;
    void toggle();
  }

  async function toggleShare(name: string) {
    if (!shareIsOpen(name)) {
      openShares = { ...openShares, [name]: true };
      return;
    }
    if (editorInRow === name && !(await closeEditor())) return;
    if (historyInRow === name) closeHistory();
    openShares = { ...openShares, [name]: false };
  }

  async function toggleUser(name: string) {
    if (!userIsOpen(name)) {
      openUsers = { ...openUsers, [name]: true };
      return;
    }
    if (resetTarget === name || linkTarget === name) {
      if (!(await confirmDiscard(['share-user-password', 'share-user-link']))) return;
      resetTarget = '';
      linkTarget = '';
    }
    openUsers = { ...openUsers, [name]: false };
  }

  // A folder's row opens on its permissions.
  async function toggleFolder(path: string) {
    if (permsTarget?.path === path) await closePerms();
    else await openPerms(path);
  }

  function closeHistory() {
    historyRequest++;
    historyShare = '';
    historyEntries = [];
    historyErr = '';
  }

  function startPasswordReset(name: string) {
    linkTarget = '';
    resetTarget = name;
    resetPass = '';
  }

  function startEmailLink(u: ShareUser) {
    resetTarget = '';
    linkTarget = u.name;
    linkEmail = u.linkedEmail || '';
  }

  const shareProtocols = (sh: Share) =>
    [sh.smb.enabled ? 'SMB' : '', sh.nfs.enabled ? 'NFS' : ''].filter(Boolean).join(', ');

  // Who can use a share, in full: the access choice, then the people.
  function shareWho(sh: Share): string {
    if (!sh.smb.enabled) return '';
    const people = namedPeopleLine(sh.smb.users);
    if (sh.smb.access === 'secure') return people ? `Everyone can read. ${people}.` : 'Everyone can read. Nobody can write.';
    if (sh.smb.access === 'private') return people ? `${people}. Nobody else.` : 'Nobody is named yet.';
    if (sh.smb.access === 'public') return 'Everyone can read and write.';
    if (sh.smb.access === 'readonly') return 'Everyone can read.';
    return accessPill(sh.smb.access);
  }

  function nfsWho(sh: Share): string {
    const clients = sh.nfs.clients ?? [];
    if (clients.length === 0) return 'None';
    return clients.map((c) => `${c.host} (${c.readOnly ? 'read only' : 'read and write'})`).join(', ');
  }

  function shareMenu(sh: Share): MenuEntry[] {
    if (isReadOnly) return [{ label: 'History', run: () => openHistory(sh.name) }];
    return [
      { label: 'Edit', run: () => openEditShare(sh) },
      { label: 'History', run: () => openHistory(sh.name) },
      { label: sh.noBackup ? 'Needs a backup' : 'No backup needed', run: () => toggleNoBackup(sh) },
      { label: 'Delete', run: () => removeShare(sh), danger: true },
    ];
  }

  function userMenu(u: ShareUser): MenuEntry[] {
    return [
      { label: 'Set password', run: () => startPasswordReset(u.name) },
      { label: u.linkedEmail ? 'Change email' : 'Link email', run: () => startEmailLink(u) },
      ...(u.linkedEmail ? [{ label: 'Unlink email', run: () => unlinkUser(u.name, u.linkedEmail) }] : []),
      { label: 'Delete', run: () => removeUser(u.name), danger: true },
    ];
  }

  function folderMenu(f: FolderEntry): MenuEntry[] {
    return [
      { label: 'Open folder', run: () => browseFolders(f.path) },
      { label: permsTarget?.path === f.path ? 'Close permissions' : 'Permissions', run: () => toggleFolder(f.path) },
    ];
  }

  const headMenu = $derived<MenuEntry[]>([
    ...(subtab === 'shares' && !isReadOnly ? [{ label: 'Import existing shares', run: openImport }] : []),
    ...(subtab === 'shares'
      ? [{ label: showGenerated ? 'Hide the generated Samba and NFS files' : 'Show the generated Samba and NFS files', run: () => (showGenerated = !showGenerated) }]
      : []),
    { label: 'Refresh', run: () => loadAll(false) },
  ]);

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

  /** The label of the open menu; each menu on the page has its own. */
  let openMenu = $state('');
  $effect(() => {
    if (openMenu) return onOutsideTap(() => (openMenu = ''));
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

{#snippet menu(items: MenuEntry[], label: string, text = '')}
  <DropdownMenu.Root bind:open={() => openMenu === label, (v) => { if (v) openMenu = label; else if (openMenu === label) openMenu = ''; }}>
    <DropdownMenu.Trigger class={text ? 'btn' : 'icon-btn'} aria-label={text ? undefined : label}>
      {#if text}{text}{:else}<Ellipsis size={16} strokeWidth={1.75} aria-hidden="true" />{/if}
    </DropdownMenu.Trigger>
    <DropdownMenu.Portal>
      <DropdownMenu.Content class="menu" align="end" sideOffset={4} collisionPadding={8} aria-label={label}>
        {#each items as it, i (it.label)}
          {#if it.danger && i > 0}<DropdownMenu.Separator class="menu-sep" />{/if}
          <!-- The menu closes and hands focus back first, so a dialog the item opens keeps it. -->
          <DropdownMenu.Item class={it.danger ? 'menu-item danger' : 'menu-item'} onSelect={() => setTimeout(() => void it.run(), 0)}>{it.label}</DropdownMenu.Item>
        {/each}
      </DropdownMenu.Content>
    </DropdownMenu.Portal>
  </DropdownMenu.Root>
{/snippet}

{#snippet toggle(open: boolean, controls: string, label: string, onToggle: () => unknown)}
  <button class="row-toggle" type="button" aria-expanded={open} aria-controls={controls} aria-label={label} onclick={() => void onToggle()}>
    <ChevronRight size={16} strokeWidth={1.75} aria-hidden="true" />
  </button>
{/snippet}

{#snippet shareEditor(inRow: boolean)}
  <form class={['stack editor', { card: !inRow, panel: !inRow, inset: inRow }]} onsubmit={saveShare} inert={savingShare} aria-label={editingExisting ? `Edit ${eName}` : 'New share'}>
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

    <label class="tick"><input type="checkbox" bind:checked={eSmbEnabled} /><span>SMB</span></label>
    {#if eSmbEnabled}
      <div>
        <span class="field-title">Who can use it</span>
        <div class="choices">
          {#each ACCESS_CHOICES as c (c.value)}
            <label class={['choice', { picked: eAccess === c.value }]}>
              <input type="radio" name="share-access" value={c.value} bind:group={eAccess} />
              <span>{c.label}</span>
            </label>
          {/each}
        </div>
      </div>

      {#if userScoped}
        <div>
          <span class="field-title">People</span>
          {#if people.length === 0}
            <p class="empty-line"><span class="muted">No share users.</span> <button type="button" class="btn sm" onclick={() => selectSubtab('users')}>Share users</button></p>
          {:else}
            <ul class="people">
              {#each people as p (p.name)}
                <li class="person">
                  <span class="person-name">{p.name}</span>
                  <span class="seg" role="radiogroup" aria-label={`Access for ${p.name}`}>
                    {#each personOptions(p.perm, eAccess) as o (o.value)}
                      <label class={{ picked: p.perm === o.value }}>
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
    {/if}

    <div class="sections">
      {#if eSmbEnabled}
        <details class="reveal section">
          <summary><span class="sec-name">Recycle bin</span><span class="muted small">{recycleSummary(eRecycle, eRetention, eTimeMachine)}</span></summary>
          <div class="stack sec-body">
            <label class="tick"><input type="checkbox" bind:checked={eRecycle} disabled={eTimeMachine} /><span>Keep deleted files in a recycle bin</span></label>
            {#if eRecycle && !eTimeMachine}
              <label class="field narrow">Empty after<span class="with-unit"><input type="number" bind:value={eRetention} min="0" /><span>days</span></span></label>
            {/if}
          </div>
        </details>

        <details class="reveal section">
          <summary><span class="sec-name">Apple Time Machine</span><span class="muted small">{timeMachineSummary(eTimeMachine, eTmMaxGB)}</span></summary>
          <div class="stack sec-body">
            <label class="tick"><input type="checkbox" bind:checked={eTimeMachine} /><span>Macs can back up here</span></label>
            {#if eTimeMachine}
              <label class="field narrow">Size limit<span class="with-unit"><input type="number" bind:value={eTmMaxGB} min="0" /><span>GB</span></span></label>
            {/if}
          </div>
        </details>
      {/if}

      <details class="reveal section">
        <summary><span class="sec-name">NFS</span><span class="muted small">{nfsSummary(eNfs, eNfsClients, editingBase?.nfs.fsid)}</span></summary>
        <div class="stack sec-body">
          <label class="tick">
            <input type="checkbox" bind:checked={eNfs} onchange={(event) => { if (event.currentTarget.checked && !eNfsClients.length) addNfsClient(); }} />
            <span>Export over NFS</span>
          </label>
          {#if eNfs}
            {#each eNfsClients as cl, idx (idx)}
              <div class="nfs-client">
                <div class="nfs-top">
                  <label class="field">Host or network<input type="text" bind:value={cl.host} placeholder="192.0.2.0/24" required /></label>
                  <button type="button" class="btn sm" aria-label={`Remove ${cl.host || 'this computer'}`} onclick={() => removeNfsClient(idx)}>Remove</button>
                </div>
                <div class="row-opts">
                  <label class="tick"><input type="checkbox" bind:checked={cl.readOnly} /><span>Read only</span></label>
                  <label class="tick"><input type="checkbox" bind:checked={cl.async} /><span>Async</span></label>
                </div>
                <label class="field">Squash
                  <select bind:value={cl.squash}>
                    <option value="root">root_squash</option>
                    <option value="none">no_root_squash</option>
                    <option value="all">all_squash</option>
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
          <span class={['muted small', { kept: preservedSettings.length > 0 }]}>
            {advancedSummary({ smbEnabled: eSmbEnabled, browseable: eBrowseable, windowsAcls: eWinACLs, previousVersions: ePrevVersions, audit: eAudit, comment: eComment, quotaGb: eQuotaGb, access: eAccess, usersText: eUsersText, noBackup: eNoBackup }, preservedSettings)}
          </span>
        </summary>
        <div class="stack sec-body">
          {#if eSmbEnabled}
            <label class="tick"><input type="checkbox" bind:checked={eBrowseable} /><span>Browseable</span></label>
            <label class="tick"><input type="checkbox" bind:checked={eWinACLs} /><span>Windows ACLs</span></label>
            <label class="tick"><input type="checkbox" bind:checked={ePrevVersions} disabled={eTimeMachine} /><span>Previous versions</span></label>
            <label class="tick"><input type="checkbox" bind:checked={eAudit} /><span>Audit log</span></label>
            {#if userScoped}
              <label class="field">Access as text<input type="text" bind:value={eUsersText} placeholder="alice:rw, bob:ro" spellcheck="false" /></label>
            {/if}
          {/if}
          <div class="grid-2">
            <label class="field">Description<input type="text" bind:value={eComment} /></label>
            <label class="field">Size limit<span class="with-unit"><input type="number" bind:value={eQuotaGb} min="0" step="1" placeholder={editingExisting ? 'unchanged' : 'none'} /><span>GB</span></span></label>
          </div>
          <label class="tick"><input type="checkbox" bind:checked={eNoBackup} /><span>No backup needed</span></label>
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
    <div class="acts">
      <button class="btn primary" type="submit">{editingExisting ? 'Save changes' : 'Create share'}</button>
      <button class="btn" type="button" onclick={closeEditor}>Cancel</button>
    </div>
  </form>
{/snippet}

{#snippet history(inRow: boolean)}
  <section class={['stack history', { card: !inRow, panel: !inRow, inset: inRow }]} aria-label={`History of ${historyShare}`}>
    <div class="between">
      <h2>History of {historyShare}</h2>
      <div class="acts">
        <button class="btn sm" type="button" onclick={() => openHistory(historyShare)} disabled={historyLoading}>Refresh</button>
        <button class="btn sm" type="button" onclick={closeHistory}>Close</button>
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
{/snippet}

{#snippet permsForm(inRow: boolean)}
  {#if permsTarget}
    {const pickedMode = $derived(modeChoice(permsTarget.mode))}
    {const extraCount = $derived((permsTarget.acl ?? []).length + (permsTarget.defaultAcl ?? []).length)}
    <form class={['stack perms', { card: !inRow, panel: !inRow, inset: inRow }]} onsubmit={savePerms} aria-label={`Permissions for ${permsTarget.path}`}>
      {#if !inRow}
        <div class="between">
          <h2>Permissions for <span class="path">{permsTarget.path}</span></h2>
          <button class="btn sm" type="button" onclick={closePerms}>Close</button>
        </div>
      {/if}
      <fieldset class="stack plain" disabled={isReadOnly || permsBusy}>
        <div class="grid-2">
          <label class="field">Owner<input type="text" bind:value={permsTarget.owner} /></label>
          <label class="field">Group<input type="text" bind:value={permsTarget.group} /></label>
        </div>
        <div>
          <span class="field-title">Who can use it</span>
          <div class="choices">
            {#each MODE_CHOICES as c (c.value)}
              <label class={['choice', { picked: pickedMode === c.value }]}>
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
          <summary>Mode {permsTarget.mode}{extraCount > 0 ? `, ${extraCount} ACL entr${extraCount === 1 ? 'y' : 'ies'}` : ''}</summary>
          <div class="stack">
            <div class="grid-2">
              <label class="field">Mode<input type="text" bind:value={permsTarget.mode} spellcheck="false" /></label>
              {#if permsTarget.aclSupport}
                <label class="field">ACL mask<input type="text" bind:value={permsTarget.mask} placeholder="auto" spellcheck="false" /></label>
              {/if}
            </div>
            {#if !permsTarget.aclSupport}
              <p class="muted small">No ACL support on this filesystem.</p>
            {:else}
              <div class="acl">
                <span class="field-title">ACL entries</span>
                {#if (permsTarget.acl ?? []).length === 0}<span class="muted small">None</span>{/if}
                {#each permsTarget.acl ?? [] as entry, idx (idx)}
                  <div class="acl-row">
                    <span>{entry.name} <span class="muted small">{entry.kind}, {aclPermWords(entry.perm)}</span></span>
                    {#if !isReadOnly}<button class="btn sm" type="button" aria-label={`Remove ${entry.kind} ${entry.name}`} onclick={() => removeAclRow(idx)}>Remove</button>{/if}
                  </div>
                {/each}
                {#if !isReadOnly}
                  <div class="acl-add">
                    <select aria-label="Person or group" bind:value={newAclKind}><option value="user">Person</option><option value="group">Group</option></select>
                    <input type="text" aria-label="Name" bind:value={newAclName} placeholder="alice" />
                    <select aria-label="Access" bind:value={newAclPerm}>{#each ACL_PERMS as p (p.value)}<option value={p.value}>{p.label}</option>{/each}</select>
                    <button class="btn sm" type="button" onclick={addAclRow}>Add</button>
                  </div>
                {/if}
              </div>
              <div class="acl">
                <span class="field-title">Default ACL entries</span>
                {#if (permsTarget.defaultAcl ?? []).length === 0}<span class="muted small">None</span>{/if}
                {#each permsTarget.defaultAcl ?? [] as entry, idx (idx)}
                  <div class="acl-row">
                    <span>{entry.name} <span class="muted small">{entry.kind}, {aclPermWords(entry.perm)}</span></span>
                    {#if !isReadOnly}<button class="btn sm" type="button" aria-label={`Remove new-file ${entry.kind} ${entry.name}`} onclick={() => removeDefaultAclRow(idx)}>Remove</button>{/if}
                  </div>
                {/each}
                {#if !isReadOnly}
                  <div class="acl-add">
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
          <label class="tick"><input type="checkbox" bind:checked={permsRecursive} /><span>Recursive</span></label>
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
        <div class="acts">
          <button class="btn primary" type="submit" disabled={permsBusy}>{permsBusy ? 'Applying…' : 'Apply'}</button>
          <button class="btn" type="button" disabled={permsBusy} onclick={() => submitPerms(true)}>{permsBusy ? 'Working…' : 'Preview'}</button>
          {#if inRow}<button class="btn" type="button" disabled={permsBusy} onclick={closePerms}>Cancel</button>{/if}
        </div>
      {/if}
    </form>
  {/if}
{/snippet}

<div class="page-head head">
  <h1>Shares</h1>
  <div class="head-acts">
    {#if !isReadOnly}
      {#if subtab === 'shares'}
        {#if !editorOpen}<button class="btn primary" type="button" onclick={openNewShare}>New share</button>{/if}
      {:else if subtab === 'users'}
        {#if !showAddUser}<button class="btn primary" type="button" onclick={() => (showAddUser = true)}>Add user</button>{/if}
      {:else if !showNewFolder}
        <button class="btn primary" type="button" onclick={() => (showNewFolder = true)}>New folder</button>
      {/if}
    {/if}
    {@render menu(headMenu, 'More', 'More')}
    <DocsLink section="shares" label="Shares" />
  </div>
</div>

<div class="subtabs">
  <button class="subtab {subtab === 'shares' ? 'active' : ''}" onclick={() => selectSubtab('shares')}>Shares ({shares.length})</button>
  <button class="subtab {subtab === 'users' ? 'active' : ''}" onclick={() => selectSubtab('users')}>Share users ({users.length})</button>
  <button class="subtab {subtab === 'folders' ? 'active' : ''}" onclick={() => selectSubtab('folders')}>Folders</button>
</div>

{#if err && !(subtab === 'shares' && editorOpen)}<div class="notice bad" role="alert">{err}</div>{/if}
{#each warnings as w}<div class="notice warn-line">{w}</div>{/each}

{#if subtab === 'shares'}
  <div class="stack">
    {#if showImport && !isReadOnly}
      <section class="card stack panel" aria-label="Import existing shares">
        <div class="between">
          <h2>Import existing shares</h2>
          <div class="acts">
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
            <button class="btn sm" type="button" disabled={importing} onclick={() => { clearPreview(); showImport = false; }}>Close</button>
          </div>
        </div>
        <div class="acts" role="group" aria-label="Import source">
          <button class="btn sm {importSource === 'files' ? 'primary' : ''}" type="button" onclick={() => setImportSource('files')}>Samba and NFS files</button>
          <button class="btn sm {importSource === 'unraid' ? 'primary' : ''}" type="button" onclick={() => setImportSource('unraid')}>Unraid</button>
        </div>
        {#if importSource === 'unraid'}
          <div class="lead">
            <div class="with-browse">
              <label class="field">Unraid config folder<input type="text" bind:value={unraidDir} oninput={clearPreview} placeholder="/boot/config" autocomplete="off" spellcheck="false" /></label>
              <button type="button" class="btn" aria-expanded={pickingUnraidFolder} onclick={() => (pickingUnraidFolder = !pickingUnraidFolder)}>Browse</button>
            </div>
            <label class="field">Share root<input type="text" bind:value={unraidRoot} oninput={clearPreview} placeholder="/mnt/user" autocomplete="off" spellcheck="false" /></label>
          </div>
          {#if pickingUnraidFolder}
            <FolderPicker
              roots={folderRoots}
              currentPath={unraidDir}
              onSelect={(p) => { clearPreview(); unraidDir = p; pickingUnraidFolder = false; }}
              onClose={() => (pickingUnraidFolder = false)}
            />
          {/if}
          <div class="acts">
            <button class="btn primary sm" type="button" disabled={loadingUnraid || !unraidDir.trim()} onclick={loadUnraidShares}>{loadingUnraid ? 'Loading…' : 'Load shares'}</button>
          </div>
          {#each unraidNotes as n}<div class="notice">{n}</div>{/each}
          {#if unraidUsers.length > 0}
            <p class="muted small">Share users: {unraidUsers.map((u) => u.exists ? `${u.name} (exists)` : u.hasPassword ? `${u.name} (password kept)` : `${u.name} (needs a password)`).join(', ')}</p>
          {/if}
          {#if unraidOwnership && importable.some((imp) => imp.share.smb.enabled && !imp.unsupported)}
            <div class="stack" role="group" aria-label="New files over SMB">
              <label class="tick">
                <input type="checkbox" bind:checked={keepOwnership} disabled={!!unraidOwnership.problem} />
                <span>Keep Unraid ownership</span>
              </label>
              <p class="small">New files over SMB: <span data-testid="new-files-owner">{newFilesOwner(unraidOwnership, keepOwnership)}</span></p>
              {#if unraidOwnership.problem}
                <div class="notice">Unraid ownership: {unraidOwnership.problem}</div>
              {:else if keepOwnership}
                {#if !unraidOwnership.userExists}
                  <label class="tick">
                    <input type="checkbox" bind:checked={createOwner} />
                    <span>Create account {unraidOwnership.user} ({unraidOwnership.uid})</span>
                  </label>
                {/if}
                {#if unraidOwnership.unwritable && unraidOwnership.unwritable.length > 0}
                  <div class="notice">Not writable by {unraidOwnership.uid}:{unraidOwnership.gid}: {unraidOwnership.unwritable.join(', ')}</div>
                {/if}
              {/if}
            </div>
          {/if}
        {/if}
        {#if importable.length === 0}
          {#if importSource === 'files'}<p class="muted">Nothing to import.</p>{/if}
        {:else}
          <ul class="rows import-list">
            {#each importable as imp (imp.share.name)}
              <li class="row" data-import={imp.share.name}>
                <div class="row-line">
                  <span class="row-title">{imp.share.name}</span>
                  <span class="row-cell path muted">{imp.share.path ?? ''}</span>
                  <span class="row-end">
                    {#if imp.unsupported}
                      <span class="badge bad">Can't import</span>
                    {:else}
                      {#if needsAccept(imp)}<span class="badge warn">Loses limits</span>{/if}
                      <button class="btn primary sm" type="button" disabled={importing || !importAllowed(imp)} onclick={() => doImport([imp])}>Import</button>
                    {/if}
                  </span>
                </div>
                <div class="import-detail">
                  {#if imp.unsupported}
                    <p class="muted small">{imp.unsupported}</p>
                  {/if}
                  {#if needsAccept(imp)}
                    <div class="limits">
                      <strong>Will lose these limits</strong>
                      <ul class="facts small">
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
                  {/if}
                </div>
              </li>
            {/each}
          </ul>
        {/if}
      </section>
    {/if}

    {#if editorOpen && !isReadOnly && !editorInRow}{@render shareEditor(false)}{/if}
    {#if historyShare && !historyInRow}{@render history(false)}{/if}

    {#if showGenerated}
      <section class="card stack panel" aria-label="Generated Samba and NFS files">
        <div class="between">
          <h2>Generated Samba and NFS files</h2>
          <button class="btn sm" type="button" onclick={() => (showGenerated = false)}>Close</button>
        </div>
        <div class="grid-2 gen">
          <div><span class="field-title">Samba</span><pre>{smbText}</pre></div>
          <div><span class="field-title">NFS</span><pre>{nfsText}</pre></div>
        </div>
      </section>
    {/if}

    {#if shares.length === 0}
      <p class="muted">No shares.</p>
    {:else}
      <div class="list share-list">
        <ul class="rows">
          {#each shares as sh, idx (sh.name)}
            {const open = $derived(shareIsOpen(sh.name))}
            {const detailId = $derived(`share-detail-${idx}`)}
            {const protocols = $derived(shareProtocols(sh))}
            <li class={['row', { open }]} data-share={sh.name}>
              <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions (the toggle button is the keyboard way in) -->
              <div class="row-line" onclick={(e) => lineClick(e, () => toggleShare(sh.name))}>
                {@render toggle(open, detailId, `${open ? 'Close' : 'Open'} ${sh.name}`, () => toggleShare(sh.name))}
                <span class="row-title">{sh.name}</span>
                <span class="row-cell path muted">{sh.path}</span>
                <span class="row-cell">{sh.smb.enabled ? accessPill(sh.smb.access) : sh.nfs.enabled ? 'NFS hosts' : ''}</span>
                <span class="row-cell muted proto">{protocols}</span>
                <span class="row-end">
                  {#if !sh.smb.enabled && !sh.nfs.enabled}<span class="badge warn">Not shared</span>{/if}
                  {#if hasShareRestrictions(sh)}<span class="badge warn">Extra limits</span>{/if}
                  {@render menu(shareMenu(sh), `Actions for ${sh.name}`)}
                </span>
              </div>
              {#if open}
                <div class="row-detail" id={detailId}>
                  {#if editorInRow === sh.name}
                    {@render shareEditor(true)}
                  {:else}
                    {const addrs = $derived(splitAddresses(shareConnectAddresses(sh, connectHost), userAgent))}
                    {const extras = $derived(shareExtras(sh))}
                    {const kept = $derived(summarizePreservedShareSettings(sh))}
                    {#if sh.comment}<p class="desc">{sh.comment}</p>{/if}
                    <dl class="facts-grid">
                      {#if addrs.main}
                        {const main = $derived(addrs.main)}
                        {#each [main, ...addrs.others] as a (a.id)}
                          <dt>{a.label}</dt>
                          <dd class="addr"><code class="path">{a.address}</code></dd>
                          <dd class="addr-copy">
                            <button class="btn sm copy" type="button" aria-label={`Copy ${a.label} address for ${sh.name}`} onclick={() => copyAddress(a.address)}>
                              <CopyIcon size={13} strokeWidth={1.75} aria-hidden="true" />Copy
                            </button>
                          </dd>
                        {/each}
                      {:else}
                        <dt>Address</dt>
                        <dd class="muted">None</dd>
                      {/if}
                      {#if sh.smb.enabled}
                        <dt>Who</dt>
                        <dd>{shareWho(sh)}</dd>
                      {/if}
                      {#if sh.nfs.enabled}
                        <dt>NFS hosts</dt>
                        <dd>{nfsWho(sh)}</dd>
                      {/if}
                      {#if extras.length > 0}
                        <dt>Extras</dt>
                        <dd>{extras.join(', ')}</dd>
                      {/if}
                      {#if kept.length > 0}
                        <dt>Kept as set</dt>
                        <dd class={{ 'warn-text': hasShareRestrictions(sh) }}>{kept.join('; ')}</dd>
                      {/if}
                    </dl>
                    {#if historyInRow === sh.name}{@render history(true)}{/if}
                  {/if}
                </div>
              {/if}
            </li>
          {/each}
        </ul>
      </div>
    {/if}
  </div>
{:else if subtab === 'users'}
  <div class="stack">
    {#if showAddUser && !isReadOnly}
      <form class="card stack panel" onsubmit={submitOnce(createUser)} {@attach trackDirty({ id: 'share-user-create', label: 'the new share user', onDiscard: () => { showAddUser = false; } })}>
        <div class="between">
          <h2>Add a share user</h2>
          <button class="btn sm" type="button" onclick={async () => { if (await confirmDiscard(['share-user-create'])) showAddUser = false; }}>Close</button>
        </div>
        <div class="grid-2">
          <label class="field">Name<input type="text" bind:value={uName} placeholder="scanner" autocomplete="off" required /></label>
          <label class="field">Password<input type="password" bind:value={uPass} minlength="8" autocomplete="new-password" required /></label>
        </div>
        <div><button class="btn primary" type="submit">Add user</button></div>
      </form>
    {/if}

    {#if users.length === 0}
      <p class="muted">No share users.</p>
    {:else}
      <div class="list user-list">
        <ul class="rows">
          {#each users as u, idx (u.name)}
            {const named = $derived(shares.filter((s) => s.smb.enabled && isShareAccessUserScoped(s.smb.access) && s.smb.users && u.name in s.smb.users))}
            {const open = $derived(userIsOpen(u.name))}
            {const detailId = $derived(`user-detail-${idx}`)}
            <li class={['row', { open }]} data-user={u.name}>
              <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions (the toggle button is the keyboard way in) -->
              <div class="row-line" onclick={(e) => lineClick(e, () => toggleUser(u.name))}>
                {@render toggle(open, detailId, `${open ? 'Close' : 'Open'} ${u.name}`, () => toggleUser(u.name))}
                <span class="row-title">{u.name}</span>
                <span class="row-cell">{named.map((s) => s.name).join(', ')}</span>
                <span class="row-cell muted">{u.linkedEmail ?? ''}</span>
                <span class="row-end">
                  {#if !u.managed}<span class="badge">System account</span>{/if}
                  {#if !isReadOnly}{@render menu(userMenu(u), `Actions for ${u.name}`)}{/if}
                </span>
              </div>
              {#if open}
                <div class="row-detail" id={detailId}>
                  <dl class="facts-grid">
                    <dt>Shares</dt>
                    <dd class={{ muted: named.length === 0 }}>{named.length > 0 ? named.map((s) => `${s.name} (${permWords(s.smb.users?.[u.name] ?? '')})`).join(', ') : 'None'}</dd>
                    {#if u.linkedEmail}
                      <dt>SSO email</dt>
                      <dd>{u.linkedEmail}</dd>
                    {/if}
                  </dl>
                  {#if !isReadOnly && resetTarget === u.name}
                    <form class="stack inset" onsubmit={submitOnce(resetUserPassword)} {@attach trackDirty({ id: 'share-user-password', label: 'the share user password', onDiscard: () => { resetTarget = ''; } })}>
                      <label class="field narrow">New password<input type="password" bind:value={resetPass} minlength="8" autocomplete="new-password" required /></label>
                      <div class="acts">
                        <button class="btn primary sm" type="submit">Save password</button>
                        <button class="btn sm" type="button" onclick={() => (resetTarget = '')}>Cancel</button>
                      </div>
                    </form>
                  {:else if !isReadOnly && linkTarget === u.name}
                    <form class="stack inset" onsubmit={submitOnce(saveUserLink)} {@attach trackDirty({ id: 'share-user-link', label: 'the SSO email link', onDiscard: () => { linkTarget = ''; } })}>
                      <label class="field narrow">SSO email<input type="text" bind:value={linkEmail} placeholder="alice@example.com" required /></label>
                      <div class="acts">
                        <button class="btn primary sm" type="submit">Save email</button>
                        <button class="btn sm" type="button" onclick={() => { linkTarget = ''; linkEmail = ''; }}>Cancel</button>
                      </div>
                    </form>
                  {/if}
                </div>
              {/if}
            </li>
          {/each}
        </ul>
      </div>
    {/if}
  </div>
{:else}
  <div class="stack">
    {#if showNewFolder && !isReadOnly}
      {const pickedNew = $derived(modeChoice(fMode))}
      <form class="card stack panel" onsubmit={submitOnce(createFolder)} {@attach trackDirty({ id: 'folder-create', label: 'the new folder', onDiscard: () => { showNewFolder = false; } })}>
        <div class="between">
          <h2>New folder</h2>
          <button class="btn sm" type="button" onclick={async () => { if (await confirmDiscard(['folder-create'])) showNewFolder = false; }}>Close</button>
        </div>
        <label class="field">Folder
          <input type="text" bind:value={fPath} oninput={() => (fPathTouched = true)} spellcheck="false" required />
        </label>
        <div class="grid-2">
          <label class="field">Owner<input type="text" bind:value={fOwner} placeholder="root" /></label>
          <label class="field">Group<input type="text" bind:value={fGroup} placeholder="users" /></label>
        </div>
        <div>
          <span class="field-title">Who can use it</span>
          <div class="choices">
            {#each MODE_CHOICES as c (c.value)}
              <label class={['choice', { picked: pickedNew === c.value }]}>
                <input type="radio" name="new-folder-mode" checked={pickedNew === c.value} onchange={() => (fMode = applyModeChoice(fMode, c.value))} />
                <span>{c.label}</span>
              </label>
            {/each}
          </div>
        </div>
        <details class="reveal">
          <summary>Mode {fMode}</summary>
          <label class="field">Mode<input type="text" bind:value={fMode} spellcheck="false" required /></label>
        </details>
        <div><button class="btn primary" type="submit">Create folder</button></div>
      </form>
    {/if}

    {#if permsTarget && !permsInRow}{@render permsForm(false)}{/if}

    <nav class="crumbs" aria-label="Folder path">
      {#each folderCrumbs as c, idx (c.path)}
        {#if idx > 0}<span class="muted">/</span>{/if}
        {#if c.path === folderBrowsePath}
          <span class="crumb-here" aria-current="location">{c.label}</span>
        {:else}
          <button type="button" class="crumb" onclick={() => browseFolders(c.path)}>{c.label}</button>
        {/if}
      {/each}
      {#if folderBrowsePath}
        <button type="button" class="btn sm up" onclick={() => browseFolders(parentFolderPath(folderBrowsePath, folderRoots))}>Up</button>
      {/if}
    </nav>

    {#if folders.length === 0}
      <p class="muted">No folders.</p>
    {:else}
      <div class="list folder-list">
        <ul class="rows">
          {#each folders as f, idx (f.path)}
            {const open = $derived(permsInRow === f.path)}
            {const detailId = $derived(`folder-detail-${idx}`)}
            <li class={['row', { open }]} data-folder={f.path}>
              <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions (the toggle button is the keyboard way in) -->
              <div class="row-line" onclick={(e) => lineClick(e, () => toggleFolder(f.path))}>
                {@render toggle(open, detailId, `${open ? 'Close' : 'Open'} permissions for ${f.path}`, () => toggleFolder(f.path))}
                <span class="row-title"><button type="button" class="folder-link path" onclick={() => browseFolders(f.path)}>{f.path}</button></span>
                <span class="row-cell">{modeWords(f.mode)}</span>
                <span class="row-cell muted">{f.owner}:{f.group}</span>
                <span class="row-end">
                  {#if f.hasAcls}<span class="badge">ACL</span>{/if}
                  {@render menu(folderMenu(f), `Actions for ${f.path}`)}
                </span>
              </div>
              {#if open}
                <div class="row-detail" id={detailId}>{@render permsForm(true)}</div>
              {/if}
            </li>
          {/each}
        </ul>
      </div>
    {/if}
  </div>
{/if}

<style>
  .head { margin-bottom: 12px; align-items: center; }
  .head h1 { margin: 0; }
  .head-acts { display: flex; gap: 8px; align-items: center; }
  h2 { margin: 0; }
  .acts { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .warn-line { border-color: var(--warn); color: var(--warn); }
  .notice { margin: 0; }
  .gen pre { margin: 0; }
  .narrow { max-width: 320px; }

  /* Columns of each list; the names come first and get the most room. */
  /* The last column has a set width: every row is its own grid, and an
     auto column would follow each row's badges and pull the cells out of line. */
  .share-list { --row-cols: 20px minmax(0, 0.9fr) minmax(0, 1.2fr) minmax(0, 1fr) minmax(0, 0.8fr) 150px; }
  .user-list { --row-cols: 20px minmax(0, 0.8fr) minmax(0, 1.6fr) minmax(0, 1.2fr) 150px; }
  .folder-list { --row-cols: 20px minmax(0, 1.4fr) minmax(0, 1fr) minmax(0, 1fr) 150px; }
  .import-list { --row-cols: minmax(0, 0.8fr) minmax(0, 1.6fr) 190px; }
  .row-line .path { font-size: 12.5px; }

  /* An open row: label and value pairs, no boxes. */
  .desc { margin: 0; color: var(--muted); }
  /* Label, value, and a third column so the Copy buttons line up. */
  .facts-grid { display: grid; grid-template-columns: max-content minmax(0, max-content) minmax(0, 1fr); gap: 6px 20px; margin: 0; font-size: 13px; align-items: center; }
  .facts-grid dt { color: var(--muted); grid-column: 1; }
  .facts-grid dd { margin: 0; min-width: 0; overflow-wrap: anywhere; grid-column: 2 / -1; }
  .facts-grid dd.addr { grid-column: 2; }
  .facts-grid dd.addr-copy { grid-column: 3; margin-left: -8px; }
  .addr code { user-select: all; }
  .copy { display: inline-flex; align-items: center; gap: 5px; padding: 2px 8px; }
  .warn-text { color: var(--warn); }

    .inset h2 { font-size: 14px; }

  .import-detail { display: grid; gap: 8px; padding: 0 8px 12px; }
  .import-detail:not(:has(*)) { display: none; }
  .limits { display: flex; flex-direction: column; gap: 4px; color: var(--warn); }

  .folder-link {
    all: unset; cursor: pointer; max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
    font-weight: 600; border-radius: 4px;
  }
  .folder-link:hover { text-decoration: underline; text-underline-offset: 3px; }
  .folder-link:focus-visible { outline: 2px solid var(--accent); outline-offset: 1px; }
  .crumbs { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; font-family: var(--mono); font-size: 13px; }
  .crumb { all: unset; cursor: pointer; color: var(--accent); overflow-wrap: anywhere; border-radius: 4px; }
  .crumb:hover { text-decoration: underline; text-underline-offset: 3px; }
  .crumb:focus-visible { outline: 2px solid var(--accent); outline-offset: 1px; }
  .crumb-here { color: var(--text); overflow-wrap: anywhere; }
  .crumbs .up { margin-left: 6px; font-family: inherit; }

  /* Name and folder side by side on a wide screen. */
  .lead { display: grid; gap: 12px; grid-template-columns: repeat(auto-fit, minmax(min(100%, 280px), 1fr)); align-items: end; }

  .people { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; border-top: 1px solid var(--border); }
  .person { display: flex; justify-content: space-between; align-items: center; gap: 10px; flex-wrap: wrap; padding: 8px 2px; border-bottom: 1px solid var(--border); }
  .person:last-child { border-bottom: 0; }
  .person-name { font-weight: 600; overflow-wrap: anywhere; min-width: 0; }
  .seg { display: inline-flex; border: 1px solid var(--border); border-radius: 8px; overflow: hidden; }
  .seg label { display: flex; align-items: center; gap: 4px; padding: 5px 10px; font-size: 12.5px; cursor: pointer; border-left: 1px solid var(--border); }
  .seg label:first-child { border-left: 0; }
  .seg label.picked { background: var(--accent-bg); color: var(--accent); font-weight: 600; }
  .seg input { position: absolute; opacity: 0; width: 1px; height: 1px; }
  .seg label:has(input:focus-visible) { outline: 2px solid var(--accent); outline-offset: -2px; }

  /* The editor's closed sections: a name and what is set, one line each. */
  .sections { display: flex; flex-direction: column; border-top: 1px solid var(--hairline); }
  .section { border-bottom: 1px solid var(--hairline); padding: 10px 0; }
  .section > summary { width: auto; }
  .section[open] > summary { margin-bottom: 10px; }
  .sec-name { flex: none; color: var(--text); font-weight: 600; font-size: 14px; }
  .sec-body { padding-left: 18px; }
  .kept { color: var(--warn); }
  .nfs-client { display: grid; gap: 8px; padding: 10px 0 10px 12px; border-left: 2px solid var(--border); }
  .nfs-top { display: flex; gap: 8px; align-items: flex-end; }
  .nfs-top .field { flex: 1 1 auto; min-width: 0; }
  .row-opts { display: flex; gap: 16px; flex-wrap: wrap; }

  fieldset.plain { border: 0; padding: 0; margin: 0; min-width: 0; }
  .acl { display: flex; flex-direction: column; gap: 6px; }
  .acl-row { display: flex; justify-content: space-between; align-items: center; gap: 8px; }
  .acl-add { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .acl-add select { width: auto; }
  .acl-add input { flex: 1 1 120px; min-width: 0; width: auto; }
  .report { display: flex; flex-direction: column; gap: 6px; }

  @media (max-width: 640px), (min-width: 781px) and (max-width: 1040px) {
    /* On a phone a row is the name, then one or two facts under it. */
    .share-list .proto, .folder-list .row-cell.muted { display: none; }
    /* Import rows have no toggle column: the name keeps the first one. */
    .import-list .row-line { grid-template-columns: minmax(0, 1fr) auto; }
    .import-list .row-line > .row-cell { grid-column: 1; }
    .import-list .row-line > .row-end { grid-column: 2; }
  }
  @media (max-width: 640px) {
    .facts-grid { grid-template-columns: minmax(0, 1fr) auto; gap: 2px 10px; }
    .facts-grid dt { grid-column: 1 / -1; }
    .facts-grid dt:not(:first-child) { margin-top: 8px; }
    .facts-grid dd { grid-column: 1 / -1; }
    .facts-grid dd.addr { grid-column: 1; }
    .facts-grid dd.addr-copy { grid-column: 2; margin-left: 0; }
  }
  @media (max-width: 520px) {
    .seg { width: 100%; }
    .seg label { flex: 1 1 auto; justify-content: center; padding: 6px 4px; }
  }
</style>
