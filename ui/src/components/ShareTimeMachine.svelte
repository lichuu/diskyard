<script lang="ts">
  // Whether Macs may back up to this share with Time Machine (a beta), how
  // much they may use, and whether this server tells Macs the share is there.
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import type { SMB, TimeMachineStatus } from '../lib/types';

  // saved is the share's name when it is already saved as a Time Machine share:
  // only then can the server say whether Macs are being told about it.
  let { smb, saved }: { smb: SMB; saved: string } = $props();

  let status = $state<TimeMachineStatus | null>(null);
  let statusError = $state('');
  const asked = untrack(() => saved);
  if (asked) {
    api<TimeMachineStatus>('GET', `smb/timemachine?share=${encodeURIComponent(asked)}`)
      .then((s) => (status = s))
      .catch((err) => (statusError = `Couldn’t check whether Macs can find it: ${asApiError(err).message}`));
  }

  // What is typed stays as typed; the share gets a whole number, or -1 so the
  // server's check says what a limit must be.
  let gb = $state(untrack(() => (smb.timeMachineMaxGB ? String(smb.timeMachineMaxGB) : '')));
  function set(on: boolean) {
    smb.timeMachine = on;
    if (!on) {
      smb.timeMachineMaxGB = 0;
      gb = '';
    }
  }
  function setGB(v: string) {
    gb = v;
    const n = Number(v.trim());
    smb.timeMachineMaxGB = v.trim() === '' ? 0 : Number.isInteger(n) ? n : -1;
  }
</script>

<label class="check tall">
  <input type="checkbox" aria-label="Let Macs back up here with Time Machine" checked={!!smb.timeMachine} onchange={(e) => set(e.currentTarget.checked)} />
  <span>Let Macs back up here with Time Machine <span class="tag">Beta</span>
    <small>Each Mac signs in as a user with read and write access.</small></span>
</label>
{#if smb.timeMachine}
  <div class="group timemachine">
    <p class="hint">Not yet tested with a real Mac.</p>
    <label class="field">
      <span>Size limit</span>
      <span class="unit"><input type="text" inputmode="numeric" aria-label="Time Machine size limit in GB" placeholder="no limit"
        value={gb} oninput={(e) => setGB(e.currentTarget.value)} autocomplete="off" /><span>GB</span></span>
      <span class="hint">Oldest backups are deleted to stay under it. A smaller folder limit wins.</span>
    </label>
    {#if status}
      <p class={status.state === 'advertised' ? 'hint' : 'verdict caution'} role="status">{status.message}</p>
      <!-- The message already names every problem. -->
      {#if status.state !== 'advertised'}<p class="hint">{status.byHand}</p>{/if}
    {:else if statusError}
      <p class="hint">{statusError}</p>
    {:else if !saved}
      <p class="hint">Restart Samba after saving so Macs can find the share.</p>
    {/if}
  </div>
{/if}
