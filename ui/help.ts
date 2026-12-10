// The Help pages are the files in ../docs, turned into HTML when the UI is
// built. The page then carries the documentation for exactly the version it
// belongs to, and a server with no way out to the internet still has it.
//
// Markdown is parsed here, at build time; the browser is only handed HTML.
import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { Marked, type Tokens } from 'marked';
import type { Plugin } from 'vite';

export interface HelpPage {
  id: string; // the file's name without .md, and the page's address: #/help/<id>
  title: string;
  // The headings: level 2 for a section of the page, 3 for a part of one.
  sections: { id: string; title: string; level: number }[];
  html: string;
}

// The order in the app follows the sidebar; a page not named here comes after.
const order = ['snapshots', 'replication', 'permissions', 'time-machine', 'storage', 'remote-folders', 'performance', 'backups', 'mirrors', 'alerts', 'assistants', 'install'];

// The same rule GitHub uses for a heading's anchor, so a link written for one
// works in the other.
export const slug = (text: string) =>
  text.toLowerCase().replace(/[^\p{L}\p{N}\s-]/gu, '').trim().replace(/\s/g, '-');

const plain = (markdown: string) => markdown.replace(/[`*_]/g, '');
const escape = (s: string) => s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');

function render(id: string, source: string): HelpPage {
  let title = '';
  const sections: HelpPage['sections'] = [];
  const marked = new Marked({
    renderer: {
      heading(this: { parser: { parseInline(t: Tokens.Generic[]): string } }, { tokens, depth, text }: Tokens.Heading) {
        // The first heading is the page's name, which the page shows itself.
        if (depth === 1) {
          title = plain(text);
          return '';
        }
        const at = slug(plain(text));
        if (depth <= 3) sections.push({ id: at, title: plain(text), level: depth });
        return `<h${depth} id="help-${at}">${this.parser.parseInline(tokens)}</h${depth}>\n`;
      },
      link(this: { parser: { parseInline(t: Tokens.Generic[]): string } }, { href, tokens }: Tokens.Link) {
        const words = this.parser.parseInline(tokens);
        const page = /^([a-z0-9-]+)\.md(?:#(.+))?$/.exec(href);
        if (page) return `<a href="#/help/${page[1]}${page[2] ? '/' + page[2] : ''}">${words}</a>`;
        // A heading on the same page.
        if (/^#[a-z0-9-]+$/.test(href)) return `<a href="#/help/${id}/${href.slice(1)}">${words}</a>`;
        if (/^https:\/\//.test(href)) return `<a href="${escape(href)}" target="_blank" rel="noopener">${words}</a>`;
        // A file outside docs/ (the README) does not come with the page.
        if (/^\.\.\//.test(href)) return words;
        throw new Error(`docs/${id}.md: the link to "${href}" goes nowhere in the Help pages`);
      },
      // A short piece of code (an option, a setting's name) stays on one line.
      codespan({ text }: Tokens.Codespan) {
        return text.length <= 30 ? `<code class="keep">${escape(text)}</code>` : `<code>${escape(text)}</code>`;
      },
      html({ text }: Tokens.HTML | Tokens.Tag) {
        throw new Error(`docs/${id}.md: raw HTML is not allowed in the Help pages: ${text.trim()}`);
      },
    },
  });
  const html = (marked.parse(source.replace(/^\[Back to the README\]\(\.\.\/README\.md\)\s*$/m, ''), { async: false }) as string)
    // A wide table scrolls inside its own box, not the page.
    .replace(/<table>/g, '<div class="scroll"><table>')
    .replace(/<\/table>/g, '</table></div>')
    .trim();
  if (!title) throw new Error(`docs/${id}.md: the page has no "# Title" line`);
  return { id, title, sections, html };
}

export function helpPages(dir: string): HelpPage[] {
  const ids = readdirSync(dir).filter((f) => f.endsWith('.md')).map((f) => f.slice(0, -3)).sort();
  const rank = (id: string) => (order.includes(id) ? order.indexOf(id) : order.length);
  ids.sort((a, b) => rank(a) - rank(b));
  const pages = ids.map((id) => render(id, readFileSync(join(dir, id + '.md'), 'utf8')));
  // A link between pages must land on a page, and on a heading if it names one.
  for (const p of pages) {
    for (const [, to, at] of p.html.matchAll(/href="#\/help\/([^"/]+)(?:\/([^"]+))?"/g)) {
      const target = pages.find((q) => q.id === to);
      if (!target) throw new Error(`docs/${p.id}.md links to ${to}.md, which does not exist`);
      if (at && !target.html.includes(`id="help-${at}"`)) throw new Error(`docs/${p.id}.md links to ${to}.md#${at}, and ${to}.md has no such heading`);
    }
  }
  return pages;
}

// import { pages } from 'virtual:help'
export function help(dir: string): Plugin {
  const name = 'virtual:help';
  return {
    name: 'diskyard-help',
    resolveId: (id) => (id === name ? '\0' + name : undefined),
    load(id) {
      if (id !== '\0' + name) return;
      for (const f of readdirSync(dir)) if (f.endsWith('.md')) this.addWatchFile(join(dir, f));
      return `export const pages = ${JSON.stringify(helpPages(dir))};`;
    },
  };
}
