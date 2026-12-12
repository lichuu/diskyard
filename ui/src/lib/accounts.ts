import type { components } from './api.gen';

export type Account = components['schemas']['Account'];
export type AccountRole = Account['role'];
export type CreateAccountRequest = components['schemas']['CreateAccountRequest'];
export type UpdateAccountRequest = components['schemas']['UpdateAccountRequest'];
export type ResetAccountPasswordRequest = components['schemas']['ResetAccountPasswordRequest'];
export type ChangeOwnPasswordRequest = components['schemas']['ChangeOwnPasswordRequest'];
export type OAuthGrant = components['schemas']['OAuthGrant'];
export type SessionInfo = components['schemas']['SessionInfo'];

export type ValidationResult<T> =
  | { ok: true; body: T }
  | { ok: false; error: string };

const ACCOUNT_NAME_RE = /^[a-z][a-z0-9_.-]{0,31}$/;
const MIN_PASSWORD_LEN = 8;
const MAX_PASSWORD_LEN = 256;

export function isAdminSession(
  session: Pick<SessionInfo, 'authenticated' | 'role'> | null | undefined,
): boolean {
  return Boolean(session?.authenticated) && session?.role === 'admin';
}

export function canChangeOwnPassword(
  session: Pick<SessionInfo, 'authenticated' | 'authMethod'> | null | undefined,
): boolean {
  return Boolean(session?.authenticated) && session?.authMethod === 'password';
}

export function isCurrentAccount(
  account: Pick<Account, 'name'>,
  session: Pick<SessionInfo, 'authenticated' | 'actor' | 'authMethod'> | null | undefined,
): boolean {
  return Boolean(
    session?.authenticated &&
      session.authMethod === 'password' &&
      session.actor === account.name,
  );
}

export function countLocalAdmins(accounts: readonly Pick<Account, 'role'>[]): number {
  let count = 0;
  for (const a of accounts) {
    if (a.role === 'admin') count += 1;
  }
  return count;
}

/**
 * True when removing or demoting this account would leave no local admin and no
 * active SSO admin rule is known to exist.
 */
export function isLastProtectedAdmin(
  account: Pick<Account, 'role'>,
  accounts: readonly Pick<Account, 'role'>[],
  hasSSOAdminRule = false,
): boolean {
  if (account.role !== 'admin') return false;
  if (hasSSOAdminRule) return false;
  return countLocalAdmins(accounts) <= 1;
}

export function accountStatusInfo(
  account: Pick<Account, 'name' | 'role'>,
  accounts: readonly Pick<Account, 'role'>[],
  session: Pick<SessionInfo, 'authenticated' | 'actor' | 'authMethod' | 'passwordDisabled'> | null | undefined,
  hasSSOAdminRule = false,
): { label: string; tone: 'ok' | 'warn' | ''; note: string } {
  const isSelf = isCurrentAccount(account, session);
  const lastAdmin = isLastProtectedAdmin(account, accounts, hasSSOAdminRule);
  if (session?.passwordDisabled) {
    return {
      label: 'Password sign-in off',
      tone: 'warn',
      note: isSelf ? 'Current session' : lastAdmin ? 'Last local admin' : 'SSO-only mode active',
    };
  }
  if (isSelf) {
    return {
      label: 'Active (this session)',
      tone: 'ok',
      note: lastAdmin ? 'Last local admin' : '',
    };
  }
  return {
    label: 'Active',
    tone: 'ok',
    note: lastAdmin ? 'Last local admin' : '',
  };
}

