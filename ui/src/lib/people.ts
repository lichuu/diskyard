// People: everyone who can use the console, in one list. Single sign-on
// users come from the provider and can be signed out or blocked here; local
// accounts have a password set here. Pure helpers, so the panel stays thin.
import type { components } from './api.gen';

type Account = components['schemas']['Account'];
type SessionInfo = components['schemas']['SessionInfo'];
export type SSOUser = components['schemas']['SSOUser'];
export type PersonRole = 'admin' | 'viewer' | 'member';

type SessionLike = Pick<SessionInfo, 'authenticated' | 'actor' | 'authMethod' | 'role'> | null | undefined;

export interface Person {
  /** Unique in the list: sso:<id>, local:<name>, or self when the server has no record of you yet. */
  key: string;
  kind: 'sso' | 'local';
  name: string;
  role: PersonRole;
  self: boolean;
  blocked: boolean;
  /** The server's record; absent for yourself when you signed in before it kept one. */
  sso?: SSOUser;
  account?: Account;
}

function asRole(role: string | undefined): PersonRole {
  return role === 'admin' || role === 'viewer' ? role : 'member';
}

/** You first, then everyone who can sign in by name, the blocked last. */
export function buildPeople(
  accounts: readonly Account[],
  ssoUsers: readonly SSOUser[],
  session: SessionLike,
): Person[] {
  const signedIn = Boolean(session?.authenticated);
  const viaSSO = signedIn && session?.authMethod === 'oidc';
  const viaPassword = signedIn && session?.authMethod === 'password';
  const people: Person[] = [];
  for (const u of ssoUsers) {
    people.push({
      key: `sso:${u.id}`,
      kind: 'sso',
      name: u.name,
      role: asRole(u.role),
      self: viaSSO && session?.actor === u.name,
      blocked: u.blocked,
      sso: u,
    });
  }
  for (const a of accounts) {
    people.push({
      key: `local:${a.name}`,
      kind: 'local',
      name: a.name,
      role: a.role,
      self: viaPassword && session?.actor === a.name,
      blocked: false,
      account: a,
    });
  }
  // Signed in through the provider before the server kept a record: you are
  // still someone who uses the console.
  if (viaSSO && session?.actor && !people.some((p) => p.self)) {
    people.push({ key: 'self', kind: 'sso', name: session.actor, role: asRole(session.role), self: true, blocked: false });
  }
  return people.sort(
    (a, b) =>
      Number(b.self) - Number(a.self) ||
      Number(a.blocked) - Number(b.blocked) ||
      a.name.localeCompare(b.name),
  );
}

export function roleLabel(role: PersonRole): string {
  return role === 'admin' ? 'Admin' : role === 'viewer' ? 'Viewer' : 'Member';
}

/** What the role lets them do, in a few words. */
export function roleWords(role: PersonRole): string {
  return role === 'admin'
    ? 'can change everything'
    : role === 'viewer'
      ? 'can look, never change'
      : 'sees only their own share account';
}

/** How they sign in, saying so when password sign-in is turned off. */
export function signInWith(
  person: Pick<Person, 'kind'>,
  providerName: string | undefined,
  passwordDisabled: boolean | undefined,
): string {
  if (person.kind === 'sso') return providerName?.trim() || 'Single sign-on';
  return passwordDisabled ? 'Password, turned off' : 'Password';
}

/** How long ago, in words a person would say. */
export function agoWords(iso: string | undefined, now: number = Date.now()): string {
  const t = iso ? Date.parse(iso) : NaN;
  if (!Number.isFinite(t)) return '';
  const min = Math.floor((now - t) / 60000);
  if (min < 1) return 'just now';
  if (min < 60) return min === 1 ? '1 minute ago' : `${min} minutes ago`;
  const hours = Math.floor(min / 60);
  if (hours < 24) return hours === 1 ? '1 hour ago' : `${hours} hours ago`;
  const days = Math.floor(hours / 24);
  if (days === 1) return 'yesterday';
  if (days < 60) return `${days} days ago`;
  return `on ${new Date(t).toLocaleDateString()}`;
}

/** The row's time cell: when they last signed in, or when the account was added. */
export function lastSeenWords(person: Person, now: number = Date.now()): string {
  if (person.sso) {
    const when = agoWords(person.sso.lastSignIn, now);
    return when ? `Signed in ${when}` : '';
  }
  if (person.account) {
    const when = agoWords(person.account.createdAt, now);
    return when ? `Added ${when}` : '';
  }
  return person.self ? 'Signed in now' : '';
}

