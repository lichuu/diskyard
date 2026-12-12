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
    msg = 'Your password was updated. Other sessions and connected assistants have been signed out.';
    toast.ok('Password updated.');
    await onPasswordChanged?.();
  }
</script>

<div class="card stack">
  <div class="between">
    <div>
      <h2 style="margin: 0 0 2px;">My Password</h2>
      <p class="muted" style="margin: 0; font-size: 12.5px;">
        {#if session?.actor}
          Signed in as <strong>{session.actor}</strong>
          {#if session.role}
            <span class="badge" style="margin-left: 4px;">{session.role}</span>
          {/if}
        {:else}
          Manage your sign-in password.
        {/if}
      </p>
    </div>
    {#if session?.authMethod}
      <span class="badge">{session.authMethod === 'password' ? 'Local password' : session.authMethod}</span>
    {/if}
  </div>

  {#if !passwordEligible}
    <div class="notice" style="margin: 0; font-size: 12.5px;">
      This session signed in via {session?.oidcName || 'single sign-on'}, so there is no local password to change here.
      Manage your password in your identity provider.
    </div>
  {:else}
    {#if err}<div class="notice bad" style="margin: 0;">{err}</div>{/if}
    {#if msg}<div class="notice ok" style="margin: 0;">{msg}</div>{/if}

    <form class="stack" style="gap: 12px;" onsubmit={submit}>
      <div class="grid-2">
        <label class="field">
          Current Password
          <input
            type="password"
            bind:value={currentPassword}
            minlength="1"
            maxlength="256"
            autocomplete="current-password"
            required
            disabled={saving}
          />
        </label>
        <div class="field" style="justify-content: center;">
          <span class="muted" style="font-size: 12px;">
            Changing your password keeps this browser signed in, signs out your other sessions, and disconnects assistants you approved.
          </span>
        </div>
        <label class="field">
          New Password (8+ characters)
          <input
            type="password"
            bind:value={newPassword}
            minlength="8"
            maxlength="256"
            autocomplete="new-password"
            required
            disabled={saving}
          />
        </label>
        <label class="field">
          Confirm New Password
          <input
            type="password"
            bind:value={confirmPassword}
            minlength="8"
            maxlength="256"
            autocomplete="new-password"
            required
            disabled={saving}
          />
        </label>
      </div>
      <div>
        <button class="btn primary" type="submit" disabled={saving}>
          {saving ? 'Updating Password…' : 'Change My Password'}
        </button>
      </div>
    </form>
  {/if}
</div>
