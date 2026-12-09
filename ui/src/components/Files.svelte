<script lang="ts">
  import type { ServiceStatus, View } from '../lib/types';
  import FilePane from './FilePane.svelte';
  import FolderBrowser from './FolderBrowser.svelte';

  let { data }: { data: View } = $props();
  const status = $derived(data.status);

  function service(label: string, s: ServiceStatus): { cls: string; text: string } {
    if (!s.installed) return { cls: 'na', text: `${label} is not installed` };
    if (s.active === 'active') return { cls: '', text: `${label} is running` };
    if (s.active === 'unknown') return { cls: 'na', text: `${label} is installed; whether it is running could not be checked` };
    return { cls: 'bad', text: `${label} is installed but not running (${s.active})` };
  }
</script>

<div class="heading">
  <div>
    <h1>Files</h1>
    <p>The two files diskyard writes, as they should be right now, and who may open each folder.</p>
  </div>
</div>

<ul class="checks">
  {#each [service('Samba', status.samba), service('The NFS server', status.nfs)] as c}
    <li class={c.cls}>{c.text}</li>
  {/each}
  <li class={status.includePresent && !status.includeError ? '' : 'bad'}>
    {#if status.includeError}
      Samba’s main config could not be read
    {:else if status.includePresent}
      Samba’s main config includes the diskyard file
    {:else}
      Samba’s main config does not include the diskyard file
    {/if}
  </li>
  <li class={status.inSync ? '' : 'bad'}>
    {status.inSync ? 'Both files on the server match the saved shares' : 'Files on the server differ from the saved shares'}
  </li>
</ul>

<FilePane kind="smb" label="Samba" path={data.rendered.samba.path} content={data.rendered.samba.content} />
<FilePane kind="nfs" label="NFS" path={data.rendered.nfs.path} content={data.rendered.nfs.content} />

<div class="heading folders-heading">
  <div>
    <h2>Folders</h2>
    <p>Who may open each folder inside the share roots: its owner, its group, everyone else and anyone on its access list.</p>
  </div>
</div>
<FolderBrowser roots={data.shareRoots} />
