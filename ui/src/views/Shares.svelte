<script lang="ts">
  import { onMount } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import type { components } from '../lib/api.gen';

  type Share = components['schemas']['Share'];
  type NFSClient = components['schemas']['NFSClient'];
  type ShareUser = components['schemas']['ShareUser'];
  type FolderEntry = components['schemas']['FolderEntry'];
  type FolderPerms = components['schemas']['FolderPerms'];
  type ACLEntry = components['schemas']['ACLEntry'];
  type ImportableShare = components['schemas']['ImportableShare'];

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
  let eNfs = $state(false);
  let eNfsClients = $state<NFSClient[]>([]);

  // Users
  let uName = $state('');
  let uPass = $state('');
  let resetTarget = $state('');
  let resetPass = $state('');

  // Folders & POSIX ACL editor
  let fPath = $state('/srv/new-share');
  let fMode = $state('2775');
  let permsTarget = $state<FolderPerms | null>(null);
  let permsRecursive = $state(false);
  let newAclKind = $state<'user' | 'group'>('user');
  let newAclName = $state('');
  let newAclPerm = $state('rwx');

  async function loadAll() {
    err = '';
    const [sRes, uRes, fRes] = await Promise.all([
      api.GET('/api/v1/shares'),
      api.GET('/api/v1/users'),
      api.GET('/api/v1/folders'),
    ]);
    if (sRes.data) {
      shares = sRes.data.shares ?? [];
      smbText = sRes.data.smbText;
      nfsText = sRes.data.nfsText;
    }
    if (uRes.data) users = uRes.data.users ?? [];
    if (fRes.data) folders = fRes.data.folders ?? [];
  }

  async function openImport() {
    err = '';
    const res = await api.GET('/api/v1/shares/import/preview');
    if (res.error) err = apiErr(res.error);
    else {
      importable = res.data.importable ?? [];
      showImport = true;
    }
  }

  async function doImport(names: string[]) {
    err = '';
    const res = await api.POST('/api/v1/shares/import', { body: { names } });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `Imported: ${(res.data.imported ?? []).join(', ')}`;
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
    eNfs = false;
    eNfsClients = [];
    previewText = '';
    editorOpen = true;
  }

  function openEditShare(sh: Share) {
    editingExisting = true;
    editingBase = structuredClone(sh);
    eId = sh.id ?? '';
    editRev = sh.revision ?? 0;
    eName = sh.name;
    ePath = sh.path;
    eComment = sh.comment || '';
    eSmbEnabled = sh.smb.enabled;
    eBrowseable = sh.smb.browseable;
    eAccess = sh.smb.access || 'public';
    eUsersText = Object.entries(sh.smb.users ?? {}).map(([u, p]) => `${u}:${p}`).join(', ');
    eRecycle = sh.smb.recycleBin;
    eRetention = sh.smb.recycleRetentionDays ?? 0;
    eTimeMachine = sh.smb.timeMachine;
    eTmMaxGB = sh.smb.timeMachineMaxGb ?? 0;
    eWinACLs = sh.smb.windowsAcls;
    eAudit = sh.smb.audit;
    eNfs = sh.nfs.enabled;
    eNfsClients = (sh.nfs.clients ?? []).map((c) => ({ ...c }));
    previewText = '';
    editorOpen = true;
  }

  function addNfsClient() {
    eNfsClients = [...eNfsClients, { host: '192.0.2.0/24', readOnly: true, squash: 'root', async: false }];
  }

  function removeNfsClient(idx: number) {
    eNfsClients = eNfsClients.filter((_, i) => i !== idx);
  }

  function buildDraftShare(): Share {
    let parsedUsers: Record<string, string> | undefined;
    if (eSmbEnabled && eAccess !== 'public') {
      parsedUsers = {};
      for (const pair of eUsersText.split(',').map((s) => s.trim()).filter(Boolean)) {
        const [u, perm = 'rw'] = pair.split(':').map((s) => s.trim());
        if (u) parsedUsers[u] = perm;
      }
    }
    const baseSmb = editingBase?.smb;
    const baseNfs = editingBase?.nfs;
    return {
      id: eId || undefined,
      name: eName.trim(),
      path: ePath.trim(),
      comment: eComment.trim(),
      revision: editRev,
      smb: {
        enabled: eSmbEnabled,
        browseable: eBrowseable,
        access: eAccess,
        users: parsedUsers,
        forceUser: baseSmb?.forceUser,
        forceGroup: baseSmb?.forceGroup,
        createMask: baseSmb?.createMask,
        directoryMask: baseSmb?.directoryMask,
        extra: baseSmb?.extra,
        recycleBin: eRecycle && !eTimeMachine,
        recycleRetentionDays: eRecycle && !eTimeMachine ? Number(eRetention) : 0,
        timeMachine: eTimeMachine,
        timeMachineMaxGb: eTimeMachine ? Number(eTmMaxGB) : 0,
        windowsAcls: eWinACLs,
        audit: eAudit,
      },
      nfs: {
        enabled: eNfs,
        fsid: baseNfs?.fsid,
        clients: eNfs ? eNfsClients.map((c) => ({ ...c, host: c.host.trim() })) : undefined,
      },
    };
  }

  async function previewDraft() {
    err = '';
    const res = await api.POST('/api/v1/shares/preview', { body: buildDraftShare() });
    if (res.error) {
      previewText = '';
      err = apiErr(res.error);
      return;
    }
    previewText = `# Samba\n${res.data.smbText}\n# NFS\n${res.data.nfsText}`;
  }

  async function saveShare(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    msg = '';
    warnings = [];
    const body = buildDraftShare();
    const res = editingExisting
      ? await api.PUT('/api/v1/shares/{name}', { params: { path: { name: body.name } }, body })
      : await api.POST('/api/v1/shares', { body });
    if (res.error) {
      previewText = '';
      err = apiErr(res.error);
      return;
    }
    warnings = res.data.warnings ?? [];
    msg = editingExisting ? `Share "${body.name}" updated (rev ${res.data.share.revision}).` : `Share "${body.name}" created and applied.`;
    editorOpen = false;
    previewText = '';
    await loadAll();
  }

  async function removeShare(name: string) {
    if (!confirm(`Remove share "${name}"? Folder files are untouched; schedules for this share will be cleaned up.`)) return;
    const res = await api.DELETE('/api/v1/shares/{name}', { params: { path: { name } } });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `Share "${name}" removed.`;
      await loadAll();
    }
  }

  async function createUser(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    msg = '';
    const res = await api.POST('/api/v1/users', { body: { name: uName.trim(), password: uPass } });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `User "${uName.trim()}" created.`;
      uName = '';
      uPass = '';
      await loadAll();
    }
  }

  async function resetUserPassword(e: SubmitEvent) {
    e.preventDefault();
    if (!resetTarget) return;
    err = '';
    const res = await api.PUT('/api/v1/users/{name}/password', {
      params: { path: { name: resetTarget } },
      body: { password: resetPass },
    });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `Password updated for "${resetTarget}".`;
      resetTarget = '';
      resetPass = '';
    }
  }

  async function removeUser(name: string) {
    const res = await api.DELETE('/api/v1/users/{name}', { params: { path: { name } } });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `User "${name}" deleted.`;
      await loadAll();
    }
  }

  async function createFolder(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    msg = '';
    const res = await api.POST('/api/v1/folders', { body: { path: fPath.trim(), mode: fMode.trim(), group: 'users' } });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `Folder "${fPath.trim()}" created.`;
      await loadAll();
    }
  }

  async function openPerms(path: string) {
    err = '';
    permsRecursive = false;
    const res = await api.GET('/api/v1/folders/perms', { params: { query: { path } } });
    if (res.error) err = apiErr(res.error);
    else permsTarget = { ...res.data, acl: [...(res.data.acl ?? [])], defaultAcl: [...(res.data.defaultAcl ?? [])] };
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
    const res = await api.PUT('/api/v1/folders/perms', {
      body: {
        path: permsTarget.path,
        owner: permsTarget.owner,
        group: permsTarget.group,
        mode: permsTarget.mode,
        acl: permsTarget.acl ?? [],
        defaultAcl: permsTarget.defaultAcl ?? [],
        recursive: permsRecursive,
      },
    });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `Permissions & POSIX ACLs updated on ${permsTarget.path}.`;
      permsTarget = null;
      await loadAll();
    }
  }

  onMount(loadAll);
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
    <button class="btn sm" onclick={loadAll}>Refresh</button>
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
        <table>
          <thead><tr><th>Name</th><th>Path</th><th>Source</th><th></th></tr></thead>
          <tbody>
            {#each importable as imp}
              <tr>
                <td><strong>{imp.share.name}</strong></td>
                <td><code>{imp.share.path}</code></td>
                <td><code>{imp.source}</code></td>
                <td style="text-align:right;"><button class="btn primary sm" onclick={() => doImport([imp.share.name])}>Import</button></td>
              </tr>
            {/each}
          </tbody>
        </table>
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
        <div class="row" style="align-self: end; padding-bottom: 6px;">
          <label class="check"><input type="checkbox" bind:checked={eSmbEnabled} /> Enable SMB</label>
          <label class="check"><input type="checkbox" bind:checked={eNfs} onchange={() => { if (eNfs && eNfsClients.length === 0) addNfsClient(); }} /> Enable NFS</label>
        </div>
      </div>

      {#if eSmbEnabled}
        <div class="grid-2">
          <label class="field">SMB Access
            <select bind:value={eAccess}>
              <option value="public">Public (everyone RW)</option>
              <option value="secure">Secure (read-only + chosen writers)</option>
              <option value="private">Private (chosen users only)</option>
            </select>
          </label>
          {#if eAccess !== 'public'}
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

  <div class="card" style="margin-bottom: 16px;">
    <table>
      <thead>
        <tr><th>Name</th><th>Path</th><th>SMB</th><th>NFS</th><th>Features</th><th></th></tr>
      </thead>
      <tbody>
        {#each shares as sh}
          <tr>
            <td><strong>{sh.name}</strong><div class="muted" style="font-size:12px;">{sh.comment || ''}</div></td>
            <td><code>{sh.path}</code></td>
            <td>{sh.smb.enabled ? sh.smb.access : 'off'}</td>
            <td>{sh.nfs.enabled ? (sh.nfs.clients ?? []).map((c) => `${c.host}(${c.readOnly ? 'ro' : 'rw'})`).join(', ') : 'off'}</td>
            <td class="row">
              {#if sh.smb.recycleBin}<span class="badge">recycle {sh.smb.recycleRetentionDays ? `${sh.smb.recycleRetentionDays}d` : ''}</span>{/if}
              {#if sh.smb.timeMachine}<span class="badge">Time Machine</span>{/if}
              {#if sh.smb.windowsAcls}<span class="badge">ACLs</span>{/if}
              {#if sh.smb.audit}<span class="badge">audit</span>{/if}
            </td>
            <td class="row" style="justify-content: flex-end;">
              <button class="btn sm" onclick={() => openEditShare(sh)}>Edit</button>
              <button class="btn danger sm" onclick={() => removeShare(sh.name)}>Delete</button>
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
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
      <table>
        <thead><tr><th>User</th><th>UID</th><th>Managed</th><th></th></tr></thead>
        <tbody>
          {#each users as u}
            <tr>
              <td><strong>{u.name}</strong></td>
              <td>{u.uid}</td>
              <td><span class="badge">{u.managed ? 'diskyard' : 'system'}</span></td>
              <td class="row" style="justify-content: flex-end;">
                <button class="btn sm" onclick={() => { resetTarget = u.name; resetPass = ''; }}>Password</button>
                <button class="btn danger sm" onclick={() => removeUser(u.name)}>Remove</button>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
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
      <table>
        <thead><tr><th>Path</th><th>Owner:Group</th><th>Mode</th><th>ACLs</th><th></th></tr></thead>
        <tbody>
          {#each folders as f}
            <tr>
              <td><code>{f.path}</code></td>
              <td>{f.owner}:{f.group}</td>
              <td><code>{f.mode}</code></td>
              <td><span class="badge {f.hasAcls ? 'ok' : ''}">{f.hasAcls ? 'POSIX ACL' : 'Mode only'}</span></td>
              <td style="text-align:right;"><button class="btn sm" onclick={() => openPerms(f.path)}>Edit ACLs</button></td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
    <form class="card stack" onsubmit={createFolder}>
      <h2>Create Folder</h2>
      <label class="field">Absolute Path (under share root)<input type="text" bind:value={fPath} required /></label>
      <label class="field">Octal Mode<input type="text" bind:value={fMode} required /></label>
      <div><button class="btn primary" type="submit">Create Folder</button></div>
    </form>
  </div>
{/if}
