<script lang="ts">
  import { api, apiErr, requestError } from '../lib/client';
  import {
    buildChangeOwnPasswordPayload,
    canChangeOwnPassword,
    type SessionInfo,
  } from '../lib/accounts';
  import { clearDirty, setDirty } from '../lib/dirty.svelte';
  import { toast } from '../lib/ui.svelte';

  let {
    session = null,
    onPasswordChanged,
  }: {
    session?: SessionInfo | null;
    onPasswordChanged?: () => void | Promise<void>;
  } = $props();

  let currentPassword = $state('');
  let newPassword = $state('');
  let confirmPassword = $state('');
  let saving = $state(false);
  let open = $state(false);
  let err = $state('');

  let passwordEligible = $derived(canChangeOwnPassword(session));

  $effect(() => {
    setDirty(
      'own-password',
      currentPassword.length > 0 || newPassword.length > 0 || confirmPassword.length > 0,
      'your password',
    );
    return () => clearDirty('own-password');
  });

  async function submit(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    const built = buildChangeOwnPasswordPayload({
      currentPassword,
      password: newPassword,
      confirmPassword,
    });
    if (!built.ok) {
      err = built.error;
      return;
    }
    saving = true;
    const res = await api.PUT('/api/v1/me/password', { body: built.body }).catch(requestError);
    saving = false;
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
      return;
    }
    currentPassword = '';
    newPassword = '';
    confirmPassword = '';
    open = false;
    toast.ok('Password saved. Your other devices and approved assistants were signed out.');
    await onPasswordChanged?.();
  }

  function close() {
    currentPassword = '';
    newPassword = '';
    confirmPassword = '';
    err = '';
    open = false;
  }
</script>

<section class="card stack" aria-labelledby="own-password">
  <div class="card-top">
    <h2 id="own-password">Your password</h2>
    {#if passwordEligible && !open}
      <button class="btn primary" type="button" onclick={() => (open = true)}>Change password</button>
    {/if}
  </div>

  {#if !passwordEligible}
    <p class="muted small flat">Set in {session?.oidcName || 'single sign-on'}.</p>
  {:else}
    {#if open}
      <form class="stack" onsubmit={submit}>
        {#if err}<div class="notice bad flat">{err}</div>{/if}
        <div class="grid-3">
          <label class="field">
            Current password
            <input type="password" bind:value={currentPassword} minlength="1" maxlength="256" autocomplete="current-password" required disabled={saving} />
          </label>
          <label class="field">
            New password
            <input type="password" bind:value={newPassword} minlength="8" maxlength="256" autocomplete="new-password" required disabled={saving} />
          </label>
          <label class="field">
            Confirm new password
            <input type="password" bind:value={confirmPassword} minlength="8" maxlength="256" autocomplete="new-password" required disabled={saving} />
          </label>
        </div>
        <p class="small flat">Signs out your other devices and the assistants you approved.</p>
        <div class="card-acts">
          <button class="btn primary" type="submit" disabled={saving}>{saving ? 'Saving…' : 'Save password'}</button>
          <button class="btn" type="button" onclick={close} disabled={saving}>Cancel</button>
        </div>
      </form>
    {/if}
  {/if}
</section>

<style>
  h2 { margin: 0; }
  .flat { margin: 0; }
  .grid-3 { display: grid; gap: 12px; grid-template-columns: repeat(auto-fit, minmax(min(100%, 220px), 1fr)); }
</style>
