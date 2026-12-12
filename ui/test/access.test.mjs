import test from 'node:test';
import assert from 'node:assert/strict';

import {
  buildLoginPayload,
  buildOIDCConfig,
  buildSetupPayload,
  countOIDCRules,
  defaultOIDCFormState,
  isMemberSelfService,
  isPasswordLoginDisabled,
  isReadOnlySession,
  oidcConfigToFormState,
  parseRuleList,
  validateOIDCConfig,
} from '../src/lib/access.ts';

test('session role helpers distinguish admin, read-only viewer, and member self-service', () => {
  assert.equal(isMemberSelfService(null), false);
  assert.equal(isMemberSelfService({ authenticated: false, role: 'member' }), false);
  assert.equal(isMemberSelfService({ authenticated: true, role: 'admin' }), false);
  assert.equal(isMemberSelfService({ authenticated: true, role: 'viewer' }), false);
  assert.equal(isMemberSelfService({ authenticated: true, role: 'member' }), true);

  assert.equal(isReadOnlySession({ authenticated: true, role: 'viewer' }), true);
  assert.equal(isReadOnlySession({ authenticated: true, role: 'admin' }), false);
  assert.equal(isReadOnlySession({ authenticated: true, role: 'member' }), false);

  assert.equal(isPasswordLoginDisabled({ setupRequired: false, passwordDisabled: true }), true);
  assert.equal(isPasswordLoginDisabled({ setupRequired: true, passwordDisabled: true }), false);
  assert.equal(isPasswordLoginDisabled({ setupRequired: false, passwordDisabled: false }), false);
});

test('buildSetupPayload requires setup code, validates account name and password', () => {
  const noCode = buildSetupPayload({ setupCode: '   ', password: 'correct-horse-battery' });
  assert.equal(noCode.ok, false);
  if (!noCode.ok) assert.match(noCode.error, /setup-code/i);

  const badName = buildSetupPayload({ setupCode: 'AAAAAA-BBBBBB-CCCCCC-DDDDDD', name: 'Admin@home', password: 'correct-horse-battery' });
  assert.equal(badName.ok, false);

  const shortPass = buildSetupPayload({ setupCode: 'AAAAAA-BBBBBB-CCCCCC-DDDDDD', password: 'short' });
  assert.equal(shortPass.ok, false);

  const defaultName = buildSetupPayload({
    setupCode: '  AAAAAA-BBBBBB-CCCCCC-DDDDDD  ',
    name: '  ',
    password: 'correct-horse-battery',
  });
  assert.deepEqual(defaultName, {
    ok: true,
    body: {
      setupCode: 'AAAAAA-BBBBBB-CCCCCC-DDDDDD',
      password: 'correct-horse-battery',
    },
  });

  const customName = buildSetupPayload({
    setupCode: 'AAAAAA-BBBBBB-CCCCCC-DDDDDD',
    name: ' ops_admin ',
    password: 'correct-horse-battery',
  });
  assert.deepEqual(customName, {
    ok: true,
    body: {
      setupCode: 'AAAAAA-BBBBBB-CCCCCC-DDDDDD',
      name: 'ops_admin',
      password: 'correct-horse-battery',
    },
  });
});

test('buildLoginPayload handles optional account name and required password', () => {
  assert.equal(buildLoginPayload({ name: 'admin', password: '' }).ok, false);
  assert.deepEqual(buildLoginPayload({ name: '', password: 'secret' }), {
    ok: true,
    body: { password: 'secret' },
  });
  assert.deepEqual(buildLoginPayload({ name: ' viewer1 ', password: 'secret' }), {
    ok: true,
    body: { name: 'viewer1', password: 'secret' },
  });
});

test('parseRuleList trims, preserves commas, removes empties and duplicates', () => {
  assert.deepEqual(
    parseRuleList(' admins\n storage-ops \n \n admins\nauditors \n '),
    ['admins', 'storage-ops', 'auditors'],
  );
});

test('OIDC hydrate and build round-trip preserves all V1/V2 role restrictions and disablePassword', () => {
  const serverOIDC = {
    enabled: true,
    name: 'Pocket ID',
    issuer: 'https://id.example.com',
    clientId: 'diskyard-client',
    redirectUrl: 'https://nas.example.com/api/v1/auth/oidc/callback',
    adminGroups: ['CN=admins,OU=Storage,DC=home'],
    adminEmails: ['alice@example.com'],
    adminSubjects: ['provider,account'],
    viewerGroups: ['ops-ro'],
    viewerEmails: ['bob@example.com'],
    viewerSubjects: ['sub-viewer-1'],
    memberGroups: ['family'],
    memberEmails: ['carol@example.com'],
    memberSubjects: ['sub-member-1'],
    disablePassword: true,
    hasSecret: true,
  };

  const form = oidcConfigToFormState(serverOIDC);
  // Edit one unrelated field and verify every V1 restriction survives intact.
  form.name = 'Home SSO';
  const rebuilt = buildOIDCConfig(form, serverOIDC);

  assert.deepEqual(rebuilt, {
    ...serverOIDC,
    name: 'Home SSO',
  });

  assert.deepEqual(countOIDCRules(rebuilt), {
    admin: 3,
    viewer: 3,
    member: 3,
    total: 9,
  });

  // Disabling OIDC does not wipe saved restrictions either.
  form.enabled = false;
  const disabledRebuilt = buildOIDCConfig(form, serverOIDC);
  assert.equal(disabledRebuilt.enabled, false);
  assert.deepEqual(disabledRebuilt.adminEmails, ['alice@example.com']);
  assert.deepEqual(disabledRebuilt.viewerSubjects, ['sub-viewer-1']);
  assert.deepEqual(disabledRebuilt.memberGroups, ['family']);
  assert.equal(disabledRebuilt.disablePassword, true);
  assert.equal(disabledRebuilt.hasSecret, true);
});

test('validateOIDCConfig enforces deny-by-default and admin lockout protection', () => {
  const baseForm = {
    ...defaultOIDCFormState(),
    enabled: true,
    name: 'Pocket ID',
    issuer: 'https://id.example.com',
    clientId: 'client-1',
    redirectUrl: 'https://nas.example.com/api/v1/auth/oidc/callback',
  };

  // Empty rule lists must be rejected (no empty-group everyone-admin behavior).
  const emptyRulesErr = validateOIDCConfig(buildOIDCConfig(baseForm));
  assert.match(emptyRulesErr, /deny-by-default/i);

  // Viewer-only rule is valid when local password sign-in remains enabled.
  const viewerOnlyForm = { ...baseForm, viewerEmailsText: 'viewer@example.com' };
  assert.equal(validateOIDCConfig(buildOIDCConfig(viewerOnlyForm)), '');

  // Disabling password sign-in without any admin rule must be rejected.
  const lockoutForm = { ...viewerOnlyForm, disablePassword: true };
  const lockoutErr = validateOIDCConfig(buildOIDCConfig(lockoutForm));
  assert.match(lockoutErr, /admin rule/i);

  // Adding an admin email satisfies the lockout protection.
  const safeSsoOnly = { ...lockoutForm, adminEmailsText: 'admin@example.com' };
  assert.equal(validateOIDCConfig(buildOIDCConfig(safeSsoOnly)), '');

  // Disabled OIDC skips validation even when incomplete.
  assert.equal(validateOIDCConfig(buildOIDCConfig({ ...defaultOIDCFormState(), enabled: false })), '');
});
