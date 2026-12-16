// The documentation in the console: its pages come from docs/*.md, built
// into HTML by vite-plugin-docs.mjs. This file holds only what the rest of
// the console needs to find them, so tests can run it without a build.

export interface DocsHeading {
  id: string;
  text: string;
}

export interface DocsPage {
  /** '' is the index, docs/README.md. */
  slug: string;
  title: string;
  headings: DocsHeading[];
}

/** The docs page each section links to from its page head. */
export const SECTION_DOCS = {
  shares: 'shares',
  storage: 'storage',
  protection: 'jobs',
  system: 'accounts',
} as const;

function terms(query: string): string[] {
  return query.trim().toLowerCase().split(/\s+/).filter(Boolean);
}

/**
 * Where a Jump to search for query lands on page: at the first heading the
 * search names, or at the top when the title alone matches.
 */
export function docsTarget(page: DocsPage, query: string): { slug: string; anchor: string | null } {
  const want = terms(query);
  const title = page.title.toLowerCase();
  if (want.length === 0 || want.every((t) => title.includes(t))) return { slug: page.slug, anchor: null };
  const hit = page.headings.find((h) => {
    const text = `${title} ${h.text.toLowerCase()}`;
    return want.every((t) => text.includes(t));
  });
  return { slug: page.slug, anchor: hit?.id ?? null };
}

/** The Jump to entries of the docs: one per page, found by its headings too. */
export function docsPaletteItems(
  pages: readonly DocsPage[],
  open: (slug: string, anchor: string | null) => void,
): { id: string; label: string; keywords: string[]; searchOnly: true; run: (query: string) => void }[] {
  return pages
    .filter((p) => p.slug)
    .map((p) => ({
      id: `docs-${p.slug}`,
      label: `Docs: ${p.title}`,
      keywords: ['docs', 'help', ...p.headings.map((h) => h.text)],
      searchOnly: true,
      run: (query: string) => {
        const t = docsTarget(p, query.replace(/^\s*docs:?\s*/i, ''));
        open(t.slug, t.anchor);
      },
    }));
}
