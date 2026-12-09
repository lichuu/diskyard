<script lang="ts">
  import { api, asApiError } from '../lib/api';
  import { loadState, ui } from '../lib/store.svelte';
  import ThemeSwitch from './ThemeSwitch.svelte';

  let password = $state('');
  let error = $state('');
  let busy = $state(false);
  let input = $state<HTMLInputElement>();
  const methods = $derived(ui.session?.methods ?? { password: true, oidc: false, oidcName: '' });

  $effect(() => {
    if (!methods.oidc && !ui.session?.demo) input?.focus();
  });

  async function submit(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    error = '';
    try {
      await api('POST', 'login', { password });
      await loadState();
      ui.session = { ...ui.session, authenticated: true };
    } catch (err) {
      const a = asApiError(err);
      error = a.status === 401 ? 'That password is not right.' : a.message;
      busy = false;
      input?.select();
    }
  }
</script>

<div class="signin">
  <ThemeSwitch />
  {#if ui.session?.setupNeeded}
    <div class="card">
      <div class="wordmark"><svg class="mark" viewBox="0 0 32 32" aria-hidden="true"><rect class="tile" width="32" height="32" rx="7.5"/><circle class="ring" cx="14.2" cy="19" r="6.3" fill="none" stroke-width="3.7"/><path class="ring" d="M20.5 7.2V25.3" stroke-width="3.7" stroke-linecap="round" fill="none"/><circle class="hub" cx="14.2" cy="19" r="2.29"/></svg>diskyard</div>
      <h2>Set an admin password first</h2>
      <p class="muted">No password is set yet, so nobody can sign in. On the server, run:</p>
      <pre>diskyard passwd</pre>
      <p class="muted">Then restart diskyard and reload this page.</p>
    </div>
  {:else if ui.session?.demo}
    <div class="card">
      <div class="wordmark"><svg class="mark" viewBox="0 0 32 32" aria-hidden="true"><rect class="tile" width="32" height="32" rx="7.5"/><circle class="ring" cx="14.2" cy="19" r="6.3" fill="none" stroke-width="3.7"/><path class="ring" d="M20.5 7.2V25.3" stroke-width="3.7" stroke-linecap="round" fill="none"/><circle class="hub" cx="14.2" cy="19" r="2.29"/></svg>diskyard</div>
      <h2>Try the demo</h2>
      <p class="muted">A pretend server with sample shares and users. Change anything you like: no real server is touched.</p>
      <form class="stack" onsubmit={submit}>
        <p class="error" role="alert">{error}</p>
        <div><button class="btn primary" type="submit" disabled={busy}>Open the demo</button></div>
      </form>
    </div>
  {:else}
    <div class="card">
      <div class="wordmark"><svg class="mark" viewBox="0 0 32 32" aria-hidden="true"><rect class="tile" width="32" height="32" rx="7.5"/><circle class="ring" cx="14.2" cy="19" r="6.3" fill="none" stroke-width="3.7"/><path class="ring" d="M20.5 7.2V25.3" stroke-width="3.7" stroke-linecap="round" fill="none"/><circle class="hub" cx="14.2" cy="19" r="2.29"/></svg>diskyard</div>
      {#if methods.oidc}
        <!-- A plain link: the server redirects to the provider and back. -->
        <div><a class="btn primary" href={ui.authorize ? `api/oidc/login?authorize=${ui.authorize}` : 'api/oidc/login'}>Sign in with {methods.oidcName || 'single sign-on'}</a></div>
      {/if}
      {#if methods.oidc && methods.password}
        <p class="or muted">or use the admin password</p>
      {/if}
      {#if methods.password}
        <form class="stack" onsubmit={submit}>
          <label class="field">
            <span>Admin password</span>
            <input bind:this={input} bind:value={password} type="password" name="password" autocomplete="current-password" required />
          </label>
          <p class="error" role="alert">{error}</p>
          <div><button class={methods.oidc ? 'btn' : 'btn primary'} type="submit" disabled={busy}>Sign in</button></div>
        </form>
      {/if}
    </div>
  {/if}
</div>
