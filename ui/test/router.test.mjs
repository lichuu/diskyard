import test from 'node:test';
import assert from 'node:assert/strict';
import {
  defaultTabFor,
  enforceRouteAccess,
  formatHash,
  isRouteAllowed,
  makeRoute,
  parseHash,
  routesEqual,
} from '../src/lib/router.ts';

test('parseHash handles empty, unknown, and canonical hashes', () => {
  assert.deepEqual(parseHash(''), { section: 'overview', tab: null });
  assert.deepEqual(parseHash('#'), { section: 'overview', tab: null });
  assert.deepEqual(parseHash('#/'), { section: 'overview', tab: null });
  assert.deepEqual(parseHash('#/overview'), { section: 'overview', tab: null });
  assert.deepEqual(parseHash('#/unknown/page'), { section: 'overview', tab: null });
  assert.deepEqual(parseHash('#/shares'), { section: 'shares', tab: 'shares' });
  assert.deepEqual(parseHash('#/shares/users'), { section: 'shares', tab: 'users' });
  assert.deepEqual(parseHash('#/shares/folders/'), { section: 'shares', tab: 'folders' });
  assert.deepEqual(parseHash('#/shares/bogus'), { section: 'shares', tab: 'shares' });
  assert.deepEqual(parseHash('#/storage/remotes'), { section: 'storage', tab: 'remotes' });
  assert.deepEqual(parseHash('#/storage/folders'), { section: 'storage', tab: 'folders' });
  assert.deepEqual(parseHash('#/protection/restore'), { section: 'protection', tab: 'jobs' });
  assert.deepEqual(parseHash('#/system'), { section: 'system', tab: 'config' });
  assert.deepEqual(parseHash('#/system/keys'), { section: 'system', tab: 'keys' });
  assert.deepEqual(parseHash('#/SYSTEM/AUDIT?foo=1'), { section: 'system', tab: 'audit' });
});

test('viewer landing on admin-only tabs is redirected to an allowed tab', () => {
  assert.deepEqual(parseHash('#/system', { isAdmin: false }), { section: 'system', tab: 'access' });
  assert.deepEqual(parseHash('#/system/config', { isAdmin: false }), { section: 'system', tab: 'access' });
  assert.deepEqual(parseHash('#/system/keys', { isAdmin: false }), { section: 'system', tab: 'access' });
  assert.deepEqual(parseHash('#/system/alerts', { isAdmin: false }), { section: 'system', tab: 'alerts' });
  assert.deepEqual(parseHash('#/system/audit', { isAdmin: false }), { section: 'system', tab: 'audit' });
  assert.deepEqual(parseHash('#/shares/users', { isAdmin: false }), { section: 'shares', tab: 'users' });

  assert.equal(isRouteAllowed({ section: 'system', tab: 'keys' }, false), false);
  assert.equal(isRouteAllowed({ section: 'system', tab: 'keys' }, true), true);
  assert.deepEqual(enforceRouteAccess({ section: 'system', tab: 'config' }, false), {
    section: 'system',
    tab: 'access',
  });
});

test('formatHash round-trips cleanly with parseHash', () => {
  assert.equal(formatHash({ section: 'overview', tab: null }), '#/overview');
  assert.equal(formatHash({ section: 'shares', tab: 'shares' }), '#/shares');
  assert.equal(formatHash({ section: 'shares', tab: 'users' }), '#/shares/users');
  assert.equal(formatHash({ section: 'storage', tab: 'pools' }), '#/storage');
  assert.equal(formatHash({ section: 'storage', tab: 'remotes' }), '#/storage/remotes');
  assert.equal(formatHash({ section: 'storage', tab: 'folders' }), '#/storage/folders');
  assert.equal(formatHash({ section: 'protection', tab: 'jobs' }), '#/protection');
  assert.equal(formatHash({ section: 'protection', tab: 'snapshots' }), '#/protection/snapshots');
  assert.equal(formatHash({ section: 'system', tab: 'config' }), '#/system');
  assert.equal(formatHash({ section: 'system', tab: 'access' }), '#/system/access');
  assert.equal(formatHash({ section: 'system', tab: 'keys' }), '#/system/keys');

  const viewerSystem = makeRoute('system', 'keys', false);
  assert.deepEqual(viewerSystem, { section: 'system', tab: 'access' });
  assert.equal(formatHash(viewerSystem), '#/system/access');
  assert.equal(routesEqual(parseHash(formatHash(viewerSystem), { isAdmin: false }), viewerSystem), true);
  assert.equal(defaultTabFor('system', false), 'access');
});

test('docs routes carry a page and a heading, for every role', () => {
  assert.deepEqual(parseHash('#/docs'), { section: 'docs', tab: null, anchor: null });
  assert.deepEqual(parseHash('#/docs/'), { section: 'docs', tab: null, anchor: null });
  assert.deepEqual(parseHash('#/docs/jobs'), { section: 'docs', tab: 'jobs', anchor: null });
  assert.deepEqual(parseHash('#/docs/jobs/missed-runs'), { section: 'docs', tab: 'jobs', anchor: 'missed-runs' });
  assert.deepEqual(parseHash('#/DOCS/Jobs/Missed-Runs'), { section: 'docs', tab: 'jobs', anchor: 'missed-runs' });
  assert.deepEqual(parseHash('#/docs/../x'), { section: 'docs', tab: null, anchor: null });
  assert.deepEqual(parseHash('#/docs/jobs/<b>'), { section: 'docs', tab: 'jobs', anchor: null });
  assert.deepEqual(parseHash('#/docs/configuration/agentjson', { isAdmin: false }), { section: 'docs', tab: 'configuration', anchor: 'agentjson' });
  assert.equal(isRouteAllowed({ section: 'docs', tab: 'config', anchor: null }, false), true);

  assert.equal(formatHash({ section: 'docs', tab: null }), '#/docs');
  assert.equal(formatHash({ section: 'docs', tab: 'jobs', anchor: null }), '#/docs/jobs');
  assert.equal(formatHash({ section: 'docs', tab: 'jobs', anchor: 'retention' }), '#/docs/jobs/retention');
  for (const hash of ['#/docs', '#/docs/jobs', '#/docs/jobs/retention']) {
    assert.equal(formatHash(parseHash(hash)), hash);
  }

  assert.deepEqual(makeRoute('docs', 'jobs', false, 'retention'), { section: 'docs', tab: 'jobs', anchor: 'retention' });
  assert.equal(routesEqual(makeRoute('docs', 'jobs', true, 'a'), makeRoute('docs', 'jobs', true, 'b')), false);
  assert.equal(routesEqual(makeRoute('docs', 'jobs', true, 'a'), makeRoute('docs', 'jobs', true, 'a')), true);
});
