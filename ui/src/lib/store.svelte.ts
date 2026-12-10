// The one piece of shared state: who is signed in, what the server last said,
// and the messages waiting to be shown.
import { tick } from 'svelte';
import { api, asApiError } from './api';
import type { Session, View } from './types';

export type Tab = 'shares' | 'users' | 'storage' | 'performance' | 'backups' | 'alerts' | 'clients' | 'files' | 'activity' | 'keys' | 'help';

const tabIds: Tab[] = ['shares', 'users', 'storage', 'performance', 'backups', 'alerts', 'clients', 'files', 'activity', 'keys', 'help'];

// The section is in the address (#/backups), so a link, an app shortcut and
// the back button all land where they should.
function fromAddress(): Tab {
  const id = location.hash.replace(/^#\/?/, '').split('/')[0] as Tab;
  return tabIds.includes(id) ? id : 'shares';
}

// Help has pages of its own: #/help is the list, #/help/backups a page, and
// #/help/backups/running-backups a heading on it.
function helpFromAddress(): { page: string; section: string } {
  const [view, page = '', section = ''] = location.hash.replace(/^#\/?/, '').split('/');
  return view === 'help' ? { page, section } : { page: '', section: '' };
}

// A request from an app to be connected (#/authorize/<id>), shown instead of
// the sections until it is answered.
function authorizeFromAddress(): string | null {
  const m = /^#\/authorize\/([a-z2-7]{16})$/.exec(location.hash);
  return m ? m[1] : null;
}

// wanted: a share to open (its name), or '' for a new one, asked for from
// outside the Shares page; that page opens it and clears this.
export const ui = $state<{ view: Tab; session: Session | null; data: View | null; unreachable: string; problems: number; wanted: string | null; authorize: string | null; help: { page: string; section: string } }>({
  view: fromAddress(),
  session: null,
  data: null,
  unreachable: '',
  problems: 0,
  wanted: null,
  authorize: authorizeFromAddress(),
  help: helpFromAddress(),
});

export function leaveAuthorize() {
  ui.authorize = null;
  history.replaceState(null, '', '#/shares');
  ui.view = 'shares';
}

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

// Help, or one page of it. A link in the page itself needs none of this: it
// is an ordinary link to the address, and the address is followed below.
export function openHelp(page = '') {
  const to = page ? '#/help/' + page : '#/help';
  if (ui.view === 'help' && ui.help.page === page && !ui.help.section) return;
  if (history.state?.dialog) history.replaceState(null, '', to);
  else history.pushState(null, '', to);
  ui.help = { page, section: '' };
  if (ui.view !== 'help') show('help');
}

addEventListener('popstate', () => {
  ui.authorize = authorizeFromAddress();
  ui.help = helpFromAddress();
  const id = fromAddress();
  if (id !== ui.view) show(id);
});

// A viewer may look but not change; the server enforces it, this only hides the controls.
export const canChange = () => ui.session?.role !== 'viewer';
// A member sees their own share account and nothing of the server.
export const isMember = () => ui.session?.role === 'member';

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

// ---- live updates: one stream from the server says what changed ----

export type Topic = 'state' | 'backups' | 'alerts' | 'storage' | 'clients' | 'push' | 'snapshots' | 'replication';
const topics: Topic[] = ['state', 'backups', 'alerts', 'storage', 'clients', 'push', 'snapshots', 'replication'];

// onLive runs fn when the server says that part changed; a page calls it
// while it is shown and calls what it returns when it goes away.
export function onLive(topic: Topic, fn: () => void): () => void {
  const name = 'diskyard:' + topic;
  addEventListener(name, fn);
  return () => removeEventListener(name, fn);
}
const tell = (topic: Topic) => dispatchEvent(new Event('diskyard:' + topic));

let stream: EventSource | null = null;
let again = 0;

function listen() {
  // Called once the state has been read, which only a signed-in session can do.
  if (stream || !ui.session || ui.session.features?.events === false || !('EventSource' in window)) return;
  const es = new EventSource('api/events');
  stream = es;
  const data = (e: Event): Record<string, unknown> => {
    try {
      return JSON.parse((e as MessageEvent).data || '{}');
    } catch {
      return {};
    }
  };
  const stop = () => {
    es.close();
    if (stream === es) stream = null;
  };
  es.addEventListener('hello', (e) => {
    const v = data(e).version;
    if (v && ui.session?.version && v !== ui.session.version && !document.querySelector('dialog[open]')) location.reload();
  });
  es.addEventListener('state', () => {
    // What this page changed itself it reads again straight away; only read
    // here if no read has started since the server said so.
    const heard = Date.now();
    setTimeout(() => {
      if (loadStarted < heard) refresh();
    }, 250);
    tell('state');
  });
  es.addEventListener('alerts', (e) => {
    const n = data(e).count;
    if (typeof n === 'number') showProblems(n);
    tell('alerts');
  });
  for (const t of ['backups', 'storage', 'clients', 'push', 'snapshots', 'replication'] as Topic[]) es.addEventListener(t, () => tell(t));
  es.addEventListener('resync', () => {
    refresh();
    topics.forEach(tell);
  });
  es.addEventListener('bye', (e) => {
    stop();
    if (data(e).reason === 'shutdown') retry(5000); // diskyard is restarting
    else signedOut();
  });
  es.onerror = () => {
    // The browser tries again by itself unless the server refused outright
    // (signed out, or too many streams): then ask where things stand.
    if (es.readyState !== EventSource.CLOSED) return;
    stop();
    retry(30_000);
  };
}

function retry(after: number) {
  clearTimeout(again);
  again = setTimeout(async () => {
    if (!ui.session?.authenticated) return;
    try {
      const now = await api<Session>('GET', 'session');
      if (!now.authenticated) return signedOut();
      if (now.version && ui.session.version && now.version !== ui.session.version && !document.querySelector('dialog[open]')) return location.reload();
      listen();
      refresh();
      topics.forEach(tell);
    } catch {
      retry(after);
    }
  }, after);
}

export function signedOut() {
  clearTimeout(again);
  stream?.close();
  stream = null;
  // Keep what the server said about itself (sign-in methods, demo) for the sign-in screen.
  ui.session = { ...ui.session, authenticated: false };
  ui.data = null;
}

let loadedAt = 0;
let loadStarted = 0;

export async function loadState() {
  loadStarted = Date.now();
  ui.data = await api<View>('GET', 'state');
  loadedAt = Date.now();
  countProblems();
  listen();
}

// How many things are wrong right now: shown on the Alerts entry and, for the
// installed app, as the number on its icon.
async function countProblems() {
  try {
    const a = await api<{ current: unknown[] | null }>('GET', 'alerts');
    showProblems(a.current?.length ?? 0);
  } catch {
    // the count is a nicety; the Alerts page reports its own errors
  }
}

function showProblems(n: number) {
  ui.problems = n;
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
    if (!isMember()) await loadState();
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
    if (ui.session.authenticated && !isMember()) await loadState();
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
