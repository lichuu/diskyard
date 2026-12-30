<script lang="ts">
  // Everyone who can use the console, in one list: single sign-on users and
  // local password accounts. Single sign-on users are signed out or blocked
  // here; their roles come from the provider's groups. Local accounts get a
  // password, a role and can be deleted, keeping the last-admin rule.
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import { api, apiErr, requestError } from '../lib/client';
  import {
    buildCreateAccountPayload,
    buildResetAccountPasswordPayload,
    buildUpdateAccountRolePayload,
    formatShortTimestamp,
    isLastProtectedAdmin,
    type Account,
    type AccountRole,
    type SessionInfo,
  } from '../lib/accounts';
  import {
    agoWords,
    buildPeople,
    appsWords,
    browsersWords,
    lastSeenWords,
    lowerFirst,
    personMenu,
    roleLabel,
    signInWith,
    ssoConfirm,
    type Person,
    type PersonAction,
    type SSOUser,
  } from '../lib/people';
  import { clearDirty, confirmDiscard, setDirty } from '../lib/dirty.svelte';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import StorageMenu from './StorageMenu.svelte';

  let {
    accounts = [],
    ssoUsers = [],
    session = null,
    hasSSOAdminRule = false,
    loading = false,
    onChanged,
  }: {
    accounts?: Account[];
    ssoUsers?: SSOUser[];
    session?: SessionInfo | null;
    hasSSOAdminRule?: boolean;
    loading?: boolean;
    onChanged?: () => void | Promise<void>;
  } = $props();

  const people = $derived(buildPeople(accounts, ssoUsers, session));
  const provider = $derived(session?.oidcName);
  const passwordsOff = $derived(Boolean(session?.passwordDisabled));

  // Create account form
  let newName = $state('');
  let newRole = $state<AccountRole>('viewer');
  let newPassword = $state('');
  let newPasswordConfirm = $state('');
  let creating = $state(false);
  let createErr = $state('');
  let createOpen = $state(false);

  // Per-account reset password state
  let resetTarget = $state<string | null>(null);
  let resetPassword = $state('');
  let resetPasswordConfirm = $state('');
  let resetErr = $state('');
  let busy = $state<string | null>(null);
  let openRows = $state<Record<string, boolean>>({});

  async function openReset(name: string) {
    if (resetTarget && resetTarget !== name && !(await confirmDiscard(['account-reset-password']))) return;
    resetTarget = name;
    resetPassword = '';
    resetPasswordConfirm = '';
    resetErr = '';
    openRows = { ...openRows, [`local:${name}`]: true };
  }

  async function closeReset(force = false) {
    if (!force && !(await confirmDiscard(['account-reset-password']))) return;
    resetTarget = null;
    resetPassword = '';
    resetPasswordConfirm = '';
    resetErr = '';
  }

  $effect(() => {
    setDirty(
      'account-create',
      newName.trim().length > 0 || newPassword.length > 0 || newPasswordConfirm.length > 0,
      'the new local account',
    );
    setDirty(
      'account-reset-password',
      Boolean(resetTarget) && (resetPassword.length > 0 || resetPasswordConfirm.length > 0),
      'the account password reset',
    );
    return () => {
      clearDirty('account-create');
      clearDirty('account-reset-password');
    };
  });

  // An opened row holds only what the line does not: a local account has
  // more only once it was changed, or while its password is being set.
  function hasDetail(p: Person): boolean {
    if (p.sso) return true;
    if (!p.account) return false;
    return changed(p.account) || resetTarget === p.name;
  }

  function changed(a: Account): boolean {
    return Boolean(a.updatedAt && a.updatedAt !== a.createdAt);
  }

  async function toggleRow(p: Person) {
    if (openRows[p.key]) {
      if (p.kind === 'local' && resetTarget === p.name) {
        if (!(await confirmDiscard(['account-reset-password']))) return;
        void closeReset(true);
      }
      openRows = { ...openRows, [p.key]: false };
    } else {
      openRows = { ...openRows, [p.key]: true };
    }
  }

  function lineClick(e: MouseEvent, p: Person) {
    if (!hasDetail(p)) return;
    const target = e.target as Element | null;
    if (target?.closest('button, a, input, select, textarea, label, summary, [role="menuitem"]')) return;
    if (window.getSelection()?.toString()) return;
    void toggleRow(p);
  }

  async function createAccount(e: SubmitEvent) {
    e.preventDefault();
    createErr = '';
    const built = buildCreateAccountPayload({
      name: newName,
      role: newRole,
      password: newPassword,
      confirmPassword: newPasswordConfirm,
    });
    if (!built.ok) {
      createErr = built.error;
      return;
    }
    creating = true;
    const res = await api.POST('/api/v1/accounts', { body: built.body }).catch(requestError);
    creating = false;
    if (res.error) {
      createErr = apiErr(res.error);
      toast.err(createErr);
      return;
    }
    const createdName = res.data?.name ?? built.body.name;
    newName = '';
    newRole = 'viewer';
    newPassword = '';
    newPasswordConfirm = '';
    createOpen = false;
    toast.ok(`Account "${createdName}" created.`);
    await onChanged?.();
  }

  async function toggleRole(account: Account, self: boolean) {
    const nextRole: AccountRole = account.role === 'admin' ? 'viewer' : 'admin';
    const built = buildUpdateAccountRolePayload(nextRole);
    if (!built.ok) {
      toast.err(built.error);
      return;
    }
    const message =
      nextRole === 'viewer'
        ? self
          ? 'You can only look from now on, until another admin changes you back.'
          : `"${account.name}" can only look from now on.`
        : `"${account.name}" can change everything from now on.`;
    const ok = await confirmAction({
      title: `Change "${account.name}" to ${nextRole}?`,
      message,
      confirmLabel: nextRole === 'viewer' ? 'Make viewer' : 'Make admin',
      danger: nextRole === 'viewer' && self,
    });
    if (!ok) return;

    busy = `local:${account.name}`;
    const res = await api.PUT('/api/v1/accounts/{name}', {
      params: { path: { name: account.name } },
      body: built.body,
    }).catch(requestError);
    busy = null;
    if (res.error) {
      toast.err(apiErr(res.error));
      return;
    }
    toast.ok(`Updated "${account.name}" role to ${nextRole}.`);
    await onChanged?.();
  }

  async function submitResetPassword(e: SubmitEvent, account: Account, self: boolean) {
    e.preventDefault();
    resetErr = '';
    const built = buildResetAccountPasswordPayload({
      password: resetPassword,
      confirmPassword: resetPasswordConfirm,
    });
    if (!built.ok) {
      resetErr = built.error;
      return;
    }
    const ok = await confirmAction({
      title: `Set a new password for "${account.name}"?`,
      message: self
        ? 'Your other devices and the assistants you approved are signed out. This browser stays signed in.'
        : `"${account.name}" is signed out everywhere, and the assistants it approved are disconnected.`,
      confirmLabel: 'Set password',
    });
    if (!ok) return;

    busy = `local:${account.name}`;
    const res = await api.PUT('/api/v1/accounts/{name}/password', {
      params: { path: { name: account.name } },
      body: built.body,
    }).catch(requestError);
    busy = null;
    if (res.error) {
      if (resetTarget === account.name) resetErr = apiErr(res.error);
      toast.err(apiErr(res.error));
      return;
    }
    if (resetTarget === account.name) void closeReset(true);
    toast.ok(`New password set for "${account.name}".`);
    await onChanged?.();
  }

  async function deleteAccount(account: Account, self: boolean) {
    const ok = await confirmAction({
      title: `Delete the account "${account.name}"?`,
      message: self
        ? 'You are signed out at once, and the assistants you approved are disconnected.'
        : `"${account.name}" is signed out everywhere, and the assistants it approved are disconnected.`,
      confirmLabel: 'Delete account',
      danger: true,
    });
    if (!ok) return;

    busy = `local:${account.name}`;
    const res = await api.DELETE('/api/v1/accounts/{name}', {
      params: { path: { name: account.name } },
    }).catch(requestError);
    busy = null;
    if (res.error) {
      toast.err(apiErr(res.error));
      return;
    }
    if (resetTarget === account.name) void closeReset(true);
    toast.ok(`Deleted "${account.name}".`);
    await onChanged?.();
  }

  async function ssoAction(p: Person, action: 'sign-out' | 'block' | 'unblock') {
    if (!p.sso) return;
    const ok = await confirmAction(ssoConfirm(action, p, provider));
    if (!ok) return;
    busy = p.key;
    const opts = { params: { path: { id: p.sso.id } } };
    const res =
      action === 'block'
        ? await api.POST('/api/v1/sso-users/{id}/block', opts).catch(requestError)
        : action === 'unblock'
          ? await api.POST('/api/v1/sso-users/{id}/unblock', opts).catch(requestError)
          : await api.POST('/api/v1/sso-users/{id}/sign-out', opts).catch(requestError);
    busy = null;
    if (res.error) {
      toast.err(apiErr(res.error));
      return;
    }
    toast.ok(
      action === 'block'
        ? `Blocked ${p.name}.`
        : action === 'unblock'
          ? `Unblocked ${p.name}.`
          : p.self
            ? 'Signed out your other browsers.'
            : `Signed out ${p.name} everywhere.`,
    );
    await onChanged?.();
  }

  function onPick(p: Person, id: PersonAction) {
    // The menu closes and hands focus back first, so the dialog keeps it.
    setTimeout(() => {
      if (id === 'sign-out' || id === 'block' || id === 'unblock') void ssoAction(p, id);
      else if (p.account && id === 'set-password') void openReset(p.name);
      else if (p.account && id === 'role') void toggleRole(p.account, p.self);
      else if (p.account && id === 'delete') void deleteAccount(p.account, p.self);
    }, 0);
  }

  async function closeCreate() {
    if (!(await confirmDiscard(['account-create']))) return;
    newName = '';
    newRole = 'viewer';
    newPassword = '';
    newPasswordConfirm = '';
    createErr = '';
    createOpen = false;
  }

  function when(iso: string | undefined): string {
    const words = agoWords(iso);
    return words ? `${words}, ${formatShortTimestamp(iso)}` : formatShortTimestamp(iso);
  }
