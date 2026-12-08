<script lang="ts">
  import { app } from '../lib/store.svelte';
  import Modal from './Modal.svelte';

  // Safari on an iPhone or iPad has no install prompt to call; the person adds
  // the page to the Home Screen from the Share menu, so we say how.
  const ios = /iPhone|iPad|iPod/.test(navigator.userAgent) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
  let how = $state(false);

  async function install() {
    const offer = app.offer;
    if (!offer) return;
    await offer.prompt();
    const { outcome } = await offer.userChoice;
    if (outcome === 'accepted') app.offer = null;
  }
</script>

{#if !app.installed}
  {#if app.offer}
    <button class="btn quiet" type="button" onclick={install}>Install app</button>
  {:else if ios}
    <button class="btn quiet" type="button" onclick={() => (how = true)}>Install app</button>
  {/if}
{/if}

{#if how}
  <Modal kind="confirm" label="Install diskyard" onclose={() => (how = false)}>
    <h2>Install diskyard</h2>
    <p>In Safari, tap Share, then “Add to Home Screen”. diskyard then opens like any other app, and its icon shows how many alerts there are.</p>
    <div class="foot"><button class="btn primary" type="button" onclick={() => (how = false)}>Done</button></div>
  </Modal>
{/if}
