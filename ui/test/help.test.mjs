// The Help pages are built from ../docs; this builds them the same way and
// checks what the page relies on. A broken link between pages fails here.
import test from 'node:test';
import assert from 'node:assert/strict';
import { helpPages, slug } from '../help.ts';

const pages = helpPages(new URL('../../docs', import.meta.url).pathname);

test('every page in docs/ becomes a Help page with a title and sections', () => {
  assert.ok(pages.length >= 5);
  for (const p of pages) {
    assert.ok(p.title, p.id);
    assert.ok(p.sections.some((s) => s.level === 2), p.id);
    assert.doesNotMatch(p.html, /<h1/, p.id);
  }
});

test('links stay inside the page or open elsewhere, and none point at a file', () => {
  for (const p of pages) {
    for (const [, href] of p.html.matchAll(/href="([^"]+)"/g)) assert.match(href, /^(#\/help\/|https:\/\/)/, `${p.id}: ${href}`);
    assert.doesNotMatch(p.html, /\.md\b|Back to the README/, p.id + ' still points at a file');
  }
});

test('a heading gets the anchor GitHub would give it', () => {
  assert.equal(slug('Sign in with Pocket ID (or another OpenID Connect provider)'), 'sign-in-with-pocket-id-or-another-openid-connect-provider');
  assert.equal(slug('API keys and MCP over HTTP'), 'api-keys-and-mcp-over-http');
});
