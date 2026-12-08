// The one piece of shared state: who is signed in, what the server last said,
// and the messages waiting to be shown.
import { tick } from 'svelte';
import { api, asApiError } from './api';
import type { Session, View } from './types';

export type Tab = 'shares' | 'users' | 'storage' | 'backups' | 'alerts' | 'clients' | 'files' | 'activity' | 'keys';

const tabIds: Tab[] = ['shares', 'users', 'storage', 'backups', 'alerts', 'clients', 'files', 'activity', 'keys'];

// The section is in the address (#/backups), so a link, an app shortcut and
// the back button all land where they should.
function fromAddress(): Tab {
  const id = location.hash.replace(/^#\/?/, '') as Tab;
  return tabIds.includes(id) ? id : 'shares';
}

// wanted: a share to open (its name), or '' for a new one, asked for from
// outside the Shares page; that page opens it and clears this.
export const ui = $state<{ view: Tab; session: Session | null; data: View | null; unreachable: string; problems: number; wanted: string | null }>({
  view: fromAddress(),
  session: null,
  data: null,
  unreachable: '',
  problems: 0,
  wanted: null,
});

// The page fades from one section to the next where the browser can do it
// and the person has not asked for less motion.
function show(id: Tab) {
  const doc = document as Document & { startViewTransition?: (f: () => Promise<void>) => unknown };
  if (!doc.startViewTransition || matchMedia('(prefers-reduced-motion: reduce)').matches) {
    ui.view = id;
    return;
  }
  doc.startViewTransition(async () => {
    ui.view = id;
    await tick();
  });
}

export function navigate(id: Tab) {
  if (ui.view === id) return;
  show(id);
  // Leaving from a dialog (the More sheet) replaces the dialog's entry, so
  // going back does not land on a dialog that is no longer open.
  if (history.state?.dialog) history.replaceState(null, '', '#/' + id);
  else history.pushState(null, '', '#/' + id);
}

addEventListener('popstate', () => {
  const id = fromAddress();
  if (id !== ui.view) show(id);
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

let loadedAt = 0;

export async function loadState() {
  ui.data = await api<View>('GET', 'state');
  loadedAt = Date.now();
  countProblems();
}

// How many things are wrong right now: shown on the Alerts entry and, for the
// installed app, as the number on its icon.
async function countProblems() {
  try {
    const a = await api<{ current: unknown[] | null }>('GET', 'alerts');
    ui.problems = a.current?.length ?? 0;
  } catch {
    return; // the count is a nicety; the Alerts page reports its own errors
  }
  const nav = navigator as Navigator & { setAppBadge?: (n: number) => Promise<void>; clearAppBadge?: () => Promise<void> };
  (ui.problems ? nav.setAppBadge?.(ui.problems) : nav.clearAppBadge?.())?.catch(() => {});
}

// Coming back to the app after a while (a phone unlocked, a tab switched to):
// show what is true now, and pick up a new version of diskyard if there is one.
export async function resume() {
  if (!ui.session?.authenticated || Date.now() - loadedAt < 30_000) return;
  try {
    const now = await api<Session>('GET', 'session');
    if (now.version && ui.session.version && now.version !== ui.session.version && !document.querySelector('dialog[open]')) {
      location.reload();
      return;
    }
    if (!now.authenticated) return signedOut();
    await loadState();
  } catch (err) {
    const e = asApiError(err);
    if (e.status === 401) signedOut();
    // otherwise say nothing: the next thing the person does will report it
  }
}

// The browser's own offer to install the page as an app, kept until asked for.
type InstallOffer = Event & { prompt: () => Promise<void>; userChoice: Promise<{ outcome: string }> };
export const app = $state<{ offer: InstallOffer | null; installed: boolean }>({
  offer: null,
  installed: matchMedia('(display-mode: standalone)').matches || (navigator as Navigator & { standalone?: boolean }).standalone === true,
});
addEventListener('beforeinstallprompt', (e) => {
  e.preventDefault();
  app.offer = e as InstallOffer;
});
addEventListener('appinstalled', () => {
  app.offer = null;
  app.installed = true;
});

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
