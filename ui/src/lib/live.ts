// The live connection: the server names a topic (shares, users, storage, jobs,
// config) whenever something in it changed, and the console reads it again.
//
// A browser allows six connections to a server over HTTP/1.1, for all tabs
// together, and a live connection keeps one. So only a tab that is looked at
// has one. If anything changed while there was none, the page is told once,
// as a change of everything, as soon as it is back.

const TOPICS = ['shares', 'users', 'storage', 'jobs', 'config'];

/** Changes this close together are told as one. */
const MERGE_MS = 20;
/** The least time from one change told to the next. */
const GAP_MS = 500;
/** The first wait after a refusal; it doubles up to RETRY_MAX_MS. */
const RETRY_MS = 3000;
const RETRY_MAX_MS = 30_000;

export interface LiveHandlers {
  /** The topic that changed, or '' when it may be any of them. */
  onChange: (topic: string) => void;
  onConnected: (connected: boolean) => void;
  /** The server, or a proxy before it, refused the connection. */
  onRefused: () => void;
}

/** Connects while the page is visible, until the returned function is called. */
export function connectLive({ onChange, onConnected, onRefused }: LiveHandlers): () => void {
  let es: EventSource | null = null;
  let opening: ReturnType<typeof setTimeout> | undefined;
  let telling: ReturnType<typeof setTimeout> | undefined;
  let retryMs = RETRY_MS;
  let toldAt = 0;
  const changed = new Set<string>();
  // The id of the newest event this page knows of.
  let newest = '';
  // Something may have been missed, whatever the ids say. Not at the start:
  // the page loads by itself.
  let missed = document.hidden;

  function change(topic: string) {
    changed.add(topic);
    telling ??= setTimeout(
      () => {
        telling = undefined;
        toldAt = Date.now();
        const [only] = changed;
        const topic = changed.size === 1 ? only : '';
        changed.clear();
        onChange(topic);
      },
      Math.min(GAP_MS, Math.max(MERGE_MS, toldAt + GAP_MS - Date.now())),
    );
  }

  function open() {
    const source = new EventSource('/api/v1/events');
    es = source;
    source.addEventListener('hello', (e) => {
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
      if (source.readyState !== EventSource.CLOSED) return;
      opening = setTimeout(open, retryMs);
      retryMs = Math.min(RETRY_MAX_MS, retryMs * 2);
      onRefused();
    };
    for (const topic of TOPICS) {
      source.addEventListener(topic, (e) => {
        newest = e.lastEventId;
        change(topic);
      });
    }
  }

  function close() {
    clearTimeout(opening);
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
