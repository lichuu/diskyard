<script lang="ts">
  import { api } from '../lib/api';
  import { canChange, fail, refresh, toast, warn } from '../lib/store.svelte';
  import type { ChangeResult, View } from '../lib/types';

  let { data }: { data: View } = $props();

  const usesSMB = $derived(data.shares.some((s) => s.smb.enabled));
  const usesNFS = $derived(data.shares.some((s) => s.nfs.enabled));

  // "unknown" is not reported: we only say a service is stopped when the
  // server said so.
  const stopped = (active: string) => active === 'inactive' || active === 'failed';
  const sambaStopped = $derived(usesSMB && data.status.samba.installed && stopped(data.status.samba.active));
  const nfsStopped = $derived(usesNFS && data.status.nfs.installed && stopped(data.status.nfs.active));

  async function reapply() {
    try {
      const res = await api<ChangeResult>('POST', 'apply', { revision: data.revision });
      toast('Wrote the files again');
      warn(res.warnings);
    } catch (err) {
      fail(err);
    }
    refresh();
  }
</script>

{#if usesSMB && !data.status.samba.installed}
  <div class="notice">
    <strong>Samba is not installed on this server.</strong>
    <span>SMB shares are saved but nobody can connect to them.</span>
  </div>
{:else if data.status.includeError}
  <div class="notice">
    <strong>Samba’s main config file could not be read.</strong>
    <span>So nobody can say whether Samba is reading these shares. {data.status.includeError}</span>
  </div>
{:else if usesSMB && !data.status.includePresent}
  <div class="notice">
    <strong>Samba is not reading these shares yet.</strong>
    <span>Its main config file needs one line that points at the file diskyard writes. Run “diskyard setup” on the server, or add this line yourself:</span>
    <code>{data.status.includeLine}</code>
  </div>
{/if}
{#if sambaStopped}
  <div class="notice">
    <strong>Samba is {data.status.samba.active === 'failed' ? 'failing to start' : 'not running'}.</strong>
    <span>SMB shares are saved but nobody can connect to them. Start it on the server:</span>
    <code>systemctl enable --now {data.status.samba.unit}</code>
  </div>
{/if}
{#if nfsStopped}
  <div class="notice">
    <strong>The NFS server is {data.status.nfs.active === 'failed' ? 'failing to start' : 'not running'}.</strong>
    <span>NFS exports are saved but no client can mount them. Start it on the server:</span>
    <code>systemctl enable --now {data.status.nfs.unit}</code>
  </div>
{/if}
{#if usesNFS && !data.status.nfs.installed}
  <div class="notice">
    <strong>The NFS server is not installed on this server.</strong>
    <span>NFS exports are saved but no client can mount them.</span>
  </div>
{/if}
{#if !data.status.inSync}
  <div class="notice">
    <strong>The files on the server differ from the saved shares.</strong>
    <span>Someone may have edited them by hand, or a save was interrupted. Writing them again replaces: {data.status.drift.join(', ')}</span>
    {#if canChange()}<div class="row"><button class="btn" type="button" onclick={reapply}>Write the files again</button></div>{/if}
  </div>
{/if}
