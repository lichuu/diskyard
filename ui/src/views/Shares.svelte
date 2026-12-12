<script lang="ts">
  import { onMount } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import type { components } from '../lib/api.gen';

  type Share = components['schemas']['Share'];
  type ShareUser = components['schemas']['ShareUser'];
  type FolderEntry = components['schemas']['FolderEntry'];

  let subtab = $state<'shares' | 'users' | 'folders'>('shares');
  let shares = $state<Share[]>([]);
  let users = $state<ShareUser[]>([]);
  let folders = $state<FolderEntry[]>([]);
  let smbText = $state('');
  let nfsText = $state('');
  let msg = $state('');
  let warnings = $state<string[]>([]);
  let err = $state('');
  let previewText = $state('');

  // New share form
  let showAdd = $state(false);
  let newName = $state('');
  let newPath = $state('/srv/media');
  let newComment = $state('');
  let newAccess = $state('public');
  let newRecycle = $state(true);
  let newRetention = $state(30);
  let newNfs = $state(false);
  let newNfsHost = $state('192.0.2.0/24');

  // New user form
  let uName = $state('');
  let uPass = $state('');

  // New folder form
  let fPath = $state('/srv/new-share');
  let fMode = $state('2775');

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

  async function createShare(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    msg = '';
    warnings = [];
    const body: Share = {
      name: newName.trim(),
      path: newPath.trim(),
      comment: newComment.trim(),
      revision: 0,
      smb: {
        enabled: true,
        browseable: true,
        access: newAccess,
        recycleBin: newRecycle,
        recycleRetentionDays: newRecycle ? Number(newRetention) : 0,
        timeMachine: false,
        windowsAcls: false,
        audit: false,
        users: newAccess === 'public' ? undefined : users[0] ? { [users[0].name]: 'rw' } : undefined,
      },
      nfs: {
        enabled: newNfs,
        clients: newNfs ? [{ host: newNfsHost.trim(), readOnly: false, squash: 'root', async: false }] : undefined,
      },
    };
    const res = await api.POST('/api/v1/shares', { body });
    if (res.error) {
      previewText = ''; // Never leave a stale preview after validation failure
      err = apiErr(res.error);
      return;
    }
    warnings = res.data.warnings ?? [];
    msg = `Share "${body.name}" created and applied.`;
    showAdd = false;
    newName = '';
    previewText = '';
    await loadAll();
  }

  async function removeShare(name: string) {
    if (!confirm(`Remove share "${name}"? Folder files are untouched.`)) return;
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

  onMount(loadAll);
</script>

<div class="between" style="margin-bottom: 12px;">
  <h1 style="margin: 0;">Shares & Access</h1>
  <div class="row">
    {#if subtab === 'shares'}
      <button class="btn primary sm" onclick={() => (showAdd = !showAdd)}>{showAdd ? 'Cancel' : 'New share'}</button>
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
{#if previewText}<pre style="margin-bottom: 14px;">{previewText}</pre>{/if}

{#if subtab === 'shares'}
  {#if showAdd}
    <form class="card stack" style="margin-bottom: 16px;" onsubmit={createShare}>
      <h2>New Share</h2>
      <div class="grid-2">
        <label class="field">Name<input type="text" bind:value={newName} placeholder="projects" required /></label>
        <label class="field">Folder Path
          <select bind:value={newPath}>
            {#each folders as f}<option value={f.path}>{f.path}</option>{/each}
          </select>
        </label>
        <label class="field">SMB Access
          <select bind:value={newAccess}>
            <option value="public">Public (everyone RW)</option>
            <option value="secure">Secure (read-only + chosen writers)</option>
            <option value="private">Private (chosen users only)</option>
          </select>
        </label>
        <label class="field">Comment<input type="text" bind:value={newComment} placeholder="Optional description" /></label>
      </div>
      <div class="row">
        <label class="check"><input type="checkbox" bind:checked={newRecycle} /> SMB Recycle Bin</label>
        {#if newRecycle}
          <label class="row" style="font-size: 12.5px;">Auto-prune after <input type="number" bind:value={newRetention} style="width: 72px;" min="0" /> days</label>
        {/if}
        <label class="check"><input type="checkbox" bind:checked={newNfs} /> Enable NFS</label>
        {#if newNfs}
          <input type="text" bind:value={newNfsHost} style="width: 180px;" placeholder="192.0.2.0/24" />
        {/if}
      </div>
      <div class="row"><button class="btn primary" type="submit">Validate & Apply Share</button></div>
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
            <td>{sh.nfs.enabled ? `${sh.nfs.clients?.length ?? 0} client(s)` : 'off'}</td>
            <td class="row">
              {#if sh.smb.recycleBin}<span class="badge">recycle {sh.smb.recycleRetentionDays ? `${sh.smb.recycleRetentionDays}d` : ''}</span>{/if}
              {#if sh.smb.windowsAcls}<span class="badge">ACLs</span>{/if}
              {#if sh.smb.audit}<span class="badge">audit</span>{/if}
            </td>
            <td style="text-align:right;"><button class="btn danger sm" onclick={() => removeShare(sh.name)}>Delete</button></td>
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
    <div class="card">
      <h2>Share Users</h2>
      <table>
        <thead><tr><th>User</th><th>UID</th><th>Managed</th><th></th></tr></thead>
        <tbody>
          {#each users as u}
            <tr>
              <td><strong>{u.name}</strong></td>
              <td>{u.uid}</td>
              <td><span class="badge">{u.managed ? 'diskyard' : 'system'}</span></td>
              <td style="text-align:right;"><button class="btn danger sm" onclick={() => removeUser(u.name)}>Remove</button></td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
    <form class="card stack" onsubmit={createUser}>
      <h2>Add Share User</h2>
      <label class="field">Username<input type="text" bind:value={uName} placeholder="scanner" required /></label>
      <label class="field">Samba Password (8+ chars)<input type="password" bind:value={uPass} minlength="8" required /></label>
      <div><button class="btn primary" type="submit">Create User</button></div>
    </form>
  </div>
{:else}
  <div class="grid-2">
    <div class="card">
      <h2>Managed Root Folders</h2>
      <table>
        <thead><tr><th>Path</th><th>Owner:Group</th><th>Mode</th><th>ACLs</th></tr></thead>
        <tbody>
          {#each folders as f}
            <tr>
              <td><code>{f.path}</code></td>
              <td>{f.owner}:{f.group}</td>
              <td><code>{f.mode}</code></td>
              <td><span class="badge {f.hasAcls ? 'ok' : ''}">{f.hasAcls ? 'POSIX ACL' : 'Mode only'}</span></td>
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
