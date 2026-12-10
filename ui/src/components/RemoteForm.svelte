<script lang="ts">
  // Adding or changing a folder from another server (admins only). The
  // password is typed here and sent once: the server never sends it back,
  // only whether it is set. There is no box for mount options: what can be
  // set is below, and the rest is fixed (DESIGN.md).
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { fail, toast } from '../lib/store.svelte';
  import type { RemoteFolder, RemoteInput, RemotesView } from '../lib/types';
  import Field from './Field.svelte';
  import FolderPicker from './FolderPicker.svelte';
  import Modal from './Modal.svelte';

  let { editing, view, roots, onclose, onsaved }: {
    editing: RemoteFolder | null;
    view: RemotesView;
    roots: string[];
    onclose: () => void;
    onsaved: () => void;
  } = $props();

  const e0 = untrack(() => editing);
  const isNew = !e0;
  const owners = untrack(() => view.owners);
  const groups = untrack(() => view.groups);
  let r = $state({
    protocol: (e0?.protocol ?? 'smb') as 'smb' | 'nfs',
    server: e0?.server ?? '',
    share: e0?.share ?? '',
    subfolder: e0?.subfolder ?? '',
    export: e0?.export ?? '',
    mountPoint: e0?.mountPoint ?? '',
    readOnly: e0?.readOnly ?? false,
    allowExec: e0?.allowExec ?? false,
    onDemand: e0?.onDemand ?? false,
    version: e0?.version ?? '',
    user: e0?.user ?? '',
    domain: e0?.domain ?? '',
    owner: e0?.owner || (owners.find((o) => o !== 'nobody') ?? 'nobody'),
    group: e0?.group || (groups.includes('users') ? 'users' : groups[0] ?? ''),
  });
  const hadPassword = !!e0?.secrets?.password;
  let replacing = $state(false);
  let password = $state('');
  let error = $state('');
  let saving = $state(false);
  let picking = $state(false);

  const versions = $derived(untrack(() => view.versions)[r.protocol] ?? ['']);
  // The version offered for one protocol is not one of the other's.
  $effect(() => {
    if (!versions.includes(r.version)) r.version = '';
  });
  const serverChanged = $derived(!isNew && r.protocol === 'smb' && r.server.trim().toLowerCase() !== (e0?.server ?? '').toLowerCase());
  const askPassword = $derived(r.protocol === 'smb' && (!hadPassword || replacing || serverChanged));
  const smbTool = untrack(() => view.tools.smb);
  const nfsTool = untrack(() => view.tools.nfs);

  function body(): RemoteInput {
    const out: RemoteInput = {
      protocol: r.protocol, server: r.server.trim(), mountPoint: r.mountPoint.trim(),
      readOnly: r.readOnly, allowExec: r.allowExec, onDemand: r.onDemand, version: r.version,
    };
    if (r.protocol === 'smb') {
      Object.assign(out, { share: r.share.trim(), subfolder: r.subfolder.trim(), user: r.user.trim(), domain: r.domain.trim(), owner: r.owner, group: r.group });
      if (askPassword && password) out.password = password;
    } else {
      out.export = r.export.trim();
    }
    return out;
  }

  function check(): string {
    if (!r.server.trim()) return 'Enter the server’s name or address.';
    if (r.protocol === 'smb') {
      if (!r.share.trim()) return 'Enter the share name.';
      if (!r.user.trim()) return 'Enter the user name.';
      if (askPassword && !password) return serverChanged ? 'The server changed. Enter the password again.' : 'Enter the password.';
    } else if (!r.export.trim()) return 'Enter the export path, such as /export/media.';
    if (!r.mountPoint.trim()) return 'Choose the folder here.';
    return '';
  }

  async function save(e: SubmitEvent) {
    e.preventDefault();
    error = check();
    if (error) return;
    saving = true;
    try {
      const v = isNew
        ? await api<RemoteFolder>('POST', 'remotes', body())
        : await api<RemoteFolder>('PUT', `remotes/${encodeURIComponent(e0!.id)}`, body());
      toast(isNew ? `Connected ${v.source} at ${v.mountPoint}` : `Saved ${v.mountPoint}`);
      onsaved();
      onclose();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else error = a.message;
    }
    saving = false;
  }

  const title = isNew ? 'Add a folder from another server' : `Edit ${untrack(() => e0!.mountPoint)}`;
</script>

