// Builds the documentation in ../docs into the console. The Markdown there is
// written once and read in two places: on GitHub, where pages link to each
// other as relative .md files, and in the console under #/docs, where the same
// links become hash routes. Everything is turned into HTML here, at build
// time; the console fetches nothing.
//
// Two virtual modules come out of it:
//   virtual:docs-index  the page list: slug, title and headings (small; the
//                       Jump to palette needs it in the main bundle)
//   virtual:docs-pages  the HTML of every page (imported only by the lazily
//                       loaded docs view, so it is a chunk of its own)
//
// docs/README.md is the index: it lists every page, in order. A page it does
// not list, a link to a page or heading that does not exist, and a link that
// is neither a docs page nor http(s) stop the build.

import { readFileSync, readdirSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { Marked } from 'marked';

export const DOCS_DIR = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../docs');
const INDEX_FILE = 'README.md';
const INDEX_ID = 'virtual:docs-index';
const PAGES_ID = 'virtual:docs-pages';

// slugify makes a heading's anchor as GitHub does: lower case, punctuation
// dropped, spaces turned into hyphens. seen numbers repeats (-1, -2, ...).
export function slugify(text, seen) {
  let id = text.trim().toLowerCase().replace(/[^\p{L}\p{M}\p{N}\p{Pc} -]/gu, '').replace(/ /g, '-');
  if (seen) {
    const base = id;
    while (seen.has(id)) {
      seen.set(base, seen.get(base) + 1);
      id = `${base}-${seen.get(base)}`;
    }
    seen.set(id, 0);
  }
  return id;
}

function escapeHTML(s) {
  return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
}

// plainText is what a heading reads as, without its Markdown.
function plainText(tokens) {
  return (tokens ?? []).map((t) => (t.tokens ? plainText(t.tokens) : t.type === 'codespan' || t.type === 'text' || t.type === 'escape' ? t.text : '')).join('');
}

// pageHref is where a docs link points in the console.
export function pageHref(slug, anchor) {
  if (!slug) return '#/docs';
  return anchor ? `#/docs/${slug}/${anchor}` : `#/docs/${slug}`;
}

function slugOf(file) {
  return file === INDEX_FILE ? '' : file.replace(/\.md$/, '');
}

// buildDocs reads every .md file in dir and returns the pages in the index's
// order with their HTML, and every problem found. It never throws on content.
export function buildDocs(dir = DOCS_DIR) {
  const errors = [];
  const files = readdirSync(dir).filter((f) => f.endsWith('.md')).sort();
  if (!files.includes(INDEX_FILE)) return { pages: [], errors: [`${dir}: no ${INDEX_FILE}`] };
  const sources = new Map(files.map((f) => [f, readFileSync(path.join(dir, f), 'utf8')]));
  const lexer = new Marked({ gfm: true });

  // First pass: titles and anchors of every page, and the index's order.
  const info = new Map();
  for (const [file, src] of sources) {
    if (!/^[a-z0-9-]+\.md$/.test(file) && file !== INDEX_FILE) {
      errors.push(`${file}: name pages in lower case, digits and hyphens`);
      continue;
    }
    const seen = new Map();
    const headings = [];
    lexer.walkTokens(lexer.lexer(src), (t) => {
      if (t.type === 'heading') {
        const text = plainText(t.tokens);
        headings.push({ id: slugify(text, seen), text, depth: t.depth });
      }
    });
    const h1 = headings.filter((h) => h.depth === 1);
    if (h1.length !== 1 || headings[0] !== h1[0]) errors.push(`${file}: start with the page's one # heading`);
    info.set(file, { slug: slugOf(file), title: h1[0]?.text ?? file, headings: headings.filter((h) => h.depth > 1) });
  }

  const order = [];
  lexer.walkTokens(lexer.lexer(sources.get(INDEX_FILE)), (t) => {
    const m = t.type === 'link' && /^([a-z0-9-]+\.md)$/.exec(t.href);
    if (m && info.has(m[1]) && !order.includes(m[1])) order.push(m[1]);
  });
  for (const file of info.keys()) {
    if (file !== INDEX_FILE && !order.includes(file)) errors.push(`${file}: not listed in ${INDEX_FILE}`);
  }

  // Second pass: the HTML, with every link checked.
  const pages = [];
  for (const file of [INDEX_FILE, ...order]) {
    const page = info.get(file);
    const anchorOK = (target, anchor) => info.get(target).headings.some((h) => h.id === anchor);
    const seen = new Map();
    const md = new Marked({
      gfm: true,
      renderer: {
        // The sources are ours, but raw HTML stays off: it is shown as text.
        html({ text }) {
          return escapeHTML(text);
        },
        heading({ tokens, depth }) {
          const id = slugify(plainText(tokens), seen);
          return `<h${depth} id="${escapeHTML(id)}">${this.parser.parseInline(tokens)}</h${depth}>\n`;
        },
        link({ href, title, tokens }) {
          const text = this.parser.parseInline(tokens);
          const t = title ? ` title="${escapeHTML(title)}"` : '';
          if (/^https?:\/\//.test(href)) {
            return `<a href="${escapeHTML(href)}"${t} target="_blank" rel="noopener noreferrer">${text}</a>`;
          }
          const m = /^(?:([a-z0-9-]+\.md|README\.md))?(?:#(.+))?$/.exec(href);
          const target = m && (m[1] ?? file);
          if (!m || !href || !info.has(target)) {
            errors.push(`${file}: link to ${href}: not a docs page`);
            return text;
          }
          const anchor = m[2] ? decodeURIComponent(m[2]) : '';
          if (anchor && (target === INDEX_FILE || !anchorOK(target, anchor))) {
            errors.push(`${file}: link to ${href}: no such heading`);
          }
          return `<a href="${escapeHTML(pageHref(slugOf(target), anchor))}"${t}>${text}</a>`;
        },
        image({ href }) {
          errors.push(`${file}: image ${href}: the docs carry no images`);
          return '';
        },
      },
    });
    const html = md
      .parse(sources.get(file))
      .replace(/<table>/g, '<div class="doc-table"><table>')
      .replace(/<\/table>/g, '</table></div>');
    pages.push({ ...page, html });
  }
  return { pages, errors };
}

export default function docsPlugin(dir = DOCS_DIR) {
  return {
    name: 'diskyard-docs',
    resolveId(id) {
      if (id === INDEX_ID || id === PAGES_ID) return '\0' + id;
    },
    load(id) {
      if (id !== '\0' + INDEX_ID && id !== '\0' + PAGES_ID) return;
      for (const f of readdirSync(dir)) this.addWatchFile(path.join(dir, f));
      const { pages, errors } = buildDocs(dir);
      if (errors.length > 0) this.error(`docs: ${errors.length} problem(s):\n${errors.join('\n')}`);
      if (id === '\0' + INDEX_ID) {
        const index = pages.map(({ slug, title, headings }) => ({ slug, title, headings: headings.map(({ id, text }) => ({ id, text })) }));
        return `export default ${JSON.stringify(index)};`;
      }
      return `export default ${JSON.stringify(Object.fromEntries(pages.map((p) => [p.slug, p.html])))};`;
    },
  };
}
