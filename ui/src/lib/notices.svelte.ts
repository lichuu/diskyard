// What needs a look, shared by the bell in the top bar and the Overview: the
// Overview's own findings and the server's active alerts, and what this user
// put away. Dismissals live on the server per user, so they follow the owner
// from browser to browser.
import { api } from './client';
import { answerOrder } from './latest';
import { thingsToLookAt, type LookItem } from './overview';
import { getRecoveryReadiness } from './recovery';
import {
  dismiss,
  isDismissed,
  keepCurrent,
  mergeAttention,
  restore,
  type AlertLike,
  type BellItem,
  type Dismissal,
} from './attention';

export const notices = $state<{
  items: LookItem[];
  alerts: AlertLike[];
  dismissed: Dismissal[];
  showDismissed: boolean;
  open: boolean;
  host: string;
}>({ items: [], alerts: [], dismissed: [], showDismissed: false, open: false, host: '' });

let loadedAt = 0;
let saveSeq = 0;
const refreshOrder = answerOrder();

export function setNotices(items: LookItem[]): void {
  notices.items = items;
}

/** Everything that needs a look, dismissed or not, worst first. */
export function bellItems(): BellItem[] {
  return mergeAttention(notices.items, notices.alerts);
}

/** Split into what the bell shows and what the owner put away. */
export function bellSplit(now: number = Date.now()): { shown: BellItem[]; hidden: BellItem[] } {
  const shown: BellItem[] = [];
  const hidden: BellItem[] = [];
  for (const item of bellItems()) (isDismissed(item, notices.dismissed, now) ? hidden : shown).push(item);
  return { shown, hidden };
}

async function save(next: Dismissal[]): Promise<void> {
  notices.dismissed = next;
  const seq = ++saveSeq;
  const res = await api.PUT('/api/v1/me/dismissed-notices', { body: { dismissed: next } }).catch(() => null);
  if (seq === saveSeq && res?.data) notices.dismissed = res.data.dismissed ?? [];
}

/** Puts items away: broken ones for a day, the rest while they stay the same. */
export function dismissNotices(items: BellItem[]): Promise<void> {
  return save(dismiss(notices.dismissed, items));
}

/** Shows items again. */
export function restoreNotices(items: BellItem[]): Promise<void> {
  return save(restore(notices.dismissed, items));
}

/** Forgets the previous user's list on sign-out. */
export function resetNotices(): void {
  notices.items = [];
  notices.alerts = [];
  notices.dismissed = [];
  notices.showDismissed = false;
  notices.open = false;
  notices.host = '';
  loadedAt = 0;
  saveSeq += 1;
  refreshOrder.forget();
}

/** Reads the server's state, at most every half minute unless forced. */
export async function refreshNotices(force = false): Promise<void> {
  const now = Date.now();
  if (!force && now >= loadedAt && now - loadedAt < 30_000) return;
  loadedAt = now;
  const newest = refreshOrder.ask();
  const seq = saveSeq;
  const res = await Promise.all([
    api.GET('/api/v1/status'),
    getRecoveryReadiness(),
    api.GET('/api/v1/alerts'),
    api.GET('/api/v1/me/dismissed-notices'),
  ]).catch(() => null);
  const st = res?.[0].data;
  if (!res || !st || !newest()) return;
  notices.host = st.host.hostname;
  setNotices(
    thingsToLookAt({
      inSync: st.host.inSync,
      includeActive: st.host.includeActive,
      smbActive: st.host.smb.active,
      nfsActive: st.host.nfs.active,
      problems: st.problems ?? [],
      shares: res[1].data?.shares ?? null,
    }),
  );
  const alerts = res[2].data;
  if (alerts) notices.alerts = alerts.active ?? [];
  const stored = res[3].data?.dismissed;
  // A save made while this was loading is newer than what was read.
  if (!stored || seq !== saveSeq) return;
  notices.dismissed = stored;
  // Only a whole picture may drop dismissals of items that are gone.
  if (res[1].data && alerts) {
    const current = keepCurrent(stored, bellItems());
    if (current.length !== stored.length) void save(current);
  }
}
