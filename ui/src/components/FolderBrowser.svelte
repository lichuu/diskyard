<script lang="ts">
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { fail } from '../lib/store.svelte';
  import type { FolderList } from '../lib/types';
  import FolderPerms from './FolderPerms.svelte';

  // The folders inside the share roots, one level at a time, each with who
  // may open it.
  let { roots }: { roots: string[] } = $props();

  let here = $state(untrack(() => roots[0] ?? ''));
  let listing = $state<FolderList | null>(null);
  let error = $state('');
  let perms = $state('');

  const isRoot = (p: string) => roots.includes(p);
  const parent = (p: string) => p.slice(0, p.lastIndexOf('/')) || '/';

  async function load(path: string) {
    error = '';
    try {
      listing = await api<FolderList>('GET', 'folders?path=' + encodeURIComponent(path));
      here = path;
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else error = a.message;
    }
  }
  $effect(() => {
    untrack(() => here && load(here));
  });
</script>

<section class="browse" aria-label="Folders">
  <div class="browse-head">
    <p class="path here">{here}</p>
    {#if !isRoot(here)}
      <button class="btn" type="button" aria-label="Permissions of this folder" onclick={() => (perms = here)}>Permissions</button>
    {/if}
  </div>
  <div class="rows">
    {#if !isRoot(here)}
      <div class="row"><button class="btn quiet" type="button" onclick={() => load(parent(here))}>Up one level</button></div>
    {:else if roots.length > 1}
      {#each roots.filter((r) => r !== here) as r (r)}
        <div class="row"><button class="btn quiet" type="button" onclick={() => load(r)}>Go to {r}</button></div>
      {/each}
    {/if}
    {#each listing?.entries ?? [] as f (f.name)}
      <div class="row">
        {#if f.link}
          <span class="who"><b>{f.name}</b> <small>A link; diskyard does not follow it.</small></span>
        {:else}
          <button class="who name" type="button" onclick={() => load(`${here}/${f.name}`)}><b>{f.name}</b></button>
          <div class="acts"><button class="btn" type="button" aria-label={`Permissions of ${f.name}`} onclick={() => (perms = `${here}/${f.name}`)}>Permissions</button></div>
        {/if}
      </div>
    {:else}
      {#if listing}<div class="row"><span class="muted">No folders inside this one.</span></div>{/if}
    {/each}
  </div>
  {#if listing?.truncated}<p class="muted small">Only the first 500 are shown.</p>{/if}
  <p class="error" role="alert">{error}</p>
</section>

{#if perms}
  <FolderPerms path={perms} onclose={() => (perms = '')} />
{/if}
