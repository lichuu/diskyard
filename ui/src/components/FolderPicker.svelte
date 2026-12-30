<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr, requestError } from '../lib/client';
  import { folderBreadcrumbs, parentFolderPath } from '../lib/folderBrowser';
  import type { FolderEntry } from '../lib/shares';

  // Browse the share roots one level at a time and pick a folder at any depth.
  let {
    roots = [],
    currentPath = '',
    onSelect,
    onClose,
  }: {
    roots?: string[];
    currentPath?: string;
    onSelect: (path: string) => void;
    onClose: () => void;
  } = $props();

  let browsePath = $state('');
  let entries = $state<FolderEntry[]>([]);
  let loading = $state(false);
  let err = $state('');

  const crumbs = $derived(folderBreadcrumbs(browsePath, roots));

  let folderRequest = 0;
  async function open(path: string) {
    const request = ++folderRequest;
    loading = true;
    err = '';
    const res = await api.GET('/api/v1/folders', path ? { params: { query: { path } } } : {}).catch(requestError);
    if (request !== folderRequest) return;
    loading = false;
    if (res.error) {
      err = apiErr(res.error);
      return;
    }
    browsePath = path;
    entries = res.data?.folders ?? [];
  }

  // Start next to the folder already chosen, so its siblings are in view.
  $effect(() => {
    untrack(() => void open(parentFolderPath(currentPath, roots)));
  });
</script>

<div class="folder-picker stack">
  <nav class="row crumbs" aria-label="Folder path">
    {#each crumbs as c, idx}
      {#if idx > 0}<span class="muted">/</span>{/if}
      <button type="button" class="btn sm" disabled={loading || c.path === browsePath} onclick={() => open(c.path)}>
        {c.label}
      </button>
    {/each}
  </nav>

  {#if err}
    <div class="notice bad" style="margin: 0;">{err}</div>
  {:else if entries.length === 0 && !loading}
    <div class="muted" style="font-size: 12.5px;">
      {browsePath ? `No folders inside ${browsePath}.` : 'No folders under the share roots.'}
    </div>
  {:else}
    <ul class="entries" aria-busy={loading}>
      {#each entries as f (f.path)}
        <li>
          <button type="button" class="link" title="Show folders inside {f.path}" onclick={() => open(f.path)}>
            {f.name || f.path}/
          </button>
          <button type="button" class="btn {f.path === currentPath ? 'primary' : ''} sm" onclick={() => onSelect(f.path)}>
            Use
          </button>
        </li>
      {/each}
    </ul>
  {/if}

  <div class="row">
    {#if browsePath}
      <button type="button" class="btn primary sm" onclick={() => onSelect(browsePath)}>Use this folder</button>
    {/if}
    <button type="button" class="btn sm" onclick={onClose}>Close</button>
  </div>
</div>

<style>
  .folder-picker { gap: 10px; padding: 12px; border: 1px solid var(--border); border-radius: 8px; background: var(--bg); }
  .crumbs { gap: 4px; }
  .crumbs .btn { overflow-wrap: anywhere; text-align: left; }
  .entries { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 4px; max-height: 240px; overflow-y: auto; }
  .entries li { display: flex; align-items: center; justify-content: space-between; gap: 8px; padding: 4px 6px; border-bottom: 1px solid var(--border); }
  .link { all: unset; cursor: pointer; color: var(--accent); font-family: ui-monospace, monospace; font-size: 12.5px; overflow-wrap: anywhere; min-width: 0; }
  .link:hover { text-decoration: underline; }
</style>
