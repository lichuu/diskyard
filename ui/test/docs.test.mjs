import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { buildDocs, slugify, pageHref } from '../vite-plugin-docs.mjs';
import { docsTarget } from '../src/lib/docs.ts';

function fixture(files) {
  const dir = mkdtempSync(path.join(tmpdir(), 'docs-'));
  for (const [name, text] of Object.entries(files)) writeFileSync(path.join(dir, name), text);
  return { dir, done: () => rmSync(dir, { recursive: true, force: true }) };
}

const INDEX = '# Docs\n\n- [One](one.md)\n- [Two](two.md)\n';

test('the repository docs build with no dead link or anchor', () => {
  const { pages, errors } = buildDocs();
  assert.deepEqual(errors, []);
  assert.equal(pages[0].slug, '');
  assert.ok(pages.length > 10);
  for (const p of pages) assert.match(p.html, /^<h1 id="/);
});

test('every link between docs pages becomes a console route', () => {
  const { pages } = buildDocs();
  const all = pages.map((p) => p.html).join('\n');
  assert.doesNotMatch(all, /href="[^"#h][^"]*"/, 'only #/docs routes and http(s) links');
  assert.doesNotMatch(all, /href="[a-z0-9-]+\.md/);
  assert.match(all, /href="#\/docs\/configuration\/agentjson"/);
});

test('a link to a missing page or heading stops the build', () => {
  const f = fixture({
    'README.md': INDEX,
    'one.md': '# One\n\n## Part A\n\n[ok](two.md#part-b) [self](#part-a) [gone](three.md) [no heading](two.md#nope) [bad](#nowhere)\n',
    'two.md': '# Two\n\n## Part B\n',
  });
  try {
    const { errors, pages } = buildDocs(f.dir);
    assert.deepEqual(errors.sort(), [
      'one.md: link to #nowhere: no such heading',
      'one.md: link to three.md: not a docs page',
      'one.md: link to two.md#nope: no such heading',
    ]);
    const one = pages.find((p) => p.slug === 'one').html;
    assert.match(one, /href="#\/docs\/two\/part-b"/);
    assert.match(one, /href="#\/docs\/one\/part-a"/);
  } finally {
    f.done();
  }
});

test('links out of the docs folder, images and unlisted pages are refused', () => {
  const f = fixture({
    'README.md': '# Docs\n\n- [One](one.md)\n',
    'one.md': '# One\n\n[licence](../LICENSE) [api](/api/docs) ![shot](shot.png)\n',
    'two.md': '# Two\n',
  });
  try {
    const { errors } = buildDocs(f.dir);
    assert.deepEqual(errors.sort(), [
      'one.md: image shot.png: the docs carry no images',
      'one.md: link to ../LICENSE: not a docs page',
      'one.md: link to /api/docs: not a docs page',
      'two.md: not listed in README.md',
    ]);
  } finally {
    f.done();
  }
});

test('raw HTML in the sources is shown as text', () => {
  const f = fixture({
    'README.md': INDEX,
    'one.md': '# One\n\n<script>alert(1)</script>\n\nText <img src=x onerror=alert(1)> here.\n',
    'two.md': '# Two\n',
  });
  try {
    const { errors, pages } = buildDocs(f.dir);
    assert.deepEqual(errors, []);
    const one = pages.find((p) => p.slug === 'one').html;
    assert.doesNotMatch(one, /<script|<img/);
    assert.match(one, /&lt;script&gt;/);
  } finally {
    f.done();
  }
});

test('outside links open in a new tab; tables scroll in a wrapper', () => {
  const f = fixture({
    'README.md': INDEX,
    'one.md': '# One\n\n[site](https://example.com)\n\n| a | b |\n| --- | --- |\n| 1 | 2 |\n',
    'two.md': '# Two\n',
  });
  try {
    const one = buildDocs(f.dir).pages.find((p) => p.slug === 'one').html;
    assert.match(one, /<a href="https:\/\/example.com" target="_blank" rel="noopener noreferrer">site<\/a>/);
    assert.match(one, /<div class="doc-table"><table>[\s\S]*<\/table><\/div>/);
  } finally {
    f.done();
  }
});

test('anchors follow GitHub: punctuation dropped, repeats numbered', () => {
  assert.equal(slugify('`diskyard.env`'), 'diskyardenv');
  assert.equal(slugify('Single sign-on (OIDC)'), 'single-sign-on-oidc');
  assert.equal(slugify('Btrfs metadata and unallocated space'), 'btrfs-metadata-and-unallocated-space');
  const seen = new Map();
  assert.deepEqual(['Notes', 'Notes', 'Notes-1', 'Notes'].map((t) => slugify(t, seen)), ['notes', 'notes-1', 'notes-1-1', 'notes-2']);
  assert.equal(pageHref('', ''), '#/docs');
  assert.equal(pageHref('jobs', ''), '#/docs/jobs');
  assert.equal(pageHref('jobs', 'retention'), '#/docs/jobs/retention');
});

test('a palette search that names a heading opens the page at it', () => {
  const page = {
    slug: 'jobs',
    title: 'Jobs',
    headings: [
      { id: 'schedules', text: 'Schedules' },
      { id: 'missed-runs', text: 'Missed runs' },
      { id: 'retention', text: 'Retention' },
    ],
  };
  assert.deepEqual(docsTarget(page, ''), { slug: 'jobs', anchor: null });
  assert.deepEqual(docsTarget(page, 'jobs'), { slug: 'jobs', anchor: null });
  assert.deepEqual(docsTarget(page, 'missed'), { slug: 'jobs', anchor: 'missed-runs' });
  assert.deepEqual(docsTarget(page, 'Retention'), { slug: 'jobs', anchor: 'retention' });
  assert.deepEqual(docsTarget(page, 'jobs retention'), { slug: 'jobs', anchor: 'retention' });
});
