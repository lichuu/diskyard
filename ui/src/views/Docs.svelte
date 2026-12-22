<script lang="ts">
  import { tick } from 'svelte';
  import pages from 'virtual:docs-index';
  import html from 'virtual:docs-pages';
  import { copyText } from '../lib/shareConnect';

  let { page = null, anchor = null }: { page?: string | null; anchor?: string | null } = $props();

  const slug = $derived(page ?? '');
  const current = $derived(pages.find((p) => p.slug === slug) ?? null);
  const body = $derived(current ? html[current.slug] : '');
  let article = $state<HTMLElement | null>(null);

  function href(s: string): string {
    return s ? `#/docs/${s}` : '#/docs';
  }

  // Each code block gets a copy button once the page's HTML is in place.
  function addCopyButtons(root: HTMLElement) {
    for (const pre of root.querySelectorAll('pre')) {
      if (pre.parentElement?.classList.contains('code')) continue;
      const wrap = document.createElement('div');
      wrap.className = 'code';
      pre.replaceWith(wrap);
      wrap.append(pre);
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'btn sm copy';
      btn.textContent = 'Copy';
      btn.setAttribute('aria-label', 'Copy the code');
      btn.addEventListener('click', async () => {
        const ok = await copyText(pre.textContent ?? '');
        btn.textContent = ok ? 'Copied' : 'Copy failed';
        setTimeout(() => (btn.textContent = 'Copy'), 1500);
      });
      wrap.append(btn);
    }
  }

  // A new page starts at its top, or at the heading the address names.
  $effect(() => {
    const target = anchor;
    void body;
    void tick().then(() => {
      if (!article) return;
      addCopyButtons(article);
      const el = target ? article.querySelector(`#${CSS.escape(target)}`) : null;
      if (el) el.scrollIntoView();
      else window.scrollTo(0, 0);
    });
  });
</script>

<div class="docs">
  <nav class="docs-nav" aria-label="Documentation pages">
    <ul>
      {#each pages as p (p.slug)}
        <li><a href={href(p.slug)} aria-current={p.slug === slug ? 'page' : undefined}>{p.title}</a></li>
      {/each}
      <li><a href="/api/docs" target="_blank" rel="noopener">API reference</a></li>
    </ul>
  </nav>

  <div class="docs-main">
    {#if slug}<a class="docs-up" href="#/docs">Documentation</a>{/if}
    {#if current}
      <article class="doc" bind:this={article}>{@html body}</article>
      {#if !slug}<p class="docs-api"><a href="/api/docs" target="_blank" rel="noopener">API reference</a></p>{/if}
    {:else}
      <article class="doc">
        <h1>Documentation</h1>
        <p>There is no page <code>{slug}</code>. <a href="#/docs">All pages</a></p>
      </article>
    {/if}
  </div>
</div>

<style>
  .docs { display: grid; grid-template-columns: 200px minmax(0, 1fr); gap: 32px; align-items: start; }
  .docs-nav { position: sticky; top: 70px; }
  .docs-nav ul { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 1px; }
  .docs-nav a { display: block; padding: 5px 10px; border-radius: 6px; color: var(--muted); text-decoration: none; font-size: 13.5px; }
  .docs-nav a:hover { background: var(--surface-2); color: var(--text); }
  .docs-nav a[aria-current='page'] { background: var(--surface-2); color: var(--text); font-weight: 500; }
  .docs-up, .docs-api { display: none; }
  .docs-main { min-width: 0; }

  .doc { max-width: 74ch; font-size: 14.5px; line-height: 1.65; overflow-wrap: break-word; }
  .doc :global(h1) { margin: 0 0 16px; }
  .doc :global(h2) { font-size: 17px; margin: 32px 0 10px; padding-top: 4px; }
  .doc :global(h3) { font-size: 15px; margin: 24px 0 8px; }
  .doc :global(h4) { font-size: 14.5px; margin: 20px 0 6px; }
  .doc :global(:is(h1, h2, h3, h4)) { scroll-margin-top: 70px; }
  .doc :global(p), .doc :global(ul), .doc :global(ol) { margin: 0 0 12px; }
  .doc :global(ul), .doc :global(ol) { padding-left: 22px; }
  .doc :global(li) { margin: 3px 0; }
  .doc :global(li > ul), .doc :global(li > ol) { margin: 4px 0 0; }
  .doc :global(:not(pre) > code) { background: var(--surface-2); border: 1px solid var(--border); border-radius: 4px; padding: 0 4px; font-size: 12.5px; overflow-wrap: anywhere; }
  .doc :global(:is(h1, h2, h3, h4) code) { background: none; border: 0; padding: 0; font-size: 0.92em; }
  .doc :global(.code) { position: relative; margin: 0 0 14px; }
  .doc :global(.code pre) { padding-right: 70px; line-height: 1.5; }
  .doc :global(.code .copy) { position: absolute; top: 6px; right: 6px; }
  .doc :global(.doc-table) { overflow-x: auto; margin: 0 0 14px; border: 1px solid var(--border); border-radius: 8px; }
  .doc :global(.doc-table table) { font-size: 13.5px; line-height: 1.5; }
  .doc :global(.doc-table th) { background: var(--surface); white-space: nowrap; }
  .doc :global(.doc-table :is(th, td)) { padding-inline: 12px; }
  .doc :global(.doc-table td) { vertical-align: top; }
  .doc :global(.doc-table td code) { white-space: nowrap; }
  .doc :global(blockquote) { margin: 0 0 12px; padding: 2px 14px; border-left: 3px solid var(--border); color: var(--muted); }
  .doc :global(hr) { border: 0; border-top: 1px solid var(--border); margin: 24px 0; }

  @media (max-width: 780px) {
    .docs { grid-template-columns: minmax(0, 1fr); gap: 16px; }
    .docs-nav { display: none; }
    .docs-up { display: inline-block; margin-bottom: 10px; font-size: 13.5px; }
    .docs-api { display: block; margin: 4px 0 0; }
    .doc { font-size: 14px; }
    /* Columns keep a readable width; the table scrolls inside its frame. */
    .doc :global(.doc-table table) { min-width: 720px; }
  }
</style>
