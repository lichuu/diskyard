import test from 'node:test';
import assert from 'node:assert/strict';

import {
  agoWords,
  appsWords,
  browsersWords,
  buildPeople,
  lastSeenWords,
  lowerFirst,
  personMenu,
  roleLabel,
  signInNote,
  signInWith,
  ssoConfirm,
} from '../src/lib/people.ts';

const sso = (id, name, extra = {}) => ({
  id, name, role: 'viewer', firstSignIn: '2026-11-01T10:00:00Z', lastSignIn: '2026-12-01T10:00:00Z',
  blocked: false, sessions: 0, apps: 0, ...extra,
});
const local = (name, role = 'admin') => ({ name, role, createdAt: '2026-06-01T10:00:00Z', updatedAt: '2026-06-01T10:00:00Z' });
const oidcMe = { authenticated: true, actor: 'me@example.com', authMethod: 'oidc', role: 'admin' };

test('buildPeople lists both kinds, you first, the blocked last, the rest by name', () => {
  const people = buildPeople(
    [local('backup')],
    [sso(1, 'zed@example.com', { blocked: true }), sso(2, 'amy@example.com'), sso(3, 'me@example.com', { role: 'admin' })],
    oidcMe,
  );
  assert.deepEqual(people.map((p) => [p.key, p.self, p.blocked]), [
    ['sso:3', true, false],
    ['sso:2', false, false],
    ['local:backup', false, false],
    ['sso:1', false, true],
  ]);
  assert.equal(people[2].kind, 'local');
  assert.equal(people[0].role, 'admin');
});

test('buildPeople marks a local account as you only for a password session', () => {
  const pw = buildPeople([local('admin')], [sso(1, 'admin')], { authenticated: true, actor: 'admin', authMethod: 'password', role: 'admin' });
  assert.deepEqual(pw.map((p) => [p.key, p.self]), [['local:admin', true], ['sso:1', false]]);
});

test('buildPeople adds you when the server has no record of your single sign-on yet', () => {
  const people = buildPeople([], [], oidcMe);
  assert.equal(people.length, 1);
  assert.deepEqual(
    { key: people[0].key, kind: people[0].kind, name: people[0].name, self: people[0].self, role: people[0].role, sso: people[0].sso },
    { key: 'self', kind: 'sso', name: 'me@example.com', self: true, role: 'admin', sso: undefined },
  );
  assert.deepEqual(personMenu(people[0], false), [], 'nothing to act on without a record');
  assert.equal(lastSeenWords(people[0]), 'Signed in now');
  assert.deepEqual(buildPeople([], [], null), []);
  assert.deepEqual(buildPeople([], [], { authenticated: false }), []);
});

test('personMenu: sign out and block others, unblock the blocked, only your other browsers for you', () => {
  const [me, other, gone] = buildPeople([], [sso(1, 'me@example.com'), sso(2, 'b@example.com'), sso(3, 'c@example.com', { blocked: true })], oidcMe);
  assert.deepEqual(personMenu(me, false), [{ id: 'sign-out', label: 'Sign out other browsers' }]);
  assert.deepEqual(personMenu(other, false), [
    { id: 'sign-out', label: 'Sign out everywhere' },
    { id: 'block', label: 'Block', danger: true },
  ]);
  assert.deepEqual(personMenu(gone, false), [{ id: 'unblock', label: 'Unblock' }]);
});

test('personMenu keeps every local account action and the last-admin rule', () => {
  const [admin] = buildPeople([local('admin')], [], null);
  assert.deepEqual(personMenu(admin, false).map((e) => e.id), ['set-password', 'role', 'delete']);
  assert.equal(personMenu(admin, false)[1].label, 'Make viewer');
  assert.deepEqual(personMenu(admin, true).map((e) => e.id), ['set-password']);
  const [viewer] = buildPeople([local('family', 'viewer')], [], null);
  assert.deepEqual(personMenu(viewer, false).map((e) => e.label), ['Set password', 'Make admin', 'Delete']);
});

test('signInWith and signInNote say how people sign in', () => {
  assert.equal(signInWith({ kind: 'sso' }, 'Pocket ID', true), 'Pocket ID');
  assert.equal(signInWith({ kind: 'sso' }, '', false), 'Single sign-on');
  assert.equal(signInWith({ kind: 'local' }, 'Pocket ID', false), 'Password');
  assert.equal(signInWith({ kind: 'local' }, 'Pocket ID', true), 'Password, turned off');
  assert.equal(signInNote([{ kind: 'sso' }], 'Pocket ID', false), '');
  assert.equal(signInNote([{ kind: 'sso' }], 'Pocket ID', true), 'People sign in with Pocket ID.');
  assert.match(signInNote([{ kind: 'sso' }, { kind: 'local' }], 'Pocket ID', true), /accounts with a password cannot sign in/);
  assert.equal(signInNote([], undefined, true), 'People sign in with single sign-on.');
});

test('ssoConfirm says what happens in plain words', () => {
  const block = ssoConfirm('block', { name: 'b@example.com', self: false }, 'Pocket ID');
  assert.equal(block.title, 'Block b@example.com?');
  assert.equal(block.danger, true);
  assert.match(block.message, /this server only/);
  assert.match(block.message, /does not remove them from Pocket ID/);
  assert.match(block.message, /alerts stop/);
  const self = ssoConfirm('sign-out', { name: 'me@example.com', self: true }, 'Pocket ID');
  assert.equal(self.confirmLabel, 'Sign out other browsers');
  assert.match(self.message, /assistants you approved are disconnected/);
  assert.match(self.message, /alerts stop/);
  assert.match(self.message, /This browser stays signed in/);
  const out = ssoConfirm('sign-out', { name: 'b@example.com', self: false }, 'Pocket ID');
  assert.match(out.message, /can sign in again with Pocket ID/);
  assert.equal(out.danger, false);
  assert.match(ssoConfirm('unblock', { name: 'b@example.com', self: false }, undefined).message, /single sign-on again/);
});

test('words for the row and the opened row', () => {
  const now = Date.parse('2026-12-15T12:00:00Z');
  assert.equal(agoWords('2026-12-15T11:59:30Z', now), 'just now');
  assert.equal(agoWords('2026-12-12T12:00:00Z', now), '3 days ago');
  assert.equal(agoWords('', now), '');
  assert.equal(agoWords('nonsense', now), '');
  const [p] = buildPeople([], [sso(1, 'a@example.com', { lastSignIn: '2026-12-14T12:00:00Z' })], null);
  assert.equal(lastSeenWords(p, now), 'Signed in yesterday');
  const [l] = buildPeople([local('backup')], [], null);
  assert.match(lastSeenWords(l, now), /^Added /);
  assert.equal(lowerFirst('Signed in yesterday'), 'signed in yesterday');
  assert.equal(roleLabel('member'), 'Member');
  assert.equal(browsersWords(0, false), 'None signed in now');
  assert.equal(browsersWords(2, true), '2 signed in now, this one included');
  assert.equal(appsWords(0, false), 'None');
  assert.equal(appsWords(1, true), '1 assistant you approved');
  assert.equal(appsWords(3, false), '3 assistants they approved');
});
