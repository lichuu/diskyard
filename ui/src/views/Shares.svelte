<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import {
    buildDraftShare,
    isShareAccessUserScoped,
    quotaToApply,
    shareToEditorState,
    shareChangeMessage,
  } from '../lib/helpers';
  import {
    getShareHistory,
    getSharePermWarnings,
    linkUserEmail,
    rollbackShareHistory,
    unlinkUserEmail,
    type PermissionWarning,
    type ShareHistoryEntry,
  } from '../lib/recovery';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import type { components } from '../lib/api.gen';

  type BaseShare = components['schemas']['Share'];
  type Share = BaseShare & {
    smb: BaseShare['smb'] & { previousVersions?: boolean; previousVersionsBackend?: string };
  };
  type NFSClient = components['schemas']['NFSClient'];
  type ShareUser = components['schemas']['ShareUser'];
  type FolderEntry = components['schemas']['FolderEntry'];
  type FolderPerms = components['schemas']['FolderPerms'];
  type ACLEntry = components['schemas']['ACLEntry'];
  type ImportableShare = components['schemas']['ImportableShare'];

  let {
    liveTick = 0,
    liveTopic = '',
    openNewShareRequest = false,
    onConsumedNewShare,
  }: {
    liveTick?: number;
    liveTopic?: string;
    openNewShareRequest?: boolean;
    onConsumedNewShare?: () => void;
  } = $props();

  let subtab = $state<'shares' | 'users' | 'folders'>('shares');
  let shares = $state<Share[]>([]);
  let users = $state<ShareUser[]>([]);
  let folders = $state<FolderEntry[]>([]);
  let importable = $state<ImportableShare[]>([]);
  let showImport = $state(false);
  let smbText = $state('');
  let nfsText = $state('');
  let msg = $state('');
  let warnings = $state<string[]>([]);
  let err = $state('');
  let previewText = $state('');

  // Share create / edit editor — preserves ALL untouched fields & ALL NFS clients (fixes Bug A & C)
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

  // Folders & POSIX ACL editor
  let fPath = $state('/srv/new-share');
  let fMode = $state('2775');
  let permsTarget = $state<FolderPerms | null>(null);
  let permsRecursive = $state(false);
  let newAclKind = $state<'user' | 'group'>('user');
  let newAclName = $state('');
  let newAclPerm = $state('rwx');

  async function loadAll(silent = false) {
    if (!silent) err = '';
    const [sRes, uRes, fRes] = await Promise.all([
      api.GET('/api/v1/shares'),
      api.GET('/api/v1/users'),
      api.GET('/api/v1/folders'),
    ]);
    if (sRes.data) {
      shares = sRes.data.shares ?? [];
      smbText = sRes.data.smbText;
      nfsText = sRes.data.nfsText;
    } else if (sRes.error && !silent) {
      err = apiErr(sRes.error);
    }
    if (uRes.data) users = uRes.data.users ?? [];
    if (fRes.data) folders = fRes.data.folders ?? [];
  }

  async function openImport() {
    err = '';
    const res = await api.GET('/api/v1/shares/import/preview');
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      importable = res.data.importable ?? [];
      showImport = true;
    }
  }

  async function doImport(names: string[]) {
    err = '';
    const res = await api.POST('/api/v1/shares/import', { body: { names } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Imported: ${(res.data.imported ?? []).join(', ')}`;
      toast.ok(msg);
      showImport = false;
      await loadAll();
    }
  }

  function openNewShare() {
    editingExisting = false;
    editingBase = null;
    eId = '';
    editRev = 0;
    eName = '';
    ePath = folders[0]?.path || '/srv/media';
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
    editorOpen = true;
  }

  function openEditShare(sh: Share) {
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
    ePrevVersions = Boolean(state.previousVersions);
    eNfs = state.nfsEnabled;
    eNfsClients = state.nfsClients;
    permWarnings = [];
    previewText = '';
    editorOpen = true;
    void loadPermWarnings(snap.name);
  }

  async function loadPermWarnings(shareName: string) {
    const res = await getSharePermWarnings(shareName);
    if (res.data && eName === shareName) {
      permWarnings = res.data.warnings ?? [];
    }
  }

  async function openHistory(shareName: string) {
    historyShare = shareName;
    historyLoading = true;
    historyErr = '';
    const res = await getShareHistory(shareName);
    historyLoading = false;
    if (res.error) {
      historyErr = res.error;
      historyEntries = [];
      toast.err(res.error);
    } else {
      historyEntries = res.data?.entries ?? [];
    }
  }

  async function rollbackEntry(entry: ShareHistoryEntry) {
    if (!historyShare || rollingBackId !== null) return;
    const ok = await confirmAction({
      title: `Rollback "${historyShare}" to revision ${entry.revision}?`,
      message: `Restore the share configuration saved by ${entry.actor || 'admin'} (${entry.action}) at ${entry.createdAt.slice(0, 19).replace('T', ' ')} and re-apply SMB/NFS configs?`,
      confirmLabel: 'Rollback Share',
      danger: true,
    });
    if (!ok) return;
    rollingBackId = entry.id;
    historyErr = '';
    try {
      const res = await rollbackShareHistory(historyShare, entry.id);
      if (res.error) {
        historyErr = res.error;
        toast.err(res.error);
      } else {
        msg = `Rolled back share "${historyShare}" to revision ${entry.revision}.`;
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

  function currentDraftShare(): Share {
    const base = editingBase ? $state.snapshot(editingBase) : null;
    return buildDraftShare(
      {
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
      },
      base,
    );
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
    err = '';
    msg = '';
    warnings = [];
    const body = currentDraftShare();
    if (editingBase && editingBase.path !== body.path && !(await confirmShareChange(editingBase, body.path))) return;
    const res = editingExisting
      ? await api.PUT('/api/v1/shares/{name}', { params: { path: { name: body.name } }, body })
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

  async function removeShare(sh: Share) {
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
      await loadAll();
    }
  }

  async function resetUserPassword(e: SubmitEvent) {
    e.preventDefault();
    if (!resetTarget) return;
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
    const ok = await confirmAction({
      title: `Delete share user "${name}"?`,
      message: `This removes Samba authentication for "${name}". Users still referenced by a share cannot be deleted.`,
      confirmLabel: 'Delete User',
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
    if (!linkTarget) return;
    err = '';
    const target = linkTarget;
    const email = linkEmail.trim();
    const res = await linkUserEmail(target, email);
    if (res.error) {
      err = res.error;
      toast.err(err);
    } else {
      msg = `Linked "${target}" to ${res.data?.email || email}.`;
      toast.ok(msg);
      linkTarget = '';
      linkEmail = '';
      await loadAll();
    }
  }

  async function unlinkUser(name: string, currentEmail?: string) {
    const ok = await confirmAction({
      title: `Unlink SSO email from "${name}"?`,
      message: `Remove the SSO link (${currentEmail || 'email'}) from share user "${name}"? The user will no longer be able to reset this SMB password via self-service.`,
      confirmLabel: 'Unlink Email',
      danger: true,
    });
    if (!ok) return;
    err = '';
    const res = await unlinkUserEmail(name);
    if (res.error) {
      err = res.error;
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
    err = '';
    msg = '';
    const path = fPath.trim();
    const res = await api.POST('/api/v1/folders', { body: { path, mode: fMode.trim(), group: 'users' } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Folder "${path}" created.`;
      toast.ok(msg);
      await loadAll();
    }
  }

  async function openPerms(path: string) {
    err = '';
    permsRecursive = false;
    const res = await api.GET('/api/v1/folders/perms', { params: { query: { path } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      permsTarget = {
        ...res.data,
        acl: [...(res.data.acl ?? [])],
        defaultAcl: [...(res.data.defaultAcl ?? [])],
      };
    }
  }

  function addAclRow() {
    if (!permsTarget || !newAclName.trim()) return;
    const entry: ACLEntry = { kind: newAclKind, name: newAclName.trim(), perm: newAclPerm };
    permsTarget = { ...permsTarget, acl: [...(permsTarget.acl ?? []), entry] };
    newAclName = '';
  }

  function removeAclRow(idx: number) {
    if (!permsTarget) return;
    permsTarget = { ...permsTarget, acl: (permsTarget.acl ?? []).filter((_, i) => i !== idx) };
  }

  async function savePerms(e: SubmitEvent) {
    e.preventDefault();
    if (!permsTarget) return;
    err = '';
    const targetPath = permsTarget.path;
    const res = await api.PUT('/api/v1/folders/perms', {
      body: {
        path: targetPath,
        owner: permsTarget.owner,
        group: permsTarget.group,
        mode: permsTarget.mode,
        acl: permsTarget.acl ?? [],
        defaultAcl: permsTarget.defaultAcl ?? [],
        recursive: permsRecursive,
      },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Permissions & POSIX ACLs updated on ${targetPath}.`;
      toast.ok(msg);
      permsTarget = null;
      await loadAll();
    }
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

  // Handle "New Share" command triggered from the Cmd+K Command Palette.
  $effect(() => {
    if (openNewShareRequest) {
      untrack(() => {
        subtab = 'shares';
        openNewShare();
        onConsumedNewShare?.();
      });
    }
  });
</script>

<div class="between" style="margin-bottom: 12px;">
  <h1 style="margin: 0;">Shares & Access</h1>
  <div class="row">
    {#if subtab === 'shares'}
      <button class="btn sm" onclick={openImport}>Import Existing</button>
      <button class="btn primary sm" onclick={() => (editorOpen ? (editorOpen = false) : openNewShare())}>
        {editorOpen ? 'Close editor' : 'New share'}
      </button>
    {/if}
    <button class="btn sm" onclick={() => loadAll(false)}>Refresh</button>
  </div>
</div>

<div class="subtabs">
  <button class="subtab {subtab === 'shares' ? 'active' : ''}" onclick={() => (subtab = 'shares')}>Shares ({shares.length})</button>
  <button class="subtab {subtab === 'users' ? 'active' : ''}" onclick={() => (subtab = 'users')}>Share Users ({users.length})</button>
  <button class="subtab {subtab === 'folders' ? 'active' : ''}" onclick={() => (subtab = 'folders')}>Folders & ACLs ({folders.length})</button>
</div>

{#if err}<div class="notice bad">{err}</div>{/if}
{#if msg}<div class="notice ok">{msg}</div>{/if}
{#each warnings as w}<div class="notice" style="border-color: var(--warn); color: var(--warn);">{w}</div>{/each}

{#if subtab === 'shares'}
  {#if showImport}
    <div class="card stack" style="margin-bottom: 16px; border-color: var(--accent);">
      <div class="between">
        <h2 style="margin: 0;">Import Existing Shares (smb.conf & /etc/exports)</h2>
        <button class="btn sm" onclick={() => (showImport = false)}>Close</button>
      </div>
      {#if importable.length === 0}
        <p class="muted" style="margin: 0;">No unmanaged shares found in smb.conf or /etc/exports.</p>
      {:else}
        <div class="table-wrap">
          <table class="cards">
            <thead><tr><th>Name</th><th>Path</th><th>Source</th><th></th></tr></thead>
            <tbody>
              {#each importable as imp}
                <tr>
                  <td><strong>{imp.share.name}</strong></td>
                  <td data-label="Path"><code>{imp.share.path}</code></td>
                  <td data-label="Source"><code>{imp.source}</code></td>
                  <td class="actions"><button class="btn primary sm" onclick={() => doImport([imp.share.name])}>Import</button></td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </div>
  {/if}

  {#if editorOpen}
    <form class="card stack" style="margin-bottom: 16px;" onsubmit={saveShare}>
      <div class="between">
        <h2 style="margin: 0;">{editingExisting ? `Edit Share "${eName}" (rev ${editRev})` : 'New Share'}</h2>
        <button type="button" class="btn sm" onclick={previewDraft}>Preview Config</button>
      </div>
      <div class="grid-2">
        <label class="field">Name<input type="text" bind:value={eName} disabled={editingExisting} placeholder="projects" required /></label>
        <label class="field">Folder Path
          <select bind:value={ePath}>
            {#each folders as f}<option value={f.path}>{f.path}</option>{/each}
            {#if !folders.some((f) => f.path === ePath)}<option value={ePath}>{ePath}</option>{/if}
          </select>
        </label>
        <label class="field">Comment<input type="text" bind:value={eComment} placeholder="Optional description" /></label>
        <label class="field">Quota (GB; empty = unchanged, 0 = unlimited)<input type="number" bind:value={eQuotaGb} min="0" step="1" placeholder={editingExisting ? 'unchanged' : 'none'} /></label>
        <div class="row" style="align-self: end; padding-bottom: 6px;">
          <label class="check"><input type="checkbox" bind:checked={eSmbEnabled} /> Enable SMB</label>
          <label class="check"><input type="checkbox" bind:checked={eNfs} onchange={() => { if (eNfs && eNfsClients.length === 0) addNfsClient(); }} /> Enable NFS</label>
        </div>
      </div>

      {#if permWarnings.length > 0}
        {#each permWarnings as pw}
          <div class="notice" style="margin: 0; border-color: var(--warn); color: var(--warn);">
            <strong>Permission warning ({pw.severity}):</strong> {pw.message}
          </div>
        {/each}
      {/if}

      {#if eSmbEnabled}
        <div class="grid-2">
          <label class="field">SMB Access
            <select bind:value={eAccess}>
              <option value="public">Public (everyone RW)</option>
              <option value="readonly">Public read-only (everyone RO)</option>
              <option value="secure">Secure (read-only + chosen writers)</option>
              <option value="private">Private (chosen users only)</option>
            </select>
          </label>
          {#if isShareAccessUserScoped(eAccess)}
            <label class="field">Users (comma-separated, e.g. <code>alice:rw, bob:ro</code>)
              <input type="text" bind:value={eUsersText} placeholder="alice:rw, bob:ro" required />
            </label>
          {/if}
        </div>
        <div class="row">
          <label class="check"><input type="checkbox" bind:checked={eBrowseable} /> Browseable</label>
          <label class="check"><input type="checkbox" bind:checked={eRecycle} disabled={eTimeMachine} /> SMB Recycle Bin</label>
          {#if eRecycle && !eTimeMachine}
            <label class="row" style="font-size: 12.5px;">Auto-prune <input type="number" bind:value={eRetention} style="width: 68px;" min="0" /> days</label>
          {/if}
          <label class="check"><input type="checkbox" bind:checked={eTimeMachine} /> Time Machine</label>
          {#if eTimeMachine}
            <label class="row" style="font-size: 12.5px;">Max GB <input type="number" bind:value={eTmMaxGB} style="width: 78px;" min="0" /></label>
          {/if}
          <label class="check"><input type="checkbox" bind:checked={eWinACLs} /> Windows ACLs</label>
          <label class="check"><input type="checkbox" bind:checked={ePrevVersions} disabled={eTimeMachine} /> Windows Previous Versions</label>
          <label class="check"><input type="checkbox" bind:checked={eAudit} /> SMB Audit</label>
        </div>
      {/if}

      {#if eNfs}
        <div class="stack" style="gap: 8px; padding-top: 8px; border-top: 1px solid var(--border);">
          <div class="between">
            <strong style="font-size: 13px;">NFS Clients ({eNfsClients.length})</strong>
            <button type="button" class="btn sm" onclick={addNfsClient}>Add NFS Client</button>
          </div>
          {#each eNfsClients as cl, idx}
            <div class="row">
              <input type="text" style="max-width: 190px;" bind:value={cl.host} placeholder="192.0.2.0/24 or *" required />
              <label class="check"><input type="checkbox" bind:checked={cl.readOnly} /> Read-only</label>
              <select style="width: 135px;" bind:value={cl.squash}>
                <option value="root">root_squash</option>
                <option value="none">no_root_squash</option>
                <option value="all">all_squash</option>
              </select>
              <label class="check"><input type="checkbox" bind:checked={cl.async} /> async</label>
              <button type="button" class="btn danger sm" onclick={() => removeNfsClient(idx)}>Remove</button>
            </div>
          {/each}
        </div>
      {/if}

      {#if previewText}<pre>{previewText}</pre>{/if}
      <div class="row">
        <button class="btn primary" type="submit">{editingExisting ? 'Save Changes' : 'Validate & Apply Share'}</button>
        <button class="btn" type="button" onclick={() => (editorOpen = false)}>Cancel</button>
      </div>
    </form>
  {/if}

  {#if historyShare}
    <div class="card stack" style="margin-bottom: 16px; border-color: var(--accent);">
      <div class="between">
        <div>
          <h2 style="margin: 0 0 2px;">Change History — "{historyShare}"</h2>
          <div class="muted" style="font-size: 12.5px;">Review past revisions and roll back to a previous configuration.</div>
        </div>
        <div class="row">
          <button class="btn sm" type="button" onclick={() => openHistory(historyShare)} disabled={historyLoading}>Refresh</button>
          <button class="btn sm" type="button" onclick={() => { historyShare = ''; historyEntries = []; historyErr = ''; }}>Close</button>
        </div>
      </div>
      {#if historyErr}<div class="notice bad" style="margin: 0;">{historyErr}</div>{/if}
      {#if historyLoading}
        <p class="muted" style="margin: 0;" role="status">Loading change history…</p>
      {:else if historyEntries.length === 0}
        <p class="muted" style="margin: 0;">No revision history recorded yet for "{historyShare}".</p>
      {:else}
        <div class="table-wrap">
          <table class="cards">
            <thead><tr><th>Revision</th><th>Action</th><th>Actor</th><th>Time</th><th></th></tr></thead>
            <tbody>
              {#each historyEntries as entry}
                <tr>
                  <td><strong>rev {entry.revision}</strong></td>
                  <td data-label="Action"><code>{entry.action}</code></td>
                  <td data-label="Actor">{entry.actor || '—'}</td>
                  <td data-label="Time" class="muted" style="font-size: 12px;">{entry.createdAt.slice(0, 19).replace('T', ' ')}</td>
                  <td class="actions">
                    <button
                      class="btn warn sm"
                      type="button"
                      disabled={rollingBackId !== null}
                      onclick={() => rollbackEntry(entry)}
                    >
                      {rollingBackId === entry.id ? 'Rolling back…' : 'Rollback'}
                    </button>
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </div>
  {/if}

  <div class="card" style="margin-bottom: 16px;">
    <div class="table-wrap">
      <table class="cards">
        <thead>
          <tr><th>Name</th><th>Path</th><th>SMB</th><th>NFS</th><th>Features</th><th></th></tr>
        </thead>
        <tbody>
          {#each shares as sh}
            <tr>
              <td><strong>{sh.name}</strong><div class="muted" style="font-size:12px;">{sh.comment || ''}</div></td>
              <td data-label="Path"><code>{sh.path}</code></td>
              <td data-label="SMB">{sh.smb.enabled ? sh.smb.access : 'off'}</td>
              <td data-label="NFS">{sh.nfs.enabled ? (sh.nfs.clients ?? []).map((c) => `${c.host}(${c.readOnly ? 'ro' : 'rw'})`).join(', ') : 'off'}</td>
              <td><div class="row">
                {#if sh.smb.recycleBin}<span class="badge">recycle {sh.smb.recycleRetentionDays ? `${sh.smb.recycleRetentionDays}d` : ''}</span>{/if}
                {#if sh.smb.timeMachine}<span class="badge">Time Machine</span>{/if}
                {#if sh.smb.windowsAcls}<span class="badge">ACLs</span>{/if}
                {#if sh.smb.previousVersions}<span class="badge">Prev Versions</span>{/if}
                {#if sh.smb.audit}<span class="badge">audit</span>{/if}
              </div></td>
              <td class="actions"><div class="row share-actions">
                <button class="btn sm" onclick={() => openHistory(sh.name)}>History</button>
                <button class="btn sm" onclick={() => openEditShare(sh)}>Edit</button>
                <button class="btn danger sm" onclick={() => removeShare(sh)}>Delete</button>
              </div></td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  </div>

  <div class="grid-2">
    <div class="card">
      <h2>Generated Samba Include</h2>
      <pre>{smbText}</pre>
    </div>
    <div class="card">
      <h2>Generated NFS Exports</h2>
      <pre>{nfsText}</pre>
    </div>
  </div>
{:else if subtab === 'users'}
  <div class="grid-2">
    <div class="card stack">
      <h2>Share Users</h2>
      <div class="table-wrap">
        <table class="cards">
          <thead><tr><th>User</th><th>UID</th><th>Managed</th><th>Linked SSO Email</th><th></th></tr></thead>
          <tbody>
            {#each users as u}
              <tr>
                <td><strong>{u.name}</strong></td>
                <td data-label="UID">{u.uid}</td>
                <td data-label="Managed"><span class="badge">{u.managed ? 'diskyard' : 'system'}</span></td>
                <td data-label="SSO Email">
                  {#if u.linkedEmail}
                    <code>{u.linkedEmail}</code>
                  {:else}
                    <span class="muted">—</span>
                  {/if}
                </td>
                <td class="row actions">
                  <button
                    class="btn sm"
                    onclick={() => {
                      resetTarget = '';
                      linkTarget = u.name;
                      linkEmail = u.linkedEmail || '';
                    }}
                  >
                    {u.linkedEmail ? 'Edit Link' : 'Link Email'}
                  </button>
                  {#if u.linkedEmail}
                    <button class="btn sm" onclick={() => unlinkUser(u.name, u.linkedEmail)}>Unlink</button>
                  {/if}
                  <button class="btn sm" onclick={() => { linkTarget = ''; resetTarget = u.name; resetPass = ''; }}>Password</button>
                  <button class="btn danger sm" onclick={() => removeUser(u.name)}>Remove</button>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
      {#if linkTarget}
        <form class="row" style="padding-top: 8px; border-top: 1px solid var(--border);" onsubmit={saveUserLink}>
          <input type="text" style="max-width: 240px;" bind:value={linkEmail} placeholder={`SSO email for ${linkTarget} (e.g. alice@example.com)`} required />
          <button class="btn primary sm" type="submit">Save Link</button>
          <button class="btn sm" type="button" onclick={() => { linkTarget = ''; linkEmail = ''; }}>Cancel</button>
        </form>
      {/if}
      {#if resetTarget}
        <form class="row" style="padding-top: 8px; border-top: 1px solid var(--border);" onsubmit={resetUserPassword}>
          <input type="password" style="max-width: 220px;" bind:value={resetPass} minlength="8" placeholder={`New password for ${resetTarget}`} required />
          <button class="btn primary sm" type="submit">Update</button>
          <button class="btn sm" type="button" onclick={() => (resetTarget = '')}>Cancel</button>
        </form>
      {/if}
    </div>
    <form class="card stack" onsubmit={createUser}>
      <h2>Add Share User</h2>
      <label class="field">Username<input type="text" bind:value={uName} placeholder="scanner" required /></label>
      <label class="field">Samba Password (8+ chars)<input type="password" bind:value={uPass} minlength="8" required /></label>
      <div><button class="btn primary" type="submit">Create User</button></div>
    </form>
  </div>
{:else}
  {#if permsTarget}
    <form class="card stack" style="margin-bottom: 16px; border-color: var(--accent);" onsubmit={savePerms}>
      <div class="between">
        <h2 style="margin: 0;">Permissions & POSIX ACLs — <code>{permsTarget.path}</code></h2>
        <button class="btn sm" type="button" onclick={() => (permsTarget = null)}>Close</button>
      </div>
      <div class="grid-4" style="margin-bottom: 0;">
        <label class="field">Owner<input type="text" bind:value={permsTarget.owner} /></label>
        <label class="field">Group<input type="text" bind:value={permsTarget.group} /></label>
        <label class="field">Octal Mode<input type="text" bind:value={permsTarget.mode} /></label>
        <label class="check" style="align-self: end; padding-bottom: 8px;"><input type="checkbox" bind:checked={permsRecursive} /> Apply recursively</label>
      </div>
      <div>
        <div class="muted" style="font-size: 12px; margin-bottom: 6px;">Named POSIX ACL Entries</div>
        {#each permsTarget.acl ?? [] as entry, idx}
          <div class="row" style="margin-bottom: 6px;">
            <span class="badge">{entry.kind}:{entry.name} = {entry.perm}</span>
            <button class="btn danger sm" type="button" onclick={() => removeAclRow(idx)}>Remove</button>
          </div>
        {/each}
        <div class="row" style="margin-top: 8px;">
          <select style="width: 95px;" bind:value={newAclKind}><option value="user">user</option><option value="group">group</option></select>
          <input type="text" style="width: 150px;" bind:value={newAclName} placeholder="alice" />
          <select style="width: 90px;" bind:value={newAclPerm}><option value="rwx">rwx</option><option value="rx">r-x</option><option value="r--">r--</option><option value="---">---</option></select>
          <button class="btn sm" type="button" onclick={addAclRow}>Add ACL</button>
        </div>
      </div>
      <div class="row"><button class="btn primary" type="submit">Apply Permissions</button></div>
    </form>
  {/if}

  <div class="grid-2">
    <div class="card">
      <h2>Managed Root Folders</h2>
      <div class="table-wrap">
        <table class="cards">
          <thead><tr><th>Path</th><th>Owner:Group</th><th>Mode</th><th>ACLs</th><th></th></tr></thead>
          <tbody>
            {#each folders as f}
              <tr>
                <td><code>{f.path}</code></td>
                <td data-label="Owner:Group">{f.owner}:{f.group}</td>
                <td data-label="Mode"><code>{f.mode}</code></td>
                <td data-label="ACLs"><span class="badge {f.hasAcls ? 'ok' : ''}">{f.hasAcls ? 'POSIX ACL' : 'Mode only'}</span></td>
                <td class="actions"><button class="btn sm" onclick={() => openPerms(f.path)}>Edit ACLs</button></td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    </div>
    <form class="card stack" onsubmit={createFolder}>
      <h2>Create Folder</h2>
      <label class="field">Absolute Path (under share root)<input type="text" bind:value={fPath} required /></label>
      <label class="field">Octal Mode<input type="text" bind:value={fMode} required /></label>
      <div><button class="btn primary" type="submit">Create Folder</button></div>
    </form>
  </div>
{/if}

<style>
  .share-actions { justify-content: flex-end; flex-wrap: nowrap; }
</style>
