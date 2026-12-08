<script lang="ts">
  import { api } from '../lib/api';
  import { asApiError } from '../lib/api';
  import { canChange, fail, refresh, toast, ui, warn } from '../lib/store.svelte';
  import type { ChangeResult, View } from '../lib/types';

  let { data }: { data: View } = $props();

  const usesSMB = $derived(data.shares.some((s) => s.smb.enabled));
  const usesNFS = $derived(data.shares.some((s) => s.nfs.enabled));

  // "unknown" is not reported: we only say a service is stopped when the
  // server said so.
  const stopped = (active: string) => active === 'inactive' || active === 'failed';
  const sambaStopped = $derived(usesSMB && data.status.samba.installed && stopped(data.status.samba.active));
  const nfsStopped = $derived(usesNFS && data.status.nfs.installed && stopped(data.status.nfs.active));

  // Running now but not set to start with the server: fine until a reboot.
  const off = (enabled?: string) => enabled === 'disabled' || enabled === 'masked';
  const sambaNotAtBoot = $derived(usesSMB && data.status.samba.active === 'active' && off(data.status.samba.enabled));
  const nfsNotAtBoot = $derived(usesNFS && data.status.nfs.active === 'active' && off(data.status.nfs.enabled));
  const admin = $derived(canChange() && ui.session?.features?.serviceStart);
  const duplicates = $derived(data.status.duplicates ?? []);
  const exportsProblems = $derived(data.status.exportsProblems ?? []);
  const twice = $derived([...new Set(duplicates.map((d) => d.share))]);

  // After the hand-written lines are removed the services have to read their
  // files again; writing diskyard's files does that.
  let checking = $state(false);
  async function removed() {
    checking = true;
    try {
      const res = await api<ChangeResult>('POST', 'apply', { revision: data.revision });
      warn(res.warnings);
      await refresh();
      toast(ui.data?.status.duplicates?.length ? 'The old definitions are still there' : 'Each share is now defined once', !!ui.data?.status.duplicates?.length);
    } catch (err) {
      fail(err);
    }
    checking = false;
  }

  let starting = $state('');
  let startError = $state<Record<string, string>>({});
  async function startService(which: 'smb' | 'nfs', name: string) {
    starting = which;
    try {
      await api('POST', `services/${which}/start`);
      delete startError[which];
      toast(`Started ${name}`);
    } catch (err) {
      const e = asApiError(err);
      if (e.status === 401) fail(e);
      else startError[which] = e.message;
    }
    starting = '';
    refresh();
  }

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
    {#if admin && data.status.samba.canStart}
      <span>SMB shares are saved but nobody can connect to them. Starting it here also makes it start with the server.</span>
      {#if startError.smb}<span class="bad">{startError.smb}</span>{/if}
      <div class="row"><button class="btn" type="button" disabled={starting === 'smb'} onclick={() => startService('smb', 'Samba')}>Start Samba</button></div>
    {:else}
      <span>SMB shares are saved but nobody can connect to them. Start it on the server:</span>
      <code>systemctl enable --now {data.status.samba.unit}</code>
    {/if}
  </div>
{:else if sambaNotAtBoot}
  <div class="notice">
    <strong>Samba will not start again after a restart.</strong>
    <span>It is running now, but it is not set to start with the server. {data.status.samba.enabled === 'masked' ? 'It has been masked, so someone turned it off on purpose.' : 'Turn that on:'}</span>
    {#if data.status.samba.enabled !== 'masked'}<code>systemctl enable {data.status.samba.unit}</code>{/if}
  </div>
{/if}
{#if nfsStopped}
  <div class="notice">
    <strong>The NFS server is {data.status.nfs.active === 'failed' ? 'failing to start' : 'not running'}.</strong>
    {#if admin && data.status.nfs.canStart}
      <span>NFS exports are saved but no client can mount them. Starting it here also makes it start with the server.</span>
      {#if startError.nfs}<span class="bad">{startError.nfs}</span>{/if}
      <div class="row"><button class="btn" type="button" disabled={starting === 'nfs'} onclick={() => startService('nfs', 'the NFS server')}>Start the NFS server</button></div>
    {:else}
      <span>NFS exports are saved but no client can mount them. Start it on the server:</span>
      <code>systemctl enable --now {data.status.nfs.unit}</code>
    {/if}
  </div>
{:else if nfsNotAtBoot}
  <div class="notice">
    <strong>The NFS server will not start again after a restart.</strong>
    <span>It is running now, but it is not set to start with the server. {data.status.nfs.enabled === 'masked' ? 'It has been masked, so someone turned it off on purpose.' : 'Turn that on:'}</span>
    {#if data.status.nfs.enabled !== 'masked'}<code>systemctl enable {data.status.nfs.unit}</code>{/if}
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
{#if duplicates.length}
  <div class="notice">
    <strong>{twice.length === 1 ? `Share ${twice[0]} is defined twice.` : `${twice.length} shares are defined twice.`}</strong>
    <span>A file someone wrote by hand still defines {twice.length === 1 ? 'it' : 'them'}, next to the file diskyard writes, and settings from both can end up in force. diskyard never edits a hand-written file. Remove these on the server:</span>
    <ul class="todo">
      {#each duplicates as d (d.protocol + d.share + d.file)}
        <li><span class="path">{d.what}</span>: {d.lines.includes('-') ? 'lines' : 'line'} {d.lines} of {d.file}</li>
      {/each}
    </ul>
    {#if canChange()}<div class="row"><button class="btn" type="button" disabled={checking} onclick={removed}>I have removed them</button></div>{/if}
  </div>
{/if}
{#if exportsProblems.length}
  <div class="notice">
    <strong>{exportsProblems.length === 1 ? 'The NFS server refuses one hand-written export.' : `The NFS server refuses ${exportsProblems.length} hand-written exports.`}</strong>
    <span>These are in files someone wrote by hand, not in the file diskyard writes, so the shares here still save and work. diskyard never edits a hand-written file. Fix or remove them on the server:</span>
    <ul class="todo">
      {#each exportsProblems as p (p.file + p.line + p.problem)}
        <li>{#if p.file}<span class="path">{p.file}</span>{p.line ? `, line ${p.line}` : ''}: {/if}{p.message || p.problem}</li>
      {/each}
    </ul>
  </div>
{/if}