export function buildCreateAccountPayload(input: {
  name: string;
  role: string;
  password: string;
  confirmPassword: string;
}): ValidationResult<CreateAccountRequest> {
  const name = input.name.trim();
  if (!ACCOUNT_NAME_RE.test(name)) {
    return {
      ok: false,
      error: "Account name must be 1-32 characters: lowercase letters, digits, '.', '_' or '-', starting with a letter.",
    };
  }
  if (input.role !== 'admin' && input.role !== 'viewer') {
    return { ok: false, error: 'Role must be admin or viewer.' };
  }
  if (input.password.length < MIN_PASSWORD_LEN) {
    return { ok: false, error: 'Password must be at least 8 characters.' };
  }
  if (input.password.length > MAX_PASSWORD_LEN) {
    return { ok: false, error: 'Password must be 256 characters or fewer.' };
  }
  if (input.password !== input.confirmPassword) {
    return { ok: false, error: 'Passwords do not match.' };
  }
  return {
    ok: true,
    body: {
      name,
      role: input.role,
      password: input.password,
    },
  };
}

export function buildUpdateAccountRolePayload(role: string): ValidationResult<UpdateAccountRequest> {
  if (role !== 'admin' && role !== 'viewer') {
    return { ok: false, error: 'Role must be admin or viewer.' };
  }
  return { ok: true, body: { role } };
}

export function buildResetAccountPasswordPayload(input: {
  password: string;
  confirmPassword: string;
}): ValidationResult<ResetAccountPasswordRequest> {
  if (input.password.length < MIN_PASSWORD_LEN) {
    return { ok: false, error: 'New password must be at least 8 characters.' };
  }
  if (input.password.length > MAX_PASSWORD_LEN) {
    return { ok: false, error: 'New password must be 256 characters or fewer.' };
  }
  if (input.password !== input.confirmPassword) {
    return { ok: false, error: 'Passwords do not match.' };
  }
  return { ok: true, body: { password: input.password } };
}

export function buildChangeOwnPasswordPayload(input: {
  currentPassword: string;
  password: string;
  confirmPassword: string;
}): ValidationResult<ChangeOwnPasswordRequest> {
  if (!input.currentPassword) {
    return { ok: false, error: 'Current password is required.' };
  }
  if (input.currentPassword.length > MAX_PASSWORD_LEN) {
    return { ok: false, error: 'Current password must be 256 characters or fewer.' };
  }
  if (input.password.length < MIN_PASSWORD_LEN) {
    return { ok: false, error: 'New password must be at least 8 characters.' };
  }
  if (input.password.length > MAX_PASSWORD_LEN) {
    return { ok: false, error: 'New password must be 256 characters or fewer.' };
  }
  if (input.password !== input.confirmPassword) {
    return { ok: false, error: 'New passwords do not match.' };
  }
  if (input.currentPassword === input.password) {
    return { ok: false, error: 'New password must be different from your current password.' };
  }
  return {
    ok: true,
    body: {
      currentPassword: input.currentPassword,
      password: input.password,
    },
  };
}

export function formatShortTimestamp(iso: string | null | undefined): string {
  if (!iso) return '—';
  const trimmed = iso.trim();
  if (!trimmed) return '—';
  if (trimmed.length >= 16 && trimmed.includes('T')) {
    return trimmed.slice(0, 16).replace('T', ' ') + ' UTC';
  }
  return trimmed;
}

export function oauthGrantStatus(
  grant: Pick<OAuthGrant, 'expiresAt' | 'refreshExpiresAt'>,
  nowMs = Date.now(),
): { label: string; tone: 'ok' | 'warn' | 'bad' } {
  const refreshMs = Date.parse(grant.refreshExpiresAt);
  if (Number.isFinite(refreshMs) && refreshMs <= nowMs) {
    return { label: 'Expired', tone: 'bad' };
  }
  const accessMs = Date.parse(grant.expiresAt);
  if (Number.isFinite(accessMs) && accessMs <= nowMs) {
    return { label: 'Idle (refreshable)', tone: 'warn' };
  }
  return { label: 'Active', tone: 'ok' };
}

export function oauthGrantDisplayName(
  grant: Pick<OAuthGrant, 'clientName' | 'clientId'>,
): { title: string; subtitle: string } {
  const name = grant.clientName.trim();
  const id = grant.clientId.trim();
  if (name && id && name !== id) {
    return { title: name, subtitle: id };
  }
  return { title: name || id || 'Connected assistant', subtitle: '' };
}
