<script lang="ts">
  import { onDestroy, untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { canChange, confirm, fail, refresh, toast, ui, warn } from '../lib/store.svelte';
  import { blankClient, blankShare, list } from '../lib/summary';
  import type { Access, ChangeResult, FolderList, NFSClient, Perm, Share, View } from '../lib/types';
  import Field from './Field.svelte';
  import FilePane from './FilePane.svelte';
  import FolderPicker from './FolderPicker.svelte';
  import Modal from './Modal.svelte';
  import ShareAudit from './ShareAudit.svelte';
  import SmbExtras from './SmbExtras.svelte';

  let { data, existing, onclose }: { data: View; existing: Share | null; onclose: () => void } = $props();

  // The editor works on its own copy; nothing changes until Save.
  const original = untrack(() => (existing ? existing.name : ''));
  const draft = $state<Share>(untrack(() => (existing ? JSON.parse(JSON.stringify(existing)) : blankShare(data.shareRoots[0] || ''))));
  draft.smb.users ??= {};
  draft.nfs.clients ??= [];
  const users = $derived(draft.smb.users!);
  const clients = $derived(draft.nfs.clients!);

  // Accounts diskyard does not manage cannot be put on a share.
  const people = $derived((data.users || []).filter((u) => !u.unsupported));

  const choices: [Access, string, string][] = [
    ['private', 'Only people you choose', 'Each person signs in and gets read or read-write access.'],
    ['secure', 'Everyone reads, chosen people write', 'No sign-in to read. The people you choose sign in to write.'],
    ['public', 'Everyone reads and writes', 'No sign-in at all. Anyone on the network can change files.'],
  ];

  function choose(id: Access) {
    draft.smb.access = id;
    // Keep only what the new mode can express.
    if (id === 'public') draft.smb.users = {};
    if (id === 'secure') for (const u of Object.keys(users)) if (users[u] !== 'rw') delete users[u];
  }

  function setAccess(name: string, value: string) {
    if (value) users[name] = value as Perm;
    else delete users[name];
  }

  function toggleNFS(on: boolean) {
    draft.nfs.enabled = on;
    if (on && !clients.length) clients.push(blankClient());
  }

  const numberOrNull = (v: string) => (v === '' ? null : Number(v));

  // The preview asks the server what the files would look like with this draft.
  // The server's validation is the only validation, so its sentence is shown as is.
  let preview = $state<{ samba: string; nfs: string; warnings?: string[] | null } | null>(null);
  let verdict = $state<{ text: string; hint: boolean } | null>(null);
  let saving = $state(false);
  // Set when the only thing wrong is that the folder is not there yet.
  let missingFolder = $state('');
  let picking = $state(false);
  let again = $state(0);
  let seq = 0;
  let open = true;
  onDestroy(() => (open = false));

  $effect(() => {
    const body = JSON.stringify({ share: draft, original });
    void again;
    const mine = ++seq;
    const timer = setTimeout(async () => {
      try {
        const res = await api<{ samba: string; nfs: string; warnings?: string[] | null }>('POST', 'preview', JSON.parse(body));
        if (mine !== seq || !open) return;
        preview = res;
        verdict = null;
      } catch (err) {
        if (mine !== seq || !open) return;
        const e = asApiError(err);
        if (e.status === 401) {
          onclose();
          fail(e);
          return;
        }
        // A share that was only just opened is unfinished, not wrong.
        const untouched = !existing && (!draft.name || draft.path.endsWith('/'));
        verdict = untouched
          ? { text: 'Give the share a name and a folder to see what would be written.', hint: true }
          : { text: 'Not ready to save: ' + e.message, hint: false };
      }
    }, 250);
    return () => clearTimeout(timer);
  });

  // Who is connected to this share over SMB right now. Samba only applies
  // most settings to new connections, so saving can offer to cut them off.
  const admin = $derived(canChange());
  const features = $derived(ui.session?.features);
  let connected = $state<{ sessions: number; users: string[] | null } | null>(null);
  let disconnect = $state(false);
  let auditing = $state(false);
  if (original && untrack(() => features?.disconnect)) {
    api<{ sessions: number; users: string[] | null }>('GET', `shares/${encodeURIComponent(original)}/clients`)
      .then((r) => open && (connected = r))
      .catch(() => {});
  }
  const who = $derived.by(() => {
    const n = connected?.sessions ?? 0;
    if (!n) return '';
    const names = connected?.users ?? [];
    return names.length ? list(names) : n === 1 ? 'One person' : `${n} people`;
  });
  const several = $derived((connected?.sessions ?? 0) > 1 || (connected?.users?.length ?? 0) > 1);

  async function save(e: SubmitEvent) {
    e.preventDefault();
    saving = true;
    try {
      const body = { revision: data.revision, share: $state.snapshot(draft), ...(existing && disconnect && who ? { disconnect: true } : {}) };
      const res = existing
        ? await api<ChangeResult>('PUT', `shares/${encodeURIComponent(original)}`, body)
        : await api<ChangeResult>('POST', 'shares', body);
      onclose();
      toast(`Saved share ${draft.name}`);
      warn(res.warnings);
      if (res.disconnect?.message) toast(res.disconnect.message, !!res.disconnect.error);
      refresh();
    } catch (err) {
      saving = false;
      const a = asApiError(err);
      if (a.code === 'stale') {
        toast('The shares changed since this page loaded. Close this, check the list and try again.', true);
      } else if (a.status === 401) {
        onclose();
        fail(a);
      } else {
        verdict = { text: 'Not saved: ' + a.message, hint: false };
      }
    }
  }

  // Whether the folder exists is asked on its own, not read from the preview:
  // the preview stops at the first thing wrong, which for a new share is
  // usually something else, and a missing folder is the one thing we can fix
  // with a button.
  $effect(() => {
    const path = draft.path.length > 1 ? draft.path.replace(/\/+$/, '') : draft.path;
    void again;
    const cut = path.lastIndexOf('/');
    const parent = path.slice(0, cut) || '/';
    const name = path.slice(cut + 1);
    if (!name || data.shareRoots.includes(path)) {
      missingFolder = '';
      return;
    }
    const timer = setTimeout(async () => {
      try {
        const list = await api<FolderList>('GET', 'folders?path=' + encodeURIComponent(parent));
        if (!open) return;
        missingFolder = (list.entries ?? []).some((f) => f.name === name) ? '' : path;
      } catch {
        // The parent is missing too, or outside the share roots: the preview says which.
        if (open) missingFolder = '';
      }
    }, 300);
    return () => clearTimeout(timer);
  });

  async function createFolder() {
    try {
      await api('POST', 'folders', { path: missingFolder, group: 'users', mode: '2775' });
      toast(`Created ${missingFolder}`);
      again++;
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else verdict = { text: 'The folder was not created: ' + a.message, hint: false };
    }
  }

  async function remove() {
    const ok = await confirm(
      `Delete share ${original}?`,
      who
        ? `${who} ${several ? 'are' : 'is'} connected to it right now and will be cut off; a file being saved at that moment can be lost. The files in ${existing!.path} are not touched.`
        : `Nobody is connected to it right now. The files in ${existing!.path} are not touched.`,
      'Delete share',
    );
    if (!ok) return;
    try {
      const res = await api<ChangeResult>('DELETE', `shares/${encodeURIComponent(original)}?revision=${data.revision}${who ? '&disconnect=1' : ''}`);
      onclose();
      toast(`Deleted share ${original}`);
      warn(res.warnings);
    } catch (err) {
      fail(err);
    }
    refresh();
  }
</script>

{#snippet client(c: NFSClient, i: number)}
  <div class="client">
    <div class="line">
      <label class="field">
        <span>Client</span>
        <input type="text" class="path" aria-label="Client" value={c.host} oninput={(e) => (c.host = e.currentTarget.value.trim())}
          spellcheck="false" autocomplete="off" placeholder="192.168.1.20 or 192.168.1.0/24" />
      </label>
      <label class="field"><span>Access</span>
        <select aria-label="Access" value={c.readOnly ? 'ro' : 'rw'} onchange={(e) => (c.readOnly = e.currentTarget.value === 'ro')}>
          <option value="rw">Read and write</option>
          <option value="ro">Read only</option>
        </select>
      </label>
      <button class="btn quiet danger" type="button" aria-label={`Remove client ${c.host || i + 1}`} onclick={() => clients.splice(i, 1)}>Remove</button>
    </div>
    <label class="field"><span>Root on the client is</span>
      <select bind:value={c.squash}>
        <option value="root">Treated as an anonymous user (safest)</option>
        <option value="none">Kept as root</option>
        <option value="all">Every user becomes anonymous</option>
      </select>
    </label>
    <details open={c.anonUid != null || c.anonGid != null || c.async}>
      <summary>Anonymous account and write mode</summary>
      <div class="group">
        <div class="pair">
          <label class="field"><span>Anonymous user id</span>
            <input type="number" min="0" max="4294967294" placeholder="default" value={c.anonUid ?? ''}
              oninput={(e) => (c.anonUid = numberOrNull(e.currentTarget.value))} />
          </label>
          <label class="field"><span>Anonymous group id</span>
            <input type="number" min="0" max="4294967294" placeholder="default" value={c.anonGid ?? ''}
              oninput={(e) => (c.anonGid = numberOrNull(e.currentTarget.value))} />
          </label>
        </div>
        <label class="check">
          <input type="checkbox" bind:checked={c.async} />
          Confirm writes before they reach the disk (faster, can lose data in a power cut)
        </label>
      </div>
    </details>
  </div>
{/snippet}

<Modal kind="editor" label={existing ? `Share ${original}` : 'New share'} {onclose}>
  <form method="dialog" novalidate onsubmit={save}>
    <div class="bar">
      <h2>{existing ? `Share ${original}` : 'New share'}</h2>
      <div class="spacer"></div>
      <button class="btn quiet" type="button" onclick={onclose}>Close</button>
    </div>

    <div class="body">
      <div class="fields">
        <div class="group">
          <div class="pair">
            <Field label="Name" bind:value={draft.name} hint="What people see when they connect." required maxlength={63} />
            <Field label="Comment" bind:value={draft.comment} hint="Optional." maxlength={200} />
          </div>
          <div class="with-button">
            <Field label="Folder" bind:value={draft.path} hint={`A folder inside ${list(data.shareRoots)}.`} class="path" required />
            <button class="btn" type="button" onclick={() => (picking = true)}>Browse</button>
          </div>
          {#if missingFolder && canChange()}
            <div class="offer">
              <span><span class="path">{missingFolder}</span> does not exist yet.</span>
              <button class="btn" type="button" onclick={createFolder}>Create this folder</button>
            </div>
          {/if}
        </div>

        <fieldset>
          <div class="proto-head smb">
            <h3>SMB</h3>
            <span class="hint">Windows, macOS, phones, scanners</span>
            <label class="check">
              <input type="checkbox" aria-label="Share over SMB" bind:checked={draft.smb.enabled} />
              {draft.smb.enabled ? 'On' : 'Off'}
            </label>
          </div>
          {#if draft.smb.enabled}
            <div class="choices" role="radiogroup" aria-label="Who can connect">
              {#each choices as [id, title, desc] (id)}
                <label class="choice">
                  <input type="radio" name="access" aria-label={title} aria-describedby={`access-${id}`}
                    checked={draft.smb.access === id} onchange={() => choose(id)} />
                  <b>{title}</b><small id={`access-${id}`}>{desc}</small>
                </label>
              {/each}
            </div>

            {#if draft.smb.access !== 'public'}
              {#if data.users === null}
                <p class="hint">Share users could not be read: {data.usersError}</p>
              {:else if !people.length}
                <p class="hint">There are no share users yet. Add one under Users, then come back to give them access.</p>
              {:else}
                <div class="people">
                  {#each people as u (u.name)}
                    <div class="person">
                      <b>{u.name}</b>
                      <select aria-label={`Access for ${u.name}`} value={users[u.name] || ''} onchange={(e) => setAccess(u.name, e.currentTarget.value)}>
                        {#if draft.smb.access === 'secure'}
                          <option value="">Read only</option>
                        {:else}
                          <option value="">No access</option>
                          <option value="ro">Read only</option>
                        {/if}
                        <option value="rw">Read and write</option>
                      </select>
                    </div>
                  {/each}
                </div>
              {/if}
            {/if}

            <label class="check">
              <input type="checkbox" bind:checked={draft.smb.browseable} />
              Show this share when someone browses the server
            </label>

            <label class="check tall">
              <input type="checkbox" aria-label="Keep deleted files in a recycle bin" checked={!!draft.smb.recycleBin} onchange={(e) => (draft.smb.recycleBin = e.currentTarget.checked)} />
              <span>Keep deleted files in a recycle bin
                <small>Files deleted over SMB move to a hidden .recycle folder inside the share. Nothing empties it; clear it out yourself.</small></span>
            </label>

            <details open={!!(draft.smb.forceUser || draft.smb.forceGroup || draft.smb.createMask || draft.smb.directoryMask)}>
              <summary>File ownership and permissions</summary>
              <div class="group">
                <p class="hint">Leave these empty unless files must be owned by one account whoever writes them, for example so containers can read them.</p>
                <div class="pair">
                  <Field label="Write files as user" bind:value={draft.smb.forceUser} placeholder="nobody" />
                  <Field label="Write files as group" bind:value={draft.smb.forceGroup} placeholder="users" />
                </div>
                <div class="pair">
                  <Field label="Permissions for new files" bind:value={draft.smb.createMask} placeholder="0664" inputmode="numeric" />
                  <Field label="Permissions for new folders" bind:value={draft.smb.directoryMask} placeholder="0775" inputmode="numeric" />
                </div>
              </div>
            </details>

            <SmbExtras smb={draft.smb} />
            {#if existing?.smb.audit && admin && features?.shareAudit}
              <div><button class="btn" type="button" onclick={() => (auditing = true)}>See recent changes</button></div>
            {/if}
          {/if}
        </fieldset>

        <fieldset>
          <div class="proto-head nfs">
            <h3>NFS</h3>
            <span class="hint">Linux machines and other servers</span>
            <label class="check">
              <input type="checkbox" aria-label="Share over NFS" checked={draft.nfs.enabled} onchange={(e) => toggleNFS(e.currentTarget.checked)} />
              {draft.nfs.enabled ? 'On' : 'Off'}
            </label>
          </div>
          {#if draft.nfs.enabled}
            <p class="hint">NFS trusts the client’s address, not a password. List each machine or network that may mount this folder.</p>
            <div class="clients">
              {#each clients as c, i}
                {@render client(c, i)}
              {/each}
            </div>
            <div><button class="btn" type="button" onclick={() => clients.push(blankClient())}>Add a client</button></div>
            <details open={draft.nfs.fsid > 0}>
              <summary>Filesystem id</summary>
              <label class="field"><span>fsid</span>
                <input type="number" min="1" max="2147483647" placeholder="not set" value={draft.nfs.fsid || ''}
                  oninput={(e) => (draft.nfs.fsid = Number(e.currentTarget.value) || 0)} />
                <span class="hint">Only needed for pooled filesystems such as mergerfs, which have no stable id of their own.</span>
              </label>
            </details>
          {/if}
        </fieldset>
      </div>

      <div class="written">
        <h3>What gets written</h3>
        <p class="hint">These are the two files diskyard keeps on the server, as they would be after saving. Changed lines are marked.</p>
        {#if verdict}
          <p class={verdict.hint ? 'verdict hint' : 'verdict'} role="status">{verdict.text}</p>
        {/if}
        {#each (!verdict && preview?.warnings) || [] as w (w)}
          <p class="verdict caution" role="status">{w}</p>
        {/each}
        {#if preview}
          <FilePane kind="smb" label="Samba" path={data.rendered.samba.path} content={preview.samba} current={data.rendered.samba.content} />
          <FilePane kind="nfs" label="NFS" path={data.rendered.nfs.path} content={preview.nfs} current={data.rendered.nfs.content} />
        {/if}
      </div>
    </div>

    {#if existing && who && canChange()}
      <label class="check tall cutoff">
        <input type="checkbox" aria-label="Disconnect people when saving" bind:checked={disconnect} />
        <span>{who} {several ? 'are' : 'is'} connected to this share. Disconnect {several ? 'them' : 'that person'} when saving
          <small>Samba applies most changes only to new connections. Disconnecting makes them take effect now; a file being saved at that moment can be lost.</small></span>
      </label>
    {/if}
    <div class="foot">
      {#if existing && canChange()}<button class="btn danger" type="button" onclick={remove}>Delete share</button>{/if}
      <div class="spacer"></div>
      <button class="btn" type="button" onclick={onclose}>{canChange() ? 'Cancel' : 'Close'}</button>
      {#if canChange()}<button class="btn primary" type="submit" disabled={saving}>Save share</button>{/if}
    </div>
  </form>
</Modal>

{#if picking}
  <FolderPicker start={draft.path} roots={data.shareRoots} onclose={() => (picking = false)}
    onpick={(p) => { draft.path = p; picking = false; again++; }} />
{/if}

{#if auditing}<ShareAudit share={original} onclose={() => (auditing = false)} />{/if}
