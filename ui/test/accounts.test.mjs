import test from 'node:test';
import assert from 'node:assert/strict';

import {
  accountStatusInfo,
  buildChangeOwnPasswordPayload,
  buildCreateAccountPayload,
  buildResetAccountPasswordPayload,
  buildUpdateAccountRolePayload,
  canChangeOwnPassword,
  countLocalAdmins,
  formatShortTimestamp,
  isAdminSession,
  isCurrentAccount,
  isLastProtectedAdmin,
  oauthGrantDisplayName,
  oauthGrantStatus,
} from '../src/lib/accounts.ts';

test('role and password-change session helpers gate admin vs viewer and password vs SSO', () => {
  assert.equal(isAdminSession(null), false);
  assert.equal(isAdminSession({ authenticated: false, role: 'admin' }), false);
  assert.equal(isAdminSession({ authenticated: true, role: 'viewer' }), false);
  assert.equal(isAdminSession({ authenticated: true, role: 'admin' }), true);

  assert.equal(canChangeOwnPassword(null), false);
  assert.equal(canChangeOwnPassword({ authenticated: false, authMethod: 'password' }), false);
  assert.equal(canChangeOwnPassword({ authenticated: true, authMethod: 'oidc' }), false);
  assert.equal(canChangeOwnPassword({ authenticated: true, authMethod: 'password' }), true);

  assert.equal(
    isCurrentAccount({ name: 'admin' }, { authenticated: true, actor: 'admin', authMethod: 'password' }),
    true,
  );
  assert.equal(
    isCurrentAccount({ name: 'admin' }, { authenticated: true, actor: 'admin', authMethod: 'oidc' }),
    false,
  );
  assert.equal(
    isCurrentAccount({ name: 'ops' }, { authenticated: true, actor: 'admin', authMethod: 'password' }),
    false,
  );
});

test('last local admin protection accounts for multiple admins and SSO admin rules', () => {
  const singleAdmin = [{ role: 'admin' }, { role: 'viewer' }];
  const twoAdmins = [{ role: 'admin' }, { role: 'admin' }, { role: 'viewer' }];

  assert.equal(countLocalAdmins(singleAdmin), 1);
  assert.equal(countLocalAdmins(twoAdmins), 2);

  assert.equal(isLastProtectedAdmin({ role: 'admin' }, singleAdmin, false), true);
  assert.equal(isLastProtectedAdmin({ role: 'viewer' }, singleAdmin, false), false);
  assert.equal(isLastProtectedAdmin({ role: 'admin' }, singleAdmin, true), false);
  assert.equal(isLastProtectedAdmin({ role: 'admin' }, twoAdmins, false), false);
});

test('accountStatusInfo reflects active, current session, last admin, and SSO-only mode', () => {
  const accounts = [
    { name: 'admin', role: 'admin' },
    { name: 'viewer1', role: 'viewer' },
  ];
  const adminSession = {
    authenticated: true,
    actor: 'admin',
    authMethod: 'password',
    passwordDisabled: false,
  };

  assert.deepEqual(accountStatusInfo(accounts[0], accounts, adminSession, false), {
    label: 'Active (this session)',
    tone: 'ok',
    note: 'Last local admin',
  });
  assert.deepEqual(accountStatusInfo(accounts[1], accounts, adminSession, false), {
    label: 'Active',
    tone: 'ok',
    note: '',
  });

  const ssoOnlySession = {
    authenticated: true,
    actor: 'alice@example.com',
    authMethod: 'oidc',
    passwordDisabled: true,
  };
  assert.deepEqual(accountStatusInfo(accounts[0], accounts, ssoOnlySession, true), {
    label: 'Password sign-in off',
    tone: 'warn',
    note: 'SSO-only mode active',
  });
});

test('buildCreateAccountPayload validates name, role, password length, and confirmation', () => {
  assert.equal(
    buildCreateAccountPayload({ name: 'BadName', role: 'viewer', password: 'password123', confirmPassword: 'password123' }).ok,
    false,
  );
  assert.equal(
    buildCreateAccountPayload({ name: 'ops', role: 'member', password: 'password123', confirmPassword: 'password123' }).ok,
    false,
  );
  assert.equal(
    buildCreateAccountPayload({ name: 'ops', role: 'viewer', password: 'short', confirmPassword: 'short' }).ok,
    false,
  );
  assert.equal(
    buildCreateAccountPayload({ name: 'ops', role: 'viewer', password: 'password123', confirmPassword: 'password124' }).ok,
    false,
  );

  assert.deepEqual(
    buildCreateAccountPayload({
      name: ' ops_viewer-1 ',
      role: 'viewer',
      password: 'correct-horse-battery',
      confirmPassword: 'correct-horse-battery',
    }),
    {
      ok: true,
      body: {
        name: 'ops_viewer-1',
        role: 'viewer',
        password: 'correct-horse-battery',
      },
    },
  );
});

