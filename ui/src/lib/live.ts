// The live connection: the server names a topic (shares, users, storage, jobs,
// config) whenever something in it changed, and the console reads it again.
//
// A browser allows six connections to a server over HTTP/1.1, for all tabs
// together, and a live connection keeps one. So only a tab that is looked at
// has one. If anything changed while there was none, the page is told once,
// as a change of everything, as soon as it is back.

const TOPICS = ['shares', 'users', 'storage', 'jobs', 'config'];

/**
 * Changes are told at once, up to BURST of them in a row; after that one every
 * GAP_MS, for all that came meanwhile. Each quiet GAP_MS gives one back.
 */
const BURST = 5;
const GAP_MS = 500;
/** The server says something every 25 s. Quiet for this long, the connection is dead. */
const QUIET_MS = 60_000;
/** The first wait after a refusal; it doubles up to RETRY_MAX_MS. */
const RETRY_MS = 3000;
const RETRY_MAX_MS = 30_000;

export interface LiveHandlers {
  /** The topic that changed, or '' when it may be any of them. */
  onChange: (topic: string) => void;
  onConnected: (connected: boolean) => void;
}

/** Connects while the page is visible, until the returned function is called. */
export function connectLive({ onChange, onConnected }: LiveHandlers): () => void {
  let es: EventSource | null = null;
  let opening: ReturnType<typeof setTimeout> | undefined;
  let telling: ReturnType<typeof setTimeout> | undefined;
  let retryMs = RETRY_MS;
  let quiet: ReturnType<typeof setTimeout> | undefined;
  /** Each change told moves this on by GAP_MS; it is never ahead of now. */
  let spent = 0;
  const changed = new Set<string>();
  // The id of the newest event this page knows of.
  let newest = '';
  // Something may have been missed, whatever the ids say. Not at the start:
  // the page loads by itself.
  let missed = document.hidden;

  function spentBy(now: number): number {
    return Math.min(now, Math.max(spent, now - BURST * GAP_MS));
  }

  function tell() {
    telling = undefined;
    spent = spentBy(Date.now()) + GAP_MS;
    const [only] = changed;
    const topic = changed.size === 1 ? only : '';
    changed.clear();
    onChange(topic);
  }

  function change(topic: string) {
    changed.add(topic);
    if (telling) return;
    const now = Date.now();
    const wait = spentBy(now) + GAP_MS - now;
    if (wait <= 0) tell();
    else telling = setTimeout(tell, wait);
  }

  // A machine that slept or a network that went away can leave a connection
  // open that nothing comes through any more.
  function heard() {
    clearTimeout(quiet);
    quiet = setTimeout(() => {
      close();
      missed = true;
      onConnected(false);
      open();
    }, QUIET_MS);
  }

  function open() {
    heard();
    const source = new EventSource('/api/v1/events');
    es = source;
    source.addEventListener('ping', heard);
    source.addEventListener('hello', (e) => {
      heard();
      retryMs = RETRY_MS;
      onConnected(true);
      if (missed || (newest && e.lastEventId !== newest)) change('');
      missed = false;
      newest = e.lastEventId;
    });
    source.onerror = () => {
      // Also what the page was reading just now may not have arrived.
      missed = true;
      onConnected(false);
      // After a lost connection the browser tries again by itself, after an
      // answer that is no event stream it does not.
      if (source.readyState !== EventSource.CLOSED) return heard();
      clearTimeout(quiet);
      opening = setTimeout(open, retryMs);
      retryMs = Math.min(RETRY_MAX_MS, retryMs * 2);
    };
    for (const topic of TOPICS) {
      source.addEventListener(topic, (e) => {
        heard();
        newest = e.lastEventId;
        change(topic);
      });
    }
  }

  function close() {
    clearTimeout(opening);
    clearTimeout(quiet);
    clearTimeout(telling);
    telling = undefined;
    if (changed.size > 0 || !newest) missed = true;
    changed.clear();
    es?.close();
    es = null;
  }

  function onVisibility() {
    close();
    retryMs = RETRY_MS;
    if (!document.hidden) open();
  }

  document.addEventListener('visibilitychange', onVisibility);
  if (!document.hidden) open();
  return () => {
    document.removeEventListener('visibilitychange', onVisibility);
    close();
  };
}
