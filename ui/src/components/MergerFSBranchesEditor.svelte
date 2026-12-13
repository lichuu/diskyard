<script lang="ts">
  interface Props {
    mode: 'multi' | 'single';
    branches: string[];
    suggestions?: readonly string[];
    disabled?: boolean;
    label?: string;
    placeholder?: string;
  }

  let {
    mode,
    branches = $bindable(),
    suggestions = [],
    disabled = false,
    label = mode === 'multi' ? 'Existing Mounted Branch Directories' : 'Existing Mounted Branch Directory',
    placeholder = '/mnt/disk1',
  }: Props = $props();

  let normalizedCurrent = $derived(
    new Set(
      branches
        .map((b) => b.trim().replace(/\/+$/, ''))
        .filter(Boolean),
    ),
  );
  let remainingSuggestions = $derived(
    suggestions.filter((s) => !normalizedCurrent.has(s.trim().replace(/\/+$/, ''))),
  );

  function setBranch(index: number, value: string) {
    branches = branches.map((b, i) => (i === index ? value : b));
  }

  function addBranchRow(initial = '') {
    branches = [...branches, initial];
  }

  function removeBranchRow(index: number) {
    if (branches.length <= 1) {
      branches = [''];
      return;
    }
    branches = branches.filter((_, i) => i !== index);
  }

  function applySuggestion(path: string) {
    if (mode === 'single') {
      branches = [path];
      return;
    }
    const emptyIdx = branches.findIndex((b) => !b.trim());
    if (emptyIdx >= 0) {
      setBranch(emptyIdx, path);
    } else {
      addBranchRow(path);
    }
  }
</script>

<div class="stack" style="gap: 8px;">
  <div class="between">
    <span class="muted" style="font-size: 12.5px; font-weight: 600;">{label}</span>
    {#if mode === 'multi'}
      <button
        type="button"
        class="btn sm"
        disabled={disabled}
        onclick={() => addBranchRow('')}
      >
        + Add Branch
      </button>
    {/if}
  </div>

  <div class="muted" style="font-size: 12px;">
    {#if mode === 'multi'}
      Enter absolute paths of already-mounted directories to pool together. No disks are wiped or formatted.
    {:else}
      Enter the absolute path of an already-mounted directory to attach as a mergerfs branch. Existing files stay untouched and nothing is formatted.
    {/if}
  </div>

  {#if mode === 'single'}
    <label class="field">
      Branch Directory Path
      <input
        type="text"
        value={branches[0] ?? ''}
        oninput={(e) => {
          branches = [(e.currentTarget as HTMLInputElement).value];
        }}
        {placeholder}
        autocomplete="off"
        spellcheck="false"
        disabled={disabled}
        required
      />
    </label>
  {:else}
    <div class="stack" style="gap: 6px;">
      {#each branches as br, idx}
        <div class="branch-row">
          <input
            type="text"
            aria-label={`Branch directory ${idx + 1}`}
            value={br}
            oninput={(e) => setBranch(idx, (e.currentTarget as HTMLInputElement).value)}
            placeholder={idx === 0 ? '/mnt/disk1' : `/mnt/disk${idx + 1}`}
            autocomplete="off"
            spellcheck="false"
            disabled={disabled}
            required={idx === 0}
          />
          {#if branches.length > 1}
            <button
              type="button"
              class="btn sm"
              disabled={disabled}
              onclick={() => removeBranchRow(idx)}
            >
              Remove
            </button>
          {/if}
        </div>
      {/each}
    </div>
  {/if}

  {#if remainingSuggestions.length > 0}
    <div class="suggestion-wrap">
      <span class="muted" style="font-size: 12px;">Detected mounted paths:</span>
      {#each remainingSuggestions as sug}
        <button
          type="button"
          class="btn sm"
          disabled={disabled}
          onclick={() => applySuggestion(sug)}
        >
          + <code>{sug}</code>
        </button>
      {/each}
    </div>
  {/if}
</div>

<style>
  .branch-row {
    display: flex;
    gap: 8px;
    align-items: center;
  }
  .branch-row input {
    flex: 1 1 auto;
    min-width: 0;
  }
  .suggestion-wrap {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    align-items: center;
  }
</style>
