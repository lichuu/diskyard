<script lang="ts">
  import type { ServiceStatus, View } from '../lib/types';
  import FilePane from './FilePane.svelte';
  import FolderBrowser from './FolderBrowser.svelte';

  let { data }: { data: View } = $props();
  const status = $derived(data.status);

  function service(label: string, s: ServiceStatus): { cls: string; text: string } {
    if (!s.installed) return { cls: 'na', text: `${label} isn’t installed` };
    if (s.active === 'active') return { cls: '', text: `${label} is running` };
    if (s.active === 'unknown') return { cls: 'na', text: `${label} is installed, status unknown` };
    return { cls: 'bad', text: `${label} isn’t running (${s.active})` };
  }
</script>

<div class="heading">
  <div>
    <h1>Files</h1>
    <p>The config files diskyard generates, and folder permissions.</p>
  </div>
</div>

<ul class="checks">
  {#each [service('Samba', status.samba), service('The NFS server', status.nfs)] as c}
    <li class={c.cls}>{c.text}</li>
  {/each}
  <li class={status.includePresent && !status.includeError ? '' : 'bad'}>
    {#if status.includeError}
      Couldn’t read Samba’s config file
    {:else if status.includePresent}
      Samba’s config includes the diskyard file
    {:else}
      Samba’s config doesn’t include the diskyard file
    {/if}
  </li>
  <li class={status.inSync ? '' : 'bad'}>
    {status.inSync ? 'Both files match the saved shares' : 'Files differ from the saved shares'}
  </li>
</ul>

<FilePane kind="smb" label="Samba" path={data.rendered.samba.path} content={data.rendered.samba.content} />
<FilePane kind="nfs" label="NFS" path={data.rendered.nfs.path} content={data.rendered.nfs.content} />

<div class="heading folders-heading">
  <div>
    <h2>Folders</h2>
    <p>Who can open each folder inside the share roots.</p>
  </div>
</div>
<FolderBrowser roots={data.shareRoots} />