<Modal kind="confirm" label={title} {onclose}>
  <form class="settings-form remote-form" onsubmit={save} novalidate>
    <h2>{title}</h2>

    {#if isNew}
      <div class="choices compact remote-kind" role="radiogroup" aria-label="Kind of server">
        <label class="choice"><input type="radio" aria-label="Windows or Samba share" name="remote-protocol" value="smb" bind:group={r.protocol} /><b>Windows or Samba share</b>{#if smbTool && !smbTool.installed}<small>Needs {smbTool.package}.</small>{/if}</label>
        <label class="choice"><input type="radio" aria-label="NFS export" name="remote-protocol" value="nfs" bind:group={r.protocol} /><b>NFS export</b>{#if nfsTool && !nfsTool.installed}<small>Needs {nfsTool.package}.</small>{/if}</label>
      </div>
    {/if}

    <Field label="Server" bind:value={r.server} placeholder={r.protocol === 'smb' ? 'nas.example.com' : '192.0.2.10'} maxlength={253} required />
    {#if r.protocol === 'smb'}
      <div class="pair">
        <Field label="Share" bind:value={r.share} placeholder="Photos" maxlength={80} required />
        <Field label="Folder inside it" bind:value={r.subfolder} placeholder="2024/Holiday" hint="Optional." maxlength={255} />
      </div>
      <div class="pair">
        <Field label="User" bind:value={r.user} placeholder="alice" maxlength={104} required />
        <Field label="Domain" bind:value={r.domain} hint="Optional." maxlength={255} />
      </div>
      {#if !askPassword}
        <div class="field setsecret">
          <span>Password</span>
          <div class="row"><span class="muted">Set</span><button class="btn quiet" type="button" aria-label="Replace password" onclick={() => (replacing = true)}>Replace</button></div>
        </div>
      {:else}
        <label class="field"><span>Password</span>
          <input type="password" aria-label="Password" bind:value={password} autocomplete="new-password" spellcheck="false" maxlength={256} />
          {#if serverChanged}<span class="hint">The server changed. Enter the password again.</span>{/if}
        </label>
      {/if}
    {:else}
      <Field label="Export" bind:value={r.export} placeholder="/export/media" maxlength={1024} required />
    {/if}

    <div class="field mountpoint">
      <label for="remote-where">Folder here</label>
      <div class="row">
        <input id="remote-where" aria-label="Folder here" class="path" type="text" bind:value={r.mountPoint} readonly={!isNew} spellcheck="false" autocomplete="off" placeholder={roots[0] ? `${roots[0]}/…` : '/srv/…'} />
        {#if isNew}<button class="btn" type="button" onclick={() => (picking = true)}>Choose…</button>{/if}
      </div>
      <span class="hint">{isNew ? `An empty or new folder in ${roots.join(' or ') || 'the share roots'}, not a shared folder.` : 'Can’t be changed.'}</span>
    </div>

    <label class="field version"><span>Version</span>
      <select bind:value={r.version} aria-label="Version">
        {#each versions as v (v)}<option value={v}>{v === '' ? 'Automatic' : `${r.protocol === 'smb' ? 'SMB' : 'NFS'} ${v}`}</option>{/each}
      </select>
    </label>
    {#if r.protocol === 'smb'}
      {#if view.choicesError}<p class="bad small">{view.choicesError}</p>{/if}
      <div class="pair">
        <label class="field"><span>Files belong to</span>
          <select bind:value={r.owner} aria-label="Files belong to">
            {#each owners as o (o)}<option value={o}>{o}</option>{/each}
          </select>
        </label>
        <label class="field"><span>Group</span>
          <select bind:value={r.group} aria-label="Group">
            {#each groups as g (g)}<option value={g}>{g}</option>{/each}
          </select>
        </label>
      </div>
      <p class="hint ownhint">Shown as the owner of every file here. The other server still decides access.</p>
    {/if}

    <label class="check tall"><input type="checkbox" aria-label="Read-only" bind:checked={r.readOnly} /><span>Read-only</span></label>
    <label class="check tall"><input type="checkbox" aria-label="Connect when first used" bind:checked={r.onDemand} /><span>Connect when first used</span></label>
    <label class="check tall"><input type="checkbox" aria-label="Allow running programs stored there" bind:checked={r.allowExec} /><span>Allow running programs stored there</span></label>
    {#if r.allowExec}
      <p class="verdict">Anyone who can write to {r.server.trim() || 'that server'} could then run programs on this server. Leave this off unless you need it.</p>
    {/if}

    <p class="error" role="alert">{error}</p>
    <div class="foot">
      <button class="btn" type="button" onclick={onclose}>Cancel</button>
      <button class="btn primary" type="submit" disabled={saving}>{saving ? 'Connecting…' : isNew ? 'Add folder' : 'Save'}</button>
    </div>
  </form>
</Modal>

{#if picking}
  <FolderPicker start={r.mountPoint || roots[0] || ''} {roots} onpick={(p) => { r.mountPoint = p; picking = false; }} onclose={() => (picking = false)} />
{/if}
