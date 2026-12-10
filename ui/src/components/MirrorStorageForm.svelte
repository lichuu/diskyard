<script lang="ts">
  // Adding or changing cloud storage set on the page: Backblaze B2 or an
  // S3-compatible provider (admins only). Keys are typed here and sent once;
  // the server keeps them in a file only root reads and never sends them
  // back, only whether each is set. Other providers (Google Drive, OneDrive,
  // Dropbox and the rest) are set up with rclone config on the server.
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { fail, toast } from '../lib/store.svelte';
  import type { RemoteSetting } from '../lib/types';
  import Field from './Field.svelte';
  import Modal from './Modal.svelte';

  let { editing, providers, onclose, onsaved }: {
    editing: RemoteSetting | null;
    providers: string[];
    onclose: () => void;
    onsaved: () => void;
  } = $props();

  const isNew = untrack(() => !editing);
  const e0 = untrack(() => editing);
  let r = $state({
    name: e0?.name ?? '',
    kind: (e0?.kind ?? 'b2') as 'b2' | 's3',
    provider: e0?.provider || 'Other',
    endpoint: e0?.endpoint ?? '',
    region: e0?.region ?? '',
  });
  const have: Record<string, boolean> = untrack(() => ({ ...(e0?.keys ?? {}) }));
  let typed = $state<Record<string, string>>({});
  let replacing = $state<Record<string, boolean>>({});
  let error = $state('');
  let saving = $state(false);

  type Key = { id: string; title: string };
  const keys = $derived<Key[]>(r.kind === 'b2'
    ? [{ id: 'keyId', title: 'Key ID' }, { id: 'applicationKey', title: 'Application key' }]
    : [{ id: 'accessKeyId', title: 'Access key ID' }, { id: 'secretAccessKey', title: 'Secret access key' }]);

  async function save(e: SubmitEvent) {
    e.preventDefault();
    error = '';
    const sent: Record<string, string> = {};
    for (const k of keys) {
      if ((!have[k.id] || replacing[k.id]) && typed[k.id]) sent[k.id] = typed[k.id];
    }
    if (!r.name.trim()) error = 'Type a name for the storage, such as b2 or offsite.';
    else if (keys.some((k) => !have[k.id] && !sent[k.id])) error = `Type the ${keys.map((k) => k.title.toLowerCase()).join(' and the ')}.`;
    if (error) return;
    saving = true;
    const s3 = r.kind === 's3';
    const body = {
      name: r.name.trim(), kind: r.kind, provider: s3 ? r.provider : '', endpoint: s3 ? r.endpoint.trim() : '',
      region: s3 ? r.region.trim() : '', keys: sent,
    };
    try {
      if (isNew) await api('POST', 'settings/mirrors/remotes', body);
      else await api('PUT', `settings/mirrors/remotes/${encodeURIComponent(e0!.name)}`, body);
      toast(isNew ? `Added ${body.name}` : `Saved ${body.name}`);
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

  const title = isNew ? 'Add B2 or S3 storage' : `Edit ${untrack(() => e0!.name)}`;
</script>

<Modal kind="confirm" label={title} {onclose}>
  <form class="settings-form mirror-storage-form" onsubmit={save} novalidate>
    <h2>{title}</h2>
    <p class="small muted">Google Drive, OneDrive, Dropbox and others sign in through a browser, so they are set up with <span class="path">rclone config</span> on the server, then show here by themselves. <a href="#/help/mirrors/storage" target="_blank" rel="noopener">Help</a></p>
    <Field label="Name" bind:value={r.name} placeholder="offsite" hint={isNew ? 'A letter, then letters, digits and underscores. Mirrors use it as NAME:bucket/path.' : 'The name cannot be changed: mirrors send to it by name.'} maxlength={32} readonly={!isNew} required />
    <label class="field"><span>Kind</span>
      <select bind:value={r.kind} aria-label="Kind" disabled={!isNew}>
        <option value="b2">Backblaze B2</option>
        <option value="s3">S3-compatible</option>
      </select>
    </label>
    {#if r.kind === 's3'}
      <label class="field"><span>Provider</span>
        <select bind:value={r.provider} aria-label="Provider">
          {#each providers as p (p)}<option value={p}>{p === 'Other' ? 'Another S3-compatible provider' : p}</option>{/each}
        </select>
      </label>
      <Field label="Endpoint" bind:value={r.endpoint} placeholder="https://s3.example.com" hint={r.provider === 'AWS' ? 'Optional for AWS.' : 'The S3 address the provider’s documentation gives.'} />
      <Field label="Region" bind:value={r.region} placeholder="us-east-1" hint="Optional. Some providers want auto." />
    {/if}
    {#each keys as k (k.id)}
      {#if have[k.id] && !replacing[k.id]}
        <div class="field setsecret">
          <span>{k.title}</span>
          <div class="row"><span class="muted">Set</span><button class="btn quiet" type="button" aria-label={`Replace ${k.title.toLowerCase()}`} onclick={() => (replacing[k.id] = true)}>Replace</button></div>
        </div>
      {:else}
        <label class="field"><span>{k.title}</span>
          <input type="password" bind:value={typed[k.id]} autocomplete="new-password" spellcheck="false" />
        </label>
      {/if}
    {/each}
    <p class="small muted">The keys stay on this server in a file only root can read. Give diskyard a key that reaches only this bucket.</p>

    <p class="error" role="alert">{error}</p>
    <div class="foot">
      <div class="spacer"></div>
      <button class="btn" type="button" onclick={onclose}>Cancel</button>
      <button class="btn primary" type="submit" disabled={saving}>{saving ? 'Saving…' : isNew ? 'Add storage' : 'Save'}</button>
    </div>
  </form>
</Modal>