/** "Signed in 3 days ago" reads on after a comma as "signed in 3 days ago". */
export function lowerFirst(s: string): string {
  return s.charAt(0).toLowerCase() + s.slice(1);
}

/** Browsers signed in now, for the opened row. */
export function browsersWords(n: number, self: boolean): string {
  if (n <= 0) return 'None signed in now';
  const count = n === 1 ? '1 signed in now' : `${n} signed in now`;
  return self ? `${count}, this one included` : count;
}

/** Connected assistants they approved, for the opened row. */
export function appsWords(n: number, self: boolean): string {
  if (n <= 0) return 'None';
  return `${n} ${n === 1 ? 'assistant' : 'assistants'} ${self ? 'you' : 'they'} approved`;
}

export type PersonAction = 'set-password' | 'role' | 'delete' | 'sign-out' | 'block' | 'unblock';

export interface PersonMenuEntry {
  id: PersonAction;
  label: string;
  danger?: boolean;
}

/**
 * What an admin can do to this person. Single sign-on: sign out or block
 * (yourself: only your other browsers). Local accounts keep the last-admin
 * rule: the last admin cannot be made a viewer or deleted.
 */
export function personMenu(person: Person, lastLocalAdmin: boolean): PersonMenuEntry[] {
  if (person.kind === 'sso') {
    if (!person.sso) return [];
    if (person.self) return [{ id: 'sign-out', label: 'Sign out other browsers' }];
    if (person.blocked) return [{ id: 'unblock', label: 'Unblock' }];
    return [
      { id: 'sign-out', label: 'Sign out everywhere' },
      { id: 'block', label: 'Block', danger: true },
    ];
  }
  const out: PersonMenuEntry[] = [{ id: 'set-password', label: 'Set password' }];
  if (person.role === 'admin') {
    if (!lastLocalAdmin) out.push({ id: 'role', label: 'Make viewer' });
  } else {
    out.push({ id: 'role', label: 'Make admin' });
  }
  if (!lastLocalAdmin) out.push({ id: 'delete', label: 'Delete', danger: true });
  return out;
}

export interface ConfirmWords {
  title: string;
  message: string;
  confirmLabel: string;
  danger: boolean;
}

/** The confirm dialog for a single sign-on action, in plain words. */
export function ssoConfirm(
  action: 'sign-out' | 'block' | 'unblock',
  person: Pick<Person, 'name' | 'self'>,
  providerName: string | undefined,
): ConfirmWords {
  const provider = providerName?.trim() || 'single sign-on';
  if (action === 'sign-out' && person.self) {
    return {
      title: 'Sign out your other browsers?',
      message:
        'Every other browser you signed in on is signed out, the assistants you approved are disconnected, ' +
        'and alerts stop on all your phones and browsers, this one too. This browser stays signed in. ' +
        'Turn alerts on again under Alerts.',
      confirmLabel: 'Sign out other browsers',
      danger: false,
    };
  }
  if (action === 'sign-out') {
    return {
      title: `Sign out ${person.name} everywhere?`,
      message:
        'Every browser they use is signed out, the assistants they approved are disconnected, ' +
        `and their phone and browser alerts stop. They can sign in again with ${provider} right away.`,
      confirmLabel: 'Sign out',
      danger: false,
    };
  }
  if (action === 'block') {
    return {
      title: `Block ${person.name}?`,
      message:
        'They are signed out everywhere, the assistants they approved are disconnected, ' +
        'their phone and browser alerts stop, and this server refuses them until you unblock them. ' +
        `This applies to this server only: it does not remove them from ${provider}.`,
      confirmLabel: 'Block',
      danger: true,
    };
  }
  return {
    title: `Unblock ${person.name}?`,
    message: `They can sign in with ${provider} again, as long as a sign-in rule still lets them in.`,
    confirmLabel: 'Unblock',
    danger: false,
  };
}

/**
 * The one quiet line under People when password sign-in is off, or '' when
 * there is nothing to say.
 */
export function signInNote(
  people: readonly Pick<Person, 'kind'>[],
  providerName: string | undefined,
  passwordDisabled: boolean | undefined,
): string {
  if (!passwordDisabled) return '';
  const provider = providerName?.trim() || 'single sign-on';
  const locals = people.some((p) => p.kind === 'local');
  return locals
    ? `People sign in with ${provider}. Password sign-in is off, so accounts with a password cannot sign in.`
    : `People sign in with ${provider}.`;
}
