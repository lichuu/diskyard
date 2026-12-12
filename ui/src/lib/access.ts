import type { components } from './api.gen';

export type SessionLike = components['schemas']['SessionInfo'];
type SetupRequestBody = components['schemas']['SetupInBody'];
type OIDCConfigLike = components['schemas']['OIDCConfig'];

export interface LoginRequestBody {
  name?: string;
  password: string;
}

export type PayloadResult<T> =
  | { ok: true; body: T }
  | { ok: false; error: string };

export interface OIDCFormState {
  enabled: boolean;
  name: string;
  issuer: string;
  clientId: string;
  redirectUrl: string;
  adminGroupsText: string;
  adminEmailsText: string;
  adminSubjectsText: string;
  viewerGroupsText: string;
  viewerEmailsText: string;
  viewerSubjectsText: string;
  memberGroupsText: string;
  memberEmailsText: string;
  memberSubjectsText: string;
  disablePassword: boolean;
}

const ACCOUNT_NAME_RE = /^[a-z][a-z0-9_.-]{0,31}$/;

/**
 * True when an authenticated session is restricted to the member self-service
 * share-account view. Both "admin" and read-only "viewer" sessions use the
 * main console.
 */
export function isMemberSelfService(
  session: Pick<SessionLike, 'authenticated' | 'role'> | null | undefined,
): boolean {
  if (!session?.authenticated) return false;
  return session.role !== 'admin' && session.role !== 'viewer';
}

/** True when an authenticated session is a read-only viewer. */
export function isReadOnlySession(
  session: Pick<SessionLike, 'authenticated' | 'role'> | null | undefined,
): boolean {
  return Boolean(session?.authenticated) && session?.role === 'viewer';
}

/** True when local password sign-in is disabled for normal login. */
export function isPasswordLoginDisabled(
  session: Pick<SessionLike, 'setupRequired' | 'passwordDisabled'> | null | undefined,
): boolean {
  return Boolean(session && !session.setupRequired && session.passwordDisabled);
}

/** Build and validate the POST /api/v1/auth/setup request body. */
export function buildSetupPayload(input: {
  setupCode: string;
  name?: string;
  password: string;
}): PayloadResult<SetupRequestBody> {
  const setupCode = input.setupCode.trim();
  if (!setupCode) {
    return {
      ok: false,
      error: "Enter the one-time setup code from 'sudo -u _diskyard diskyard setup-code' on the server.",
    };
  }
  const name = (input.name ?? '').trim();
  if (name && !ACCOUNT_NAME_RE.test(name)) {
    return {
      ok: false,
      error: "Account name must be 1-32 characters: lowercase letters, digits, '.', '_' or '-', starting with a letter.",
    };
  }
  if (input.password.length < 8) {
    return { ok: false, error: 'Admin password must be at least 8 characters.' };
  }
  const body: SetupRequestBody = { setupCode, password: input.password };
  if (name) body.name = name;
  return { ok: true, body };
}

/** Build and validate the POST /api/v1/auth/login request body. */
export function buildLoginPayload(input: {
  name?: string;
  password: string;
}): PayloadResult<LoginRequestBody> {
  if (!input.password) {
    return { ok: false, error: 'Password is required.' };
  }
  const name = (input.name ?? '').trim();
  const body: LoginRequestBody = { password: input.password };
  if (name) body.name = name;
  return { ok: true, body };
}

/** Parse a comma- or newline-separated OIDC rule list, trimming and deduplicating. */
export function parseRuleList(raw: string): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  for (const part of raw.split(/[,\n]/)) {
    const item = part.trim();
    if (!item || seen.has(item)) continue;
    seen.add(item);
    out.push(item);
  }
  return out;
}

/** Format an OIDC rule list for display in a form input. */
export function formatRuleList(list: readonly string[] | null | undefined): string {
  return (list ?? []).join(', ');
}

export function defaultOIDCFormState(): OIDCFormState {
  return {
    enabled: false,
    name: 'Pocket ID',
    issuer: '',
    clientId: '',
    redirectUrl: '',
    adminGroupsText: '',
    adminEmailsText: '',
    adminSubjectsText: '',
    viewerGroupsText: '',
    viewerEmailsText: '',
    viewerSubjectsText: '',
    memberGroupsText: '',
    memberEmailsText: '',
    memberSubjectsText: '',
    disablePassword: false,
  };
}

