<script lang="ts">
  // Picks the folder a scheduled move works on: cards for a few folders, a
  // list for many, and the job's own folder even when it no longer qualifies.
  import { movableFolders, moveWords, type FolderRuleLike } from '../lib/protection';

  let {
    rules,
    value = $bindable(''),
    name = 'job-folder',
  }: { rules: FolderRuleLike[]; value?: string; name?: string } = $props();

  const options = $derived(movableFolders(rules));
  const missing = $derived(value !== '' && !options.some((r) => r.id === value));

  function hint(r: FolderRuleLike): string {
    const where = moveWords(r.rule?.direction);
    const goes = where ? `Files go ${where}` : '';
    return r.state && r.state !== 'active' ? `${goes}${goes ? ', ' : ''}${r.state}` : goes;
  }

  function path(r: FolderRuleLike | undefined): string {
    return r?.rule?.clientPath || 'A folder that is gone';
  }

  $effect(() => {
    if (value === '' && options.length > 0) value = options[0].id;
  });
</script>

{#if options.length === 0 && !missing}
  <p class="small">No folder has fast and slow storage yet. Set one up under Storage, Folders.</p>
{:else if options.length + (missing ? 1 : 0) <= 4}
  <div>
    <span class="field-title">Folder</span>
    <div class="choices">
      {#if missing}
        <label class="choice picked">
          <input type="radio" {name} checked />
          <span class="choice-text"><span>{path(rules.find((r) => r.id === value))}</span><span class="muted small">Cannot move files now</span></span>
        </label>
      {/if}
      {#each options as r (r.id)}
        <label class="choice" class:picked={value === r.id}>
          <input type="radio" {name} checked={value === r.id} onchange={() => (value = r.id)} />
          <span class="choice-text"><span>{path(r)}</span><span class="muted small">{hint(r)}</span></span>
        </label>
      {/each}
    </div>
  </div>
{:else}
  <label class="field">Folder
    <select bind:value required>
      {#if missing}
        <option value={value}>{path(rules.find((r) => r.id === value))} (cannot move files now)</option>
      {/if}
      {#each options as r (r.id)}
        <option value={r.id}>{path(r)}</option>
      {/each}
    </select>
  </label>
{/if}
