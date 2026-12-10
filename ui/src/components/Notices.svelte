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
      toast(ui.data?.status.duplicates?.length ? 'Still defined twice' : 'Duplicates removed', !!ui.data?.status.duplicates?.length);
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
      toast('Files rewritten');
      warn(res.warnings);
    } catch (err) {
      fail(err);
    }
    refresh();
  }
</script>

{#if usesSMB && !data.status.samba.installed}
  <div class="notice">
    <strong>Samba isn’t installed.</strong>
    <span>SMB shares won’t work until it is.</span>
  </div>
{:else if data.status.includeError}
  <div class="notice">
    <strong>Couldn’t read Samba’s config file.</strong>
    <span>{data.status.includeError}</span>
  </div>
{:else if usesSMB && !data.status.includePresent}
  <div class="notice">
    <strong>Samba isn’t loading these shares.</strong>
    <span>Run “diskyard setup” on the server, or add this line to smb.conf:</span>
    <code>{data.status.includeLine}</code>
  </div>
{/if}
{#if sambaStopped}
  <div class="notice">
    <strong>Samba {data.status.samba.active === 'failed' ? 'is failing to start' : 'isn’t running'}.</strong>
    {#if admin && data.status.samba.canStart}
      <span>Starting it here also enables it at boot.</span>
      {#if startError.smb}<span class="bad">{startError.smb}</span>{/if}
      <div class="row"><button class="btn" type="button" disabled={starting === 'smb'} onclick={() => startService('smb', 'Samba')}>Start Samba</button></div>
    {:else}
      <span>Start it on the server:</span>
      <code>systemctl enable --now {data.status.samba.unit}</code>
    {/if}
  </div>
{:else if sambaNotAtBoot}
  <div class="notice">
    <strong>Samba won’t start after a reboot.</strong>
    <span>{data.status.samba.enabled === 'masked' ? 'The service is masked.' : 'Enable it:'}</span>
    {#if data.status.samba.enabled !== 'masked'}<code>systemctl enable {data.status.samba.unit}</code>{/if}
  </div>
{/if}
{#if nfsStopped}
  <div class="notice">
    <strong>The NFS server {data.status.nfs.active === 'failed' ? 'is failing to start' : 'isn’t running'}.</strong>
    {#if admin && data.status.nfs.canStart}
      <span>Starting it here also enables it at boot.</span>
      {#if startError.nfs}<span class="bad">{startError.nfs}</span>{/if}
      <div class="row"><button class="btn" type="button" disabled={starting === 'nfs'} onclick={() => startService('nfs', 'the NFS server')}>Start the NFS server</button></div>
    {:else}
      <span>Start it on the server:</span>
      <code>systemctl enable --now {data.status.nfs.unit}</code>
    {/if}
  </div>
{:else if nfsNotAtBoot}
  <div class="notice">
    <strong>The NFS server won’t start after a reboot.</strong>
    <span>{data.status.nfs.enabled === 'masked' ? 'The service is masked.' : 'Enable it:'}</span>
    {#if data.status.nfs.enabled !== 'masked'}<code>systemctl enable {data.status.nfs.unit}</code>{/if}
  </div>
{/if}
{#if usesNFS && !data.status.nfs.installed}
  <div class="notice">
    <strong>The NFS server isn’t installed.</strong>
    <span>NFS exports won’t work until it is.</span>
  </div>
{/if}
{#if !data.status.inSync}
  <div class="notice">
    <strong>Files on the server don’t match the saved shares.</strong>
    <span>Rewriting replaces {data.status.drift.join(', ')}.</span>
    {#if canChange()}<div class="row"><button class="btn" type="button" onclick={reapply}>Rewrite files</button></div>{/if}
  </div>
{/if}
{#if duplicates.length}
  <div class="notice">
    <strong>{twice.length === 1 ? `Share ${twice[0]} is defined twice.` : `${twice.length} shares are defined twice.`}</strong>
    <span>Remove these hand-written lines on the server:</span>
    <ul class="todo">
      {#each duplicates as d (d.protocol + d.share + d.file)}
        <li><span class="path">{d.what}</span>: {d.lines.includes('-') ? 'lines' : 'line'} {d.lines} of {d.file}</li>
      {/each}
    </ul>
    {#if canChange()}<div class="row"><button class="btn" type="button" disabled={checking} onclick={removed}>Check again</button></div>{/if}
  </div>
{/if}
{#if exportsProblems.length}
  <div class="notice">
    <strong>{exportsProblems.length === 1 ? 'The NFS server rejects one hand-written export.' : `The NFS server rejects ${exportsProblems.length} hand-written exports.`}</strong>
    <span>Shares set up here still work. Fix or remove these on the server:</span>
    <ul class="todo">
      {#each exportsProblems as p (p.file + p.line + p.problem)}
        <li>{#if p.file}<span class="path">{p.file}</span>{p.line ? `, line ${p.line}` : ''}: {/if}{p.message || p.problem}</li>
      {/each}
    </ul>
  </div>
{/if}