/** Hydrate OIDC form fields from server config, preserving all V1/V2 restriction lists. */
export function oidcConfigToFormState(oidc: OIDCConfigLike | null | undefined): OIDCFormState {
  if (!oidc) return defaultOIDCFormState();
  return {
    enabled: Boolean(oidc.enabled),
    name: oidc.name || 'SSO',
    issuer: oidc.issuer || '',
    clientId: oidc.clientId || '',
    redirectUrl: oidc.redirectUrl || '',
    adminGroupsText: formatRuleList(oidc.adminGroups),
    adminEmailsText: formatRuleList(oidc.adminEmails),
    adminSubjectsText: formatRuleList(oidc.adminSubjects),
    viewerGroupsText: formatRuleList(oidc.viewerGroups),
    viewerEmailsText: formatRuleList(oidc.viewerEmails),
    viewerSubjectsText: formatRuleList(oidc.viewerSubjects),
    memberGroupsText: formatRuleList(oidc.memberGroups),
    memberEmailsText: formatRuleList(oidc.memberEmails),
    memberSubjectsText: formatRuleList(oidc.memberSubjects),
    disablePassword: Boolean(oidc.disablePassword),
  };
}

function optionalList(raw: string): string[] | undefined {
  const list = parseRuleList(raw);
  return list.length > 0 ? list : undefined;
}

/**
 * Build an OIDCConfig payload from form state, preserving every role's
 * groups/emails/subjects restrictions, disablePassword, and existing hasSecret.
 */
export function buildOIDCConfig(
  form: OIDCFormState,
  existing?: Pick<OIDCConfigLike, 'hasSecret'> | null,
): OIDCConfigLike {
  return {
    enabled: Boolean(form.enabled),
    name: form.name.trim(),
    issuer: form.issuer.trim(),
    clientId: form.clientId.trim(),
    redirectUrl: form.redirectUrl.trim(),
    adminGroups: optionalList(form.adminGroupsText),
    adminEmails: optionalList(form.adminEmailsText),
    adminSubjects: optionalList(form.adminSubjectsText),
    viewerGroups: optionalList(form.viewerGroupsText),
    viewerEmails: optionalList(form.viewerEmailsText),
    viewerSubjects: optionalList(form.viewerSubjectsText),
    memberGroups: optionalList(form.memberGroupsText),
    memberEmails: optionalList(form.memberEmailsText),
    memberSubjects: optionalList(form.memberSubjectsText),
    disablePassword: Boolean(form.disablePassword),
    hasSecret: Boolean(existing?.hasSecret),
  };
}

export function countOIDCRules(
  oidc: Pick<
    OIDCConfigLike,
    | 'adminGroups'
    | 'adminEmails'
    | 'adminSubjects'
    | 'viewerGroups'
    | 'viewerEmails'
    | 'viewerSubjects'
    | 'memberGroups'
    | 'memberEmails'
    | 'memberSubjects'
  > | null | undefined,
): { admin: number; viewer: number; member: number; total: number } {
  if (!oidc) return { admin: 0, viewer: 0, member: 0, total: 0 };
  const admin =
    (oidc.adminGroups?.length ?? 0) +
    (oidc.adminEmails?.length ?? 0) +
    (oidc.adminSubjects?.length ?? 0);
  const viewer =
    (oidc.viewerGroups?.length ?? 0) +
    (oidc.viewerEmails?.length ?? 0) +
    (oidc.viewerSubjects?.length ?? 0);
  const member =
    (oidc.memberGroups?.length ?? 0) +
    (oidc.memberEmails?.length ?? 0) +
    (oidc.memberSubjects?.length ?? 0);
  return { admin, viewer, member, total: admin + viewer + member };
}

/**
 * Client-side mirror of internal/domain (*OIDCConfig).Validate.
 * Enforces deny-by-default rules and prevents locking out all admins.
 */
export function validateOIDCConfig(oidc: OIDCConfigLike): string {
  if (!oidc.enabled) return '';
  if (!oidc.issuer.trim()) return 'Single sign-on needs an issuer URL.';
  if (!oidc.redirectUrl.trim()) return 'Single sign-on needs a redirect URL.';
  if (!oidc.clientId.trim()) return 'Single sign-on needs a client ID.';
  const counts = countOIDCRules(oidc);
  if (counts.total === 0) {
    return 'Single sign-on is deny-by-default: add at least one admin, viewer, or member rule (group, email, or subject), or nobody at the provider can sign in.';
  }
  if (oidc.disablePassword && counts.admin === 0) {
    return 'Password sign-in cannot be disabled without at least one admin rule (admin group, email, or subject), or nobody could administer this server.';
  }
  return '';
}
