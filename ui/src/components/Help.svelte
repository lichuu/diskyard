<script lang="ts">
  // The documentation, inside the page. It is built from the repository's
  // docs/ folder with the rest of the UI (see ui/help.ts), so it describes
  // this version and needs nothing from the internet.
  import { tick } from 'svelte';
  import { pages } from 'virtual:help';
  import { ui } from '../lib/store.svelte';

  const page = $derived(pages.find((p) => p.id === ui.help.page));

  // A new page starts at its top; an address that names a heading goes to it.
  $effect(() => {
    const at = page && ui.help.section ? 'help-' + ui.help.section : '';
    void ui.help.page;
    tick().then(() => {
      const el = at && document.getElementById(at);
      if (el) el.scrollIntoView();
      else scrollTo(0, 0);
    });
  });
</script>

{#if page}
  <div class="heading">
    <div>
      <a class="back" href="#/help"><svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true"><path d="M10 3L5 8l5 5" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" /></svg>Help</a>
      <h1>{page.title}</h1>
    </div>
  </div>
  <div class="help-page">
    <!-- Built from this repository's own docs/ by ui/help.ts; never anything a person typed into the page. -->
    <article class="prose">{@html page.html}</article>
    {#if page.sections.length > 1}
      <nav class="help-toc" aria-label="On this page">
        <h2>On this page</h2>
        <ul>
          {#each page.sections as s (s.id)}
            <li class={s.level > 2 ? 'sub' : undefined}><a href="#/help/{page.id}/{s.id}">{s.title}</a></li>
          {/each}
        </ul>
      </nav>
    {/if}
  </div>
{:else}
  <div class="heading">
    <div>
      <h1>Help</h1>
      <p>How to set up what the page cannot change yet, and what each part does. These pages come with diskyard, so they describe the version you are running.</p>
    </div>
  </div>
  <div class="deck help-index">
    {#each pages as p (p.id)}
      <section>
        <h2><a href="#/help/{p.id}">{p.title}</a></h2>
        <ul>
          {#each p.sections.filter((s) => s.level === 2) as s (s.id)}
            <li><a href="#/help/{p.id}/{s.id}">{s.title}</a></li>
          {/each}
        </ul>
      </section>
    {/each}
  </div>
{/if}
