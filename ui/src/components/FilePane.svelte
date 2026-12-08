<script lang="ts">
  // Shows a generated file. Given the file as it is on the server now, lines
  // that are not in it are marked, so a change is visible before it is saved.
  let { kind, label, path, content, current = null }: { kind: 'smb' | 'nfs'; label: string; path: string; content: string; current?: string | null } = $props();

  const known = $derived(current == null ? null : new Set(current.split('\n')));
  const lines = $derived(content.replace(/\n$/, '').split('\n'));
</script>

<section class="file {kind}">
  <header><span class="swatch"></span><b>{label}</b><span class="path muted">{path}</span></header>
  <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
  <pre tabindex="0" aria-label="The file's lines">{#each lines as l}<span class={known && !known.has(l) ? 'ln added' : 'ln'}>{l}</span>{/each}</pre>
</section>
