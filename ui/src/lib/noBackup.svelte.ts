// The "No backup needed" mark of a share, set from Shares and from Protection.
import { api, apiErr, requestError } from './client';
import { refreshNotices } from './notices.svelte';
import type { Share } from './shares';
import { toast } from './ui.svelte';

/**
 * Saves the whole share with only the mark changed. Resolves to the error,
 * already shown as a toast, or ''.
 */
export async function setNoBackup(sh: Share, noBackup: boolean): Promise<string> {
  const body: Share = { ...$state.snapshot(sh), noBackup };
  const res = await api.PUT('/api/v1/shares/{name}', { params: { path: { name: sh.name } }, body }).catch(requestError);
  if (res.error) {
    const err = apiErr(res.error);
    toast.err(err);
    return err;
  }
  toast.ok(noBackup ? `"${sh.name}" needs no backup.` : `"${sh.name}" needs a backup.`);
  void refreshNotices(true);
  return '';
}
