// The one piece of shared state: who is signed in, what the server last said,
// and the messages waiting to be shown.
import { api, asApiError } from './api';
import type { Session, View } from './types';

export type Tab = 'shares' | 'users' | 'storage' | 'backups' | 'alerts' | 'clients' | 'files' | 'activity' | 'keys';

export const ui = $state<{ view: Tab; session: Session | null; data: View | null; unreachable: string }>({
  view: 'shares',
  session: null,
  data: null,
  unreachable: '',
});

// A viewer may look but not change; the server enforces it, this only hides the controls.
export const canChange = () => ui.session?.role !== 'viewer';

export const toasts = $state<{ id: number; message: string; bad: boolean }[]>([]);
let nextToast = 1;

export function toast(message: string, bad = false) {
  const id = nextToast++;
  toasts.push({ id, message, bad });
  setTimeout(() => {
    const i = toasts.findIndex((t) => t.id === id);
    if (i >= 0) toasts.splice(i, 1);
  }, bad ? 9000 : 4500);
}

export function warn(warnings: string[] | null | undefined) {
  (warnings || []).forEach((w) => toast(w, true));
}

// fail shows an error from something the person did. A lost session goes back to sign-in.
export function fail(err: unknown) {
  const e = asApiError(err);
  if (e.status === 401) {
    signedOut();
    return;
  }
  toast(e.message, true);
}

export function signedOut() {
  // Keep what the server said about itself (sign-in methods, demo) for the sign-in screen.
  ui.session = { ...ui.session, authenticated: false };
  ui.data = null;
}

export async function loadState() {
  ui.data = await api<View>('GET', 'state');
}

export async function refresh() {
  try {
    await loadState();
  } catch (err) {
    fail(err);
  }
}

export async function start() {
  ui.unreachable = '';
  try {
    ui.session = await api<Session>('GET', 'session');
    if (ui.session.authenticated) await loadState();
  } catch (err) {
    const e = asApiError(err);
    if (e.status === 401) signedOut();
    else ui.unreachable = e.message;
  }
}

// confirm asks before something that cannot be undone from here.
export const asking = $state<{ current: { title: string; detail: string; action: string; resolve: (ok: boolean) => void } | null }>({ current: null });

export function confirm(title: string, detail: string, action: string): Promise<boolean> {
  return new Promise((resolve) => {
    asking.current = { title, detail, action, resolve };
  });
}
