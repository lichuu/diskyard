<script lang="ts">
  import { onDestroy, untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { canChange, confirm, fail, refresh, toast, ui, warn } from '../lib/store.svelte';
  import { blankClient, blankShare, list } from '../lib/summary';
  import type { Access, ChangeResult, FolderList, FolderOption, NFSClient, Perm, Share, View, Volume } from '../lib/types';
  import Field from './Field.svelte';
  import FilePane from './FilePane.svelte';
  import FolderPicker from './FolderPicker.svelte';
  import FolderPerms from './FolderPerms.svelte';
  import Modal from './Modal.svelte';
  import ShareAudit from './ShareAudit.svelte';
  import ShareTimeMachine from './ShareTimeMachine.svelte';
  import ShareVolume from './ShareVolume.svelte';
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

  // On a new share the folder follows the name, until someone types a folder.
  let folderTyped = false;
  const root = untrack(() => data.shareRoots[0] || '');
  function named(v: string) {
    draft.name = v;
    if (!existing && !folderTyped && root) draft.path = `${root}/${v.trim().toLowerCase().replace(/[^a-z0-9._-]+/g, '-')}`;
  }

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
  let folderPerms = $state(false);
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
        verdict = e.detail?.missingFolder && canChange()
          ? { text: 'Everything else is ready. The files are shown here once the folder exists.', hint: true }
          : untouched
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
  // What the saved share's folder is on disk: decides whether it can have a
  // limit and snapshots, and so whether clients can be shown those snapshots.
  let volume = $state<Volume | null>(null);
  if (original && untrack(() => features?.volumes)) {
    api<Volume>('GET', `shares/${encodeURIComponent(original)}/volume`)
      .then((v) => open && (volume = v))
      .catch(() => {});
  }
  // Only what is known about the saved folder applies; a changed folder is judged by the server on save.
  const sameFolder = $derived(!!existing && draft.path === existing.path);
  const pv = $derived(sameFolder ? volume?.previousVersions : undefined);
  const ns = $derived(sameFolder ? volume?.nfsSnapshots : undefined);

  function setPreviousVersions(on: boolean) {
    draft.smb.previousVersions = on;
    if (!on) draft.smb.previousVersionsFrom = '';
  }
  function setBrowseSnapshots(on: boolean) {
    draft.nfs.browseSnapshots = on;
    if (!on) draft.nfs.snapshotsFrom = '';
  }

  // How a folder that is not there yet can be made, and whether it can have a limit.
  let options = $state<FolderOption[]>([]);
  let makeAs = $state<FolderOption['kind']>('directory');
  let limitGB = $state('');
  const chosen = $derived(options.find((o) => o.kind === makeAs));
  const makeNames: Record<string, string> = { directory: 'Plain folder', dataset: 'ZFS dataset', subvolume: 'Btrfs subvolume' };
  const makeNotes = (o: FolderOption) =>
    o.kind === 'directory' ? 'No snapshots or size limit of its own, and it cannot be converted later.'
      : o.canLimit ? 'Its own snapshots and size limit.'
      : o.kind === 'subvolume' ? 'Its own snapshots. No size limit, because Btrfs quotas are off here.'
      : 'Its own snapshots. No size limit here.';
  $effect(() => {
    const path = missingFolder;
    options = [];
    makeAs = 'directory';
    if (!path || !features?.volumes) return;
    api<{ options: FolderOption[] | null }>('GET', 'folders/options?path=' + encodeURIComponent(path))
      .then((r) => {
        if (!open || missingFolder !== path) return;
        // What can hold snapshots comes first and is chosen: it cannot be had later.
        const can = (r.options ?? []).filter((o) => o.available);
        options = can.length < 2 ? [] : [...can.filter((o) => o.kind !== 'directory'), ...can.filter((o) => o.kind === 'directory')];
        if (options.length) makeAs = options[0].kind;
      })
      .catch(() => {});
  });

  const several = $derived((connected?.sessions ?? 0) > 1 || (connected?.users?.length ?? 0) > 1);

  async function save(e: SubmitEvent) {
    e.preventDefault();
    saving = true;
    if (missingFolder && canChange()) {
      try {
        await makeFolder();
      } catch (err) {
        saving = false;
        const a = asApiError(err);
        if (a.status === 401) {
          onclose();
          fail(a);
        } else verdict = { text: 'The folder was not made: ' + a.message, hint: false };
        return;
      }
    }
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

  // Makes the folder that is not there yet; throws what the server said.
  async function makeFolder() {
    const gb = Number(limitGB);
    if (chosen?.canLimit && limitGB.trim() && !(Number.isFinite(gb) && gb > 0)) {
      throw new Error('type the size limit in gigabytes, such as 500, or leave it empty.');
    }
    await api('POST', 'folders', {
      path: missingFolder, group: 'users', mode: '2775',
      ...(options.length ? { kind: makeAs } : {}),
      ...(chosen?.canLimit && limitGB.trim() ? { limitBytes: Math.round(gb * 1e9) } : {}),
    });
    limitGB = '';
    again++;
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
            <Field label="Name" value={draft.name} oninput={(e: Event) => named((e.currentTarget as HTMLInputElement).value)} hint="What people see when they connect." required maxlength={63} />
            <Field label="Comment" bind:value={draft.comment} hint="Optional." maxlength={200} />
          </div>
          <div class="with-button">
            <Field label="Folder" bind:value={draft.path} oninput={() => (folderTyped = true)} hint={`A folder inside ${list(data.shareRoots)}.`} class="path" required />
            <button class="btn" type="button" onclick={() => (picking = true)}>Browse</button>
          </div>
          {#if missingFolder && canChange()}
            <div class="newfolder" role="group" aria-label="New folder">
              <p><b>This folder is new.</b> It is made when you save the share.</p>
              {#if options.length}
                <div class="choices compact" role="radiogroup" aria-label="Make the folder as">
                  {#each options as o (o.kind)}
                    <label class="choice">
                      <input type="radio" name="makeas" aria-label={makeNames[o.kind]} aria-describedby={`make-${o.kind}`} checked={makeAs === o.kind} onchange={() => (makeAs = o.kind)} />
                      <b>{makeNames[o.kind]}{#if o.dataset}{' '}<span class="path">{o.dataset}</span>{/if}</b>
                      <small id={`make-${o.kind}`}>{makeNotes(o)}</small>
                    </label>
                  {/each}
                </div>
                {#if chosen?.canLimit}
                  <label class="field limitfield"><span>Size limit</span>
                    <span class="unit"><input type="text" inputmode="decimal" aria-label="Size limit in GB" placeholder="No limit" autocomplete="off" bind:value={limitGB} /><span>GB</span></span>
                  </label>
                {/if}
              {/if}
            </div>
          {/if}
          {#if volume && sameFolder}
            <ShareVolume share={original} {volume} onchange={(v) => (volume = v)} />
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
                <small>Deleted files move to a hidden .recycle folder in the share. Nothing empties it.</small></span>
            </label>

            {#if features?.previousVersions}
              {@const blocked = !!pv && !pv.canEnable && !draft.smb.previousVersions}
              <label class="check tall">
                <input type="checkbox" aria-label="Show snapshots as Previous Versions" disabled={blocked}
                  checked={!!draft.smb.previousVersions} onchange={(e) => setPreviousVersions(e.currentTarget.checked)} />
                <span>Show snapshots as Previous Versions
                  <small>{blocked ? pv?.reason : pv?.where || 'Earlier versions of a file can be opened from Windows. Needs a ZFS dataset or a Btrfs subvolume.'}</small></span>
              </label>
            {/if}

            {#if features?.timeMachine}
              <ShareTimeMachine smb={draft.smb} saved={existing?.smb.timeMachine ? original : ''} />
            {/if}

            <details open={!!(draft.smb.forceUser || draft.smb.forceGroup || draft.smb.createMask || draft.smb.directoryMask)}>
              <summary>File ownership and permissions</summary>
              <div class="group">
                <p class="hint">Leave empty unless every file must be owned by one account, for example for containers.</p>
                <div class="pair">
                  <Field label="Write files as user" bind:value={draft.smb.forceUser} placeholder="nobody" />
                  <Field label="Write files as group" bind:value={draft.smb.forceGroup} placeholder="users" />
                </div>
                <div class="pair">
                  <Field label="Permissions for new files" bind:value={draft.smb.createMask} placeholder="0664" inputmode="numeric" />
                  <Field label="Permissions for new folders" bind:value={draft.smb.directoryMask} placeholder="0775" inputmode="numeric" />
                </div>
                {#if existing && sameFolder}
                  <p class="hint with-link">Who may open the folder itself is set on the folder.
                    <button class="btn" type="button" onclick={() => (folderPerms = true)}>Folder permissions</button></p>
                {/if}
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
            <p class="hint">NFS trusts the client’s address, not a password. List who may mount this folder.</p>
            <div class="clients">
              {#each clients as c, i}
                {@render client(c, i)}
              {/each}
            </div>
            <div><button class="btn" type="button" onclick={() => clients.push(blankClient())}>Add a client</button></div>
            {#if features?.nfsSnapshots}
              {@const blocked = !!ns && !ns.canEnable && !draft.nfs.browseSnapshots}
              <label class="check tall">
                <input type="checkbox" aria-label="Let NFS clients browse snapshots" disabled={blocked}
                  checked={!!draft.nfs.browseSnapshots} onchange={(e) => setBrowseSnapshots(e.currentTarget.checked)} />
                <span>Let NFS clients browse snapshots
                  <small>{blocked ? ns?.reason : ns?.where || 'Clients can read earlier versions under the mount. Needs a ZFS dataset or a Btrfs subvolume.'}
                    {#if !blocked && volume?.filesystem === 'zfs' && sameFolder}While this is on, clients can also enter any other filesystem mounted inside this folder.{/if}</small></span>
              </label>
            {/if}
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
        <p class="hint">The two files diskyard keeps, as they would be after saving. Changed lines are marked.</p>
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
          <small>Samba applies most changes to new connections only. Disconnecting applies them now; a file being saved at that moment can be lost.</small></span>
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
    onpick={(p) => { draft.path = p; folderTyped = true; picking = false; again++; }} />
{/if}

{#if auditing}<ShareAudit share={original} onclose={() => (auditing = false)} />{/if}

{#if folderPerms && existing}
  <FolderPerms path={existing.path} onclose={() => (folderPerms = false)} />
{/if}
