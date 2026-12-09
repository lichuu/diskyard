<script lang="ts">
  // What someone sees who may only manage their own share account: no
  // sections, nothing of the server, just the account.
  import ShareAccount from './ShareAccount.svelte';
  import ThemeSwitch from './ThemeSwitch.svelte';

  let { onsignout }: { onsignout: () => void } = $props();
</script>

<div class="member">
  <header>
    <div class="wordmark"><svg class="mark" viewBox="0 0 32 32" aria-hidden="true"><rect class="tile" width="32" height="32" rx="7.5"/><circle class="ring" cx="14.2" cy="19" r="6.3" fill="none" stroke-width="3.7"/><path class="ring" d="M20.5 7.2V25.3" stroke-width="3.7" stroke-linecap="round" fill="none"/><circle class="hub" cx="14.2" cy="19" r="2.29"/></svg>diskyard</div>
    <div class="status">
      <ThemeSwitch />
      <button class="btn quiet" type="button" onclick={onsignout}>Sign out</button>
    </div>
  </header>
  <main>
    <div class="heading">
      <div>
        <h1>Your share account</h1>
        <p>The name and password you use to open shared folders on this server.</p>
      </div>
    </div>
    <ShareAccount />
  </main>
</div>
