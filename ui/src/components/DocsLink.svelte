<script lang="ts">
  import BookOpen from '@lucide/svelte/icons/book-open';
  import { SECTION_DOCS } from '../lib/docs';

  // The quiet link in a section's page head to its docs page.
  let { section, label }: { section: keyof typeof SECTION_DOCS; label: string } = $props();
</script>

<a class="icon-btn" href="#/docs/{SECTION_DOCS[section]}" aria-label="{label} documentation" title="{label} documentation">
  <BookOpen size={16} strokeWidth={1.75} aria-hidden="true" />
</a>