test('buildUpdateAccountRolePayload allows only admin or viewer', () => {
  assert.deepEqual(buildUpdateAccountRolePayload('admin'), { ok: true, body: { role: 'admin' } });
  assert.deepEqual(buildUpdateAccountRolePayload('viewer'), { ok: true, body: { role: 'viewer' } });
  assert.equal(buildUpdateAccountRolePayload('member').ok, false);
  assert.equal(buildUpdateAccountRolePayload('').ok, false);
});

test('buildResetAccountPasswordPayload validates length and match', () => {
  assert.equal(buildResetAccountPasswordPayload({ password: '1234567', confirmPassword: '1234567' }).ok, false);
  assert.equal(buildResetAccountPasswordPayload({ password: 'password123', confirmPassword: 'otherpassword' }).ok, false);
  assert.deepEqual(
    buildResetAccountPasswordPayload({ password: 'new-strong-password', confirmPassword: 'new-strong-password' }),
    { ok: true, body: { password: 'new-strong-password' } },
  );
});

test('buildChangeOwnPasswordPayload validates current password, new password, match, and distinctness', () => {
  assert.equal(
    buildChangeOwnPasswordPayload({ currentPassword: '', password: 'new-password-1', confirmPassword: 'new-password-1' }).ok,
    false,
  );
  assert.equal(
    buildChangeOwnPasswordPayload({ currentPassword: 'old-password-1', password: 'short', confirmPassword: 'short' }).ok,
    false,
  );
  assert.equal(
    buildChangeOwnPasswordPayload({ currentPassword: 'old-password-1', password: 'new-password-1', confirmPassword: 'mismatch-1' }).ok,
    false,
  );
  assert.equal(
    buildChangeOwnPasswordPayload({ currentPassword: 'same-password-1', password: 'same-password-1', confirmPassword: 'same-password-1' }).ok,
    false,
  );
  assert.deepEqual(
    buildChangeOwnPasswordPayload({
      currentPassword: 'old-password-1',
      password: 'new-password-2',
      confirmPassword: 'new-password-2',
    }),
    {
      ok: true,
      body: {
        currentPassword: 'old-password-1',
        password: 'new-password-2',
      },
    },
  );
});

test('OAuth grant status, display name, and timestamp helpers format cleanly without secrets', () => {
  const now = Date.parse('2026-12-12T12:00:00Z');

  assert.deepEqual(
    oauthGrantStatus(
      { expiresAt: '2026-12-12T13:00:00Z', refreshExpiresAt: '2027-01-12T12:00:00Z' },
      now,
    ),
    { label: 'Active', tone: 'ok' },
  );
  assert.deepEqual(
    oauthGrantStatus(
      { expiresAt: '2026-12-12T11:00:00Z', refreshExpiresAt: '2027-01-12T12:00:00Z' },
      now,
    ),
    { label: 'Idle (refreshable)', tone: 'warn' },
  );
  assert.deepEqual(
    oauthGrantStatus(
      { expiresAt: '2026-12-10T11:00:00Z', refreshExpiresAt: '2026-12-12T11:59:59Z' },
      now,
    ),
    { label: 'Expired', tone: 'bad' },
  );

  assert.deepEqual(oauthGrantDisplayName({ clientName: 'Claude Desktop', clientId: 'client-123' }), {
    title: 'Claude Desktop',
    subtitle: 'client-123',
  });
  assert.deepEqual(oauthGrantDisplayName({ clientName: 'client-123', clientId: 'client-123' }), {
    title: 'client-123',
    subtitle: '',
  });
  assert.deepEqual(oauthGrantDisplayName({ clientName: '', clientId: 'client-456' }), {
    title: 'client-456',
    subtitle: '',
  });

  assert.equal(formatShortTimestamp('2026-12-12T11:06:40Z'), '2026-12-12 11:06 UTC');
  assert.equal(formatShortTimestamp(''), '—');
  assert.equal(formatShortTimestamp(undefined), '—');
});