</script>

<section class="stack" aria-labelledby="people-h">
  <div class="page-head">
    <h2 id="people-h">People</h2>
    <!-- Local accounts cannot sign in while password sign-in is off, so creating one is not offered then. -->
    {#if !createOpen && !passwordsOff}<button class="btn" type="button" onclick={() => (createOpen = true)}>New account</button>{/if}
  </div>

  {#if createOpen}
    <form class="card stack panel" onsubmit={createAccount}>
      <div class="card-top">
        <h2>New account</h2>
        <button class="btn sm" type="button" onclick={closeCreate} disabled={creating}>Cancel</button>
      </div>
      {#if createErr}<div class="notice bad flat">{createErr}</div>{/if}
      <label class="field">
        Name
        <input type="text" bind:value={newName} placeholder="family" maxlength="32" autocomplete="off" autocapitalize="none" spellcheck="false" required disabled={creating} />
      </label>
      <fieldset class="bare">
        <legend class="field-title">Role</legend>
        <div class="segmented" role="radiogroup" aria-label="Role">
          <label class={{ picked: newRole === 'viewer' }}>
            <input type="radio" name="new-role" value="viewer" bind:group={newRole} disabled={creating} />Viewer
          </label>
          <label class={{ picked: newRole === 'admin' }}>
            <input type="radio" name="new-role" value="admin" bind:group={newRole} disabled={creating} />Admin
          </label>
        </div>
      </fieldset>
      <div class="grid-2">
        <label class="field">
          Password
          <input type="password" bind:value={newPassword} minlength="8" maxlength="256" autocomplete="new-password" required disabled={creating} />
        </label>
        <label class="field">
          Confirm password
          <input type="password" bind:value={newPasswordConfirm} minlength="8" maxlength="256" autocomplete="new-password" required disabled={creating} />
        </label>
      </div>
      <div><button class="btn primary" type="submit" disabled={creating}>{creating ? 'Creating…' : 'Create account'}</button></div>
    </form>
  {/if}

  {#if loading && people.length === 0}
    <p class="muted flat">Loading…</p>
  {:else if people.length === 0}
    <p class="muted flat">Nobody yet.</p>
  {:else}
    <ul class="rows people" aria-label="People">
      {#each people as p, idx (p.key)}
        {const lastAdmin = $derived(p.account ? isLastProtectedAdmin(p.account, accounts, hasSSOAdminRule) : false)}
        {const how = $derived(signInWith(p, provider, passwordsOff))}
        {const seen = $derived(lastSeenWords(p))}
        {const detail = $derived(hasDetail(p))}
        {const open = $derived(detail && Boolean(openRows[p.key]))}
        {const detailId = $derived(`person-detail-${idx}`)}
        <li class={['row', { open }]} data-person={p.name}>
          <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions (the toggle button is the keyboard way in) -->
          <div class={['row-line', { clickable: detail }]} onclick={(e) => lineClick(e, p)}>
            {#if detail}
              <button class="row-toggle" type="button" aria-expanded={open} aria-controls={detailId} aria-label="{open ? 'Close' : 'Open'} {p.name}" onclick={() => void toggleRow(p)}>
                <ChevronRight size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            {:else}
              <span aria-hidden="true"></span>
            {/if}
            <span class="row-title" title={p.name}>{p.name}{#if p.self}<span class="you">you</span>{/if}</span>
            <span class="row-cell wide">{roleLabel(p.role)}</span>
            <span class="row-cell wide muted">{how}</span>
            <span class="row-cell wide muted">{seen}</span>
            <!-- Phones: the same facts joined on one line under the name. -->
            <span class="row-cell joined">{roleLabel(p.role)}<span class="muted">, {how}{seen ? `, ${lowerFirst(seen)}` : ''}</span></span>
            <span class="row-end">
              {#if p.blocked}<span class="badge bad">Blocked</span>{/if}
              <StorageMenu
                label="Actions for {p.name}"
                items={personMenu(p, lastAdmin)}
                disabled={busy === p.key}
                onPick={(id) => onPick(p, id as PersonAction)}
              />
            </span>
          </div>
          {#if open}
            <div class="row-detail" id={detailId}>
              <dl class="kv">
                {#if p.sso}
                  <dt>First sign-in</dt><dd>{when(p.sso.firstSignIn)}</dd>
                  {#if p.blocked}
                    <dt>Blocked</dt><dd>{when(p.sso.blockedAt)}</dd>
                  {:else}
                    <dt>Browsers</dt><dd>{browsersWords(p.sso.sessions, p.self)}</dd>
                  {/if}
                  <dt>Connected apps</dt><dd>{appsWords(p.sso.apps, p.self)}</dd>
                {:else if p.account && changed(p.account)}
                  <dt>Changed</dt><dd>{when(p.account.updatedAt)}</dd>
                {/if}
              </dl>
              {#if p.account && resetTarget === p.name}
                {const account = $derived(p.account)}
                {const isBusy = $derived(busy === p.key)}
                <form class="stack reset" onsubmit={(e) => submitResetPassword(e, account, p.self)} aria-label="Set a password for {p.name}">
                  {#if resetErr}<div class="notice bad flat">{resetErr}</div>{/if}
                  <div class="grid-2">
                    <label class="field">
                      New password
                      <input type="password" bind:value={resetPassword} minlength="8" maxlength="256" autocomplete="new-password" required disabled={isBusy} />
                    </label>
                    <label class="field">
                      Confirm new password
                      <input type="password" bind:value={resetPasswordConfirm} minlength="8" maxlength="256" autocomplete="new-password" required disabled={isBusy} />
                    </label>
                  </div>
                  <div class="card-acts">
                    <button class="btn primary sm" type="submit" disabled={isBusy}>{isBusy ? 'Saving…' : 'Save password'}</button>
                    <button class="btn sm" type="button" onclick={() => void closeReset(false)} disabled={isBusy}>Cancel</button>
                  </div>
                </form>
              {/if}
            </div>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</section>

<style>
  .flat { margin: 0; }
  .bare { border: 0; margin: 0; padding: 0; min-width: 0; }
  .people { --row-cols: 20px minmax(0, 1.7fr) 64px minmax(0, 0.9fr) minmax(0, 1.1fr) 104px; }
  .row-line.clickable { cursor: pointer; }
  .you { margin-left: 8px; font-weight: 400; font-size: 12.5px; color: var(--muted); }
  .joined { display: none; }
  .reset { max-width: 560px; }
  @media (max-width: 640px), (min-width: 781px) and (max-width: 1040px) {
    /* Phones: the whole address on as many lines as it needs, the facts on one line under it. */
    .people .row-title { white-space: normal; overflow-wrap: anywhere; }
    .wide { display: none; }
    .joined { display: block; white-space: normal; line-height: 1.4; }
    .kv { gap: 5px 12px; }
  }
</style>
