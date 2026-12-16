<script lang="ts">
  import { scanSSHHostKey, trustSSHHostKey, type SSHHostKeyEntry } from '../lib/recovery';
  import { sshHostError } from '../lib/helpers';
  import { confirmAction, toast } from '../lib/ui.svelte';

  /** Scan an SSH server's host keys and trust them together: which of them a
   *  client asks for is up to the client. */
  let { host, port }: { host: string; port: number } = $props();

  let target = $derived(`${host.trim()}:${port}`);
  let scanned = $state('');
  let keys = $state<SSHHostKeyEntry[]>([]);
  let error = $state('');
  let busy = $state(false);
  let current = $derived(scanned === target);

  async function scan() {
    const at = target;
    keys = [];
    error = sshHostError(host);
    scanned = at;
    if (error) return;
    busy = true;
    const res = await scanSSHHostKey(host.trim(), port);
    busy = false;
    if (res.error || !res.data) error = res.error ?? 'Host key scan failed.';
    else keys = res.data.keys ?? [];
  }

  async function trust() {
    const at = target;
    const ok = await confirmAction({
      title: `Trust the host keys of ${at}?`,
      message: 'Only continue if they match the fingerprints shown on the server itself (ssh-keygen -lf /etc/ssh/ssh_host_*_key.pub).',
      confirmLabel: 'Trust',
    });
    if (!ok || at !== target) return;
    busy = true;
    for (const key of keys.filter((k) => !k.trusted)) {
      const res = await trustSSHHostKey(host.trim(), port, key.line, key.fingerprint);
      if (res.error) {
        toast.err(res.error);
        break;
      }
      keys = keys.map((k) => (k.fingerprint === key.fingerprint ? { ...k, trusted: true } : k));
    }
    busy = false;
  }
</script>

<div class="stack">
  <div class="row">
    <button type="button" class="btn sm" onclick={scan} disabled={busy || !host.trim()}>Scan host key</button>
    {#if current && keys.some((k) => !k.trusted)}
      <button type="button" class="btn sm primary" onclick={trust} disabled={busy}>Trust</button>
    {/if}
  </div>
  {#if current && error}
    <div class="notice bad">{error}</div>
  {:else if current}
    {#each keys as key (key.keyType + key.fingerprint)}
      <div class="between key">
        <div>
          <code>{key.keyType}</code>
          <div class="fp">{key.fingerprint}</div>
        </div>
        {#if key.trusted}<span class="badge state on">Trusted</span>{/if}
      </div>
    {/each}
  {/if}
</div>

<style>
  .stack { gap: 10px; }
  .notice { margin: 0; }
  .key { padding: 6px 0; border-top: 1px solid var(--border); }
  .fp { font-family: var(--mono); font-size: 12px; word-break: break-all; }
</style>
