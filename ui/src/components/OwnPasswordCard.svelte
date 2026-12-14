<script lang="ts">
  import { api, apiErr } from '../lib/client';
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
  let msg = $state('');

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
    msg = '';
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
    const res = await api.PUT('/api/v1/me/password', { body: built.body });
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
    msg = 'Your password was updated. Your other devices and approved assistants were signed out.';
    toast.ok('Password updated.');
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
    <div>
      <h2 id="own-password">Your password</h2>
      {#if session?.actor}<p class="lede">Signed in as <strong>{session.actor}</strong></p>{/if}
    </div>
    {#if session?.role}<span class="badge">{session.role === 'admin' ? 'Admin' : session.role === 'viewer' ? 'Viewer' : session.role}</span>{/if}
  </div>

  {#if !passwordEligible}
    <p class="muted small flat">You signed in with {session?.oidcName || 'single sign-on'}. Change your password there.</p>
  {:else}
    {#if msg}<div class="notice ok flat">{msg}</div>{/if}
    {#if !open}
      <div class="card-acts">
        <button class="btn primary" type="button" onclick={() => { open = true; msg = ''; }}>Change password</button>
      </div>
    {:else}
      <form class="stack" onsubmit={submit}>
        {#if err}<div class="notice bad flat">{err}</div>{/if}
        <div class="grid-3">
          <label class="field">
            Current password
            <input type="password" bind:value={currentPassword} minlength="1" maxlength="256" autocomplete="current-password" required disabled={saving} />
          </label>
          <label class="field">
            <span>New password <span class="muted small">8 or more characters</span></span>
            <input type="password" bind:value={newPassword} minlength="8" maxlength="256" autocomplete="new-password" required disabled={saving} />
          </label>
          <label class="field">
            Confirm new password
            <input type="password" bind:value={confirmPassword} minlength="8" maxlength="256" autocomplete="new-password" required disabled={saving} />
          </label>
        </div>
        <p class="muted small flat">Your other devices and the assistants you approved will be signed out.</p>
        <div class="card-acts">
          <button class="btn primary" type="submit" disabled={saving}>{saving ? 'Saving…' : 'Save password'}</button>
          <button class="btn" type="button" onclick={close} disabled={saving}>Cancel</button>
        </div>
      </form>
    {/if}
  {/if}
</section>

<style>
  h2 { margin: 0; font-size: 16px; }
  .flat { margin: 0; }
  .grid-3 { display: grid; gap: 12px; grid-template-columns: repeat(auto-fit, minmax(min(100%, 220px), 1fr)); }
</style>
