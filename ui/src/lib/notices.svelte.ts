// What needs a look, shared by the bell in the sidebar and the Overview.
import { api } from './client';
import { thingsToLookAt, type LookItem } from './overview';
import { getRecoveryReadiness } from './recovery';

export const notices = $state<{ items: LookItem[]; open: boolean; host: string }>({ items: [], open: false, host: '' });

let loadedAt = 0;

export function setNotices(items: LookItem[]): void {
  notices.items = items;
  loadedAt = Date.now();
}

/** Reads the server's state, at most every half minute unless forced. */
export async function refreshNotices(force = false): Promise<void> {
  if (!force && Date.now() - loadedAt < 30_000) return;
  loadedAt = Date.now();
  const res = await Promise.all([api.GET('/api/v1/status'), getRecoveryReadiness()]).catch(() => null);
  const st = res?.[0].data;
  if (!st) return;
  notices.host = st.host.hostname;
  setNotices(
    thingsToLookAt({
      inSync: st.host.inSync,
      includeActive: st.host.includeActive,
      smbActive: st.host.smb.active,
      nfsActive: st.host.nfs.active,
      problems: st.problems ?? [],
      shares: res?.[1].data?.shares ?? [],
    }),
  );
}
