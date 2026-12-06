<script lang="ts">
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { canChange, fail } from '../lib/store.svelte';
  import type { FolderList } from '../lib/types';
  import Modal from './Modal.svelte';

  let { start, roots, onpick, onclose }: { start: string; roots: string[]; onpick: (path: string) => void; onclose: () => void } = $props();

  const isRoot = (p: string) => roots.includes(p);
  const inRoots = (p: string) => roots.some((r) => p === r || p.startsWith(r + '/'));
  const clean = (p: string) => (p.length > 1 ? p.replace(/\/+$/, '') : p);

  // Start where the field points if that is somewhere we may look, else at the first root.
  let here = $state(untrack(() => (inRoots(clean(start)) ? clean(start) : roots[0] || '')));
  let listing = $state<FolderList | null>(null);
  let error = $state('');
  let newName = $state('');
  let making = $state(false);

  async function load(path: string) {
    error = '';
    try {
      listing = await api<FolderList>('GET', 'folders?path=' + encodeURIComponent(path));
      here = path;
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else if (path !== roots[0] && !listing) {
        // The field pointed at a folder that is not there yet: start at the top instead.
        await load(roots[0] || '');
      } else error = a.message;
    }
  }
  $effect(() => {
    if (!listing && here) load(here);
  });

  const parent = (p: string) => p.slice(0, p.lastIndexOf('/')) || '/';

  async function make(e: SubmitEvent) {
    e.preventDefault();
    making = true;
    error = '';
    const path = `${here}/${newName.trim()}`;
    try {
      await api('POST', 'folders', { path, group: 'users', mode: '2775' });
      newName = '';
      onpick(path);
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else error = a.message;
    }
    making = false;
  }
</script>

<Modal kind="confirm" label="Choose a folder" {onclose}>
  <h2>Choose a folder</h2>
  <p class="path here">{here}</p>
  <div class="folders" role="list">
    {#if !isRoot(here)}
      <button class="folder up" type="button" onclick={() => load(parent(here))}>Up one level</button>
    {:else if roots.length > 1}
      {#each roots.filter((r) => r !== here) as r (r)}
        <button class="folder up" type="button" onclick={() => load(r)}>Go to {r}</button>
      {/each}
    {/if}
    {#if listing}
      {#each listing.entries ?? [] as f (f.name)}
        {#if f.link}
          <span class="folder link">{f.name} <small>a link; not followed</small></span>
        {:else}
          <button class="folder" type="button" onclick={() => load(`${here}/${f.name}`)}>{f.name}</button>
        {/if}
      {/each}
      {#if listing.owner}<p class="muted small">Group {listing.owner.group}, permissions {listing.owner.mode}.</p>{/if}
      {#if (listing.entries ?? []).length === 0}<p class="muted small">No folders inside this one.</p>{/if}
      {#if listing.truncated}<p class="muted small">Only the first 500 are shown.</p>{/if}
    {/if}
  </div>
  {#if canChange()}
    <form class="inline-form newfolder" onsubmit={make}>
      <label class="field"><span>New folder here</span>
        <input type="text" class="path" bind:value={newName} spellcheck="false" autocomplete="off" maxlength={255} />
      </label>
      <button class="btn" type="submit" disabled={making || !newName.trim()}>Create and use</button>
    </form>
  {/if}
  <p class="error" role="alert">{error}</p>
  <div class="foot">
    <button class="btn" type="button" onclick={onclose}>Cancel</button>
    <button class="btn primary" type="button" disabled={isRoot(here)} onclick={() => onpick(here)}>Use this folder</button>
  </div>
</Modal>
