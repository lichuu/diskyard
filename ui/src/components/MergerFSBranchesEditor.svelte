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
    label = mode === 'multi' ? 'Folders to join' : 'Folder',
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
  {#if mode === 'single'}
    <label class="field">
      {label}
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
    <div>
      <span class="field-title">{label} · nothing is erased</span>
      <div class="stack" style="gap: 6px;">
        {#each branches as br, idx}
          <div class="branch-row">
            <input
              type="text"
              aria-label={`Folder ${idx + 1}`}
              value={br}
              oninput={(e) => setBranch(idx, (e.currentTarget as HTMLInputElement).value)}
              placeholder={idx === 0 ? '/mnt/disk1' : `/mnt/disk${idx + 1}`}
              autocomplete="off"
              spellcheck="false"
              disabled={disabled}
              required={idx === 0}
            />
            {#if branches.length > 1}
              <button type="button" class="btn" aria-label={`Remove folder ${idx + 1}`} disabled={disabled} onclick={() => removeBranchRow(idx)}>
                Remove
              </button>
            {/if}
          </div>
        {/each}
      </div>
    </div>
    <div>
      <button type="button" class="btn sm" disabled={disabled} onclick={() => addBranchRow('')}>Add another folder</button>
    </div>
  {/if}

  {#if remainingSuggestions.length > 0}
    <div class="suggestion-wrap">
      <span class="muted small">Found on this server:</span>
      {#each remainingSuggestions as sug}
        <button type="button" class="chip-btn path" aria-label={`Use ${sug}`} disabled={disabled} onclick={() => applySuggestion(sug)}>
          {sug}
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
  .chip-btn.path { font-size: 12px; overflow-wrap: anywhere; text-align: left; }
</style>
