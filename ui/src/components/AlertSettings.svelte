<script lang="ts">
  // Where alerts go, and the heartbeat, set on the page (admins only).
  // Secrets are typed here and sent once; the server never sends them back,
  // only whether each is set.
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { confirm, fail, onLive, toast } from '../lib/store.svelte';
  import type { AlertSettings, DestinationSetting, SendResult, SecretsSet } from '../lib/types';
  import Field from './Field.svelte';
  import Modal from './Modal.svelte';

  let { kinds }: { kinds: Record<string, string> } = $props();

  let view = $state<AlertSettings | null>(null);
  let loadError = $state('');
  // Test results by destination id ("heartbeat" for the heartbeat).
  let tested = $state<Record<string, SendResult | 'sending'>>({});

  async function load() {
    try {
      view = await api<AlertSettings>('GET', 'settings/alerts');
      remind = String(view.remindHours);
      loadError = '';
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else loadError = a.message;
    }
  }
  onMount(() => {
    load();
    return onLive('alerts', load);
  });

  // ---- the destination dialog ----

  type Secret = 'url' | 'token' | 'user' | 'password';
  // What each kind asks for besides its name; labels as the service calls them.
  const asks: Record<string, { secrets: [Secret, string, string][]; chat?: boolean; apprise?: boolean }> = {
    ntfy: { secrets: [['url', 'Topic URL', 'https://ntfy.sh/your-topic']] },
    discord: { secrets: [['url', 'Webhook URL', 'https://discord.com/api/webhooks/...']] },
    slack: { secrets: [['url', 'Webhook URL', 'https://hooks.slack.com/services/...']] },
    gotify: { secrets: [['url', 'Server URL', 'https://gotify.example.com'], ['token', 'App token', '']] },
    pushover: { secrets: [['token', 'API token', ''], ['user', 'User key', '']] },
    telegram: { secrets: [['token', 'Bot token', '123456:ABC...']], chat: true },
    apprise: { secrets: [['url', 'Server URL', 'https://apprise.example.com']], apprise: true },
    json: { secrets: [['url', 'URL', 'https://example.com/hook']] },
    email: { secrets: [['password', 'Password', '']] },
  };
  // Secrets a kind may go without.
  const optional = (kind: string, s: Secret) => (kind === 'gotify' && s === 'token') || (kind === 'email' && s === 'password');

  let editing = $state<DestinationSetting | 'new' | null>(null);
  let d = $state({ kind: 'ntfy', name: '', chatId: '', key: '', tag: '', host: '', port: '', from: '', to: '', username: '', tls: 'starttls' });
  let typed = $state<Partial<Record<Secret, string>>>({});
  // Secrets already set that the person chose to replace.
  let replacing = $state<Partial<Record<Secret, boolean>>>({});
  let have = $state<SecretsSet>({});
  let error = $state('');
  let saving = $state(false);

  function open(x: DestinationSetting | 'new') {
    editing = x;
    error = '';
    typed = {};
    replacing = {};
    if (x === 'new') {
      d = { kind: 'ntfy', name: '', chatId: '', key: '', tag: '', host: '', port: '', from: '', to: '', username: '', tls: 'starttls' };
      have = {};
      return;
    }
    d = {
      kind: x.kind, name: x.name, chatId: x.chatId ?? '', key: x.key ?? '', tag: x.tag ?? '', host: x.host ?? '',
      port: x.port ? String(x.port) : '', from: x.from ?? '', to: (x.to ?? []).join(', '), username: x.username ?? '', tls: x.tls || 'starttls',
    };
    have = { ...x.secrets };
  }

  const isNew = $derived(editing === 'new');
  const shown = $derived(asks[d.kind] ?? { secrets: [] });

  async function save(e: SubmitEvent) {
    e.preventDefault();
    if (!editing) return;
    error = '';
    saving = true;
    const secrets: Partial<Record<Secret, string>> = {};
    for (const [s] of shown.secrets) {
      if ((!have[s] || replacing[s]) && typed[s]) secrets[s] = typed[s] as string;
    }
    const body = {
      kind: d.kind, name: d.kind === 'email' ? '' : d.name.trim(), chatId: d.chatId, key: d.key, tag: d.tag,
      host: d.host, port: d.port.trim() ? Number(d.port) : 0, from: d.from,
      to: d.to.split(/[,\s]+/).filter(Boolean), username: d.username, tls: d.tls, secrets,
    };
    try {
      const saved = editing === 'new'
        ? await api<DestinationSetting>('POST', 'settings/alerts/destinations', body)
        : await api<DestinationSetting>('PUT', `settings/alerts/destinations/${encodeURIComponent(editing.id)}`, body);
      toast(`Saved ${label(saved)}`);
      editing = null;
      load();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else error = a.message;
    }
    saving = false;
  }

  const label = (x: DestinationSetting) => (x.kind === 'email' ? 'email' : x.name);

  async function remove(x: DestinationSetting) {
    const ok = await confirm(`Delete ${label(x)}?`, 'Alerts stop going there. What was typed for it is deleted from the server.', 'Delete');
    if (!ok) return;
    try {
      await api('DELETE', `settings/alerts/destinations/${encodeURIComponent(x.id)}`);
      toast(`Deleted ${label(x)}`);
    } catch (err) {
      fail(err);
    }
    load();
  }

  async function test(id: string, path: string) {
    tested[id] = 'sending';
    try {
      tested[id] = await api<SendResult>('POST', path);
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      tested[id] = { destination: id, ok: false, error: a.message };
    }
  }

  // ---- remind ----

  let remind = $state('24');
  let remindError = $state('');
  async function saveRemind(e: SubmitEvent) {
    e.preventDefault();
    remindError = '';
    const n = Number(remind.trim());
    if (!/^\d+$/.test(remind.trim())) {
      remindError = 'Type a whole number of hours; 0 means never.';
      return;
    }
    try {
      await api('PUT', 'settings/alerts/remind', { remindHours: n });
      toast(n === 0 ? 'Problems are no longer repeated' : `Problems are repeated every ${n} ${n === 1 ? 'hour' : 'hours'}`);
      load();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else remindError = a.message;
    }
  }

  // ---- the heartbeat ----

  const monitors: Record<string, { name: string; url: string; hint: string }> = {
    'uptime-kuma': { name: 'Uptime Kuma', url: 'Push URL', hint: 'From a Push monitor.' },
    healthchecks: { name: 'Healthchecks', url: 'Ping URL', hint: 'The check’s ping address.' },
    gatus: { name: 'Gatus', url: 'Gatus URL', hint: 'Gatus’s own address.' },
  };
  let beat = $state<{ kind: string; endpoint: string; interval: string; failOnDegraded: boolean } | null>(null);
  let beatTyped = $state<{ url: string; token: string }>({ url: '', token: '' });
  let beatReplacing = $state<{ url: boolean; token: boolean }>({ url: false, token: false });
  let beatError = $state('');

  function openBeat() {
    const h = view?.heartbeat;
    beat = { kind: h?.set ? h.kind ?? 'uptime-kuma' : 'uptime-kuma', endpoint: h?.endpoint ?? '', interval: String(h?.set ? h.intervalMinutes : 5), failOnDegraded: h?.failOnDegraded ?? false };
    beatTyped = { url: '', token: '' };
    beatReplacing = { url: false, token: false };
    beatError = '';
  }

  async function saveBeat(e: SubmitEvent) {
    e.preventDefault();
    if (!beat || !view) return;
    beatError = '';
    saving = true;
    const had = view.heartbeat.set ? view.heartbeat.secrets : {};
    const secrets: Record<string, string> = {};
    if ((!had.url || beatReplacing.url) && beatTyped.url) secrets.url = beatTyped.url;
    if (beat.kind === 'gatus' && (!had.token || beatReplacing.token) && beatTyped.token) secrets.token = beatTyped.token;
    try {
      await api('PUT', 'settings/heartbeat', {
        kind: beat.kind, endpoint: beat.endpoint.trim(), intervalMinutes: Number(beat.interval) || 0, failOnDegraded: beat.failOnDegraded, secrets,
      });
      toast('Saved the heartbeat; the first report goes in a minute');
      beat = null;
      load();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else beatError = a.message;
    }
    saving = false;
  }

  async function removeBeat() {
    const ok = await confirm('Turn the heartbeat off?', 'diskyard stops reporting in, so your monitor will show it as down.', 'Turn off');
    if (!ok) return;
    try {
      await api('DELETE', 'settings/heartbeat');
      toast('Turned the heartbeat off');
    } catch (err) {
      fail(err);
    }
    load();
  }
</script>

{#snippet result(id: string)}
  {@const r = tested[id]}
  {#if r === 'sending'}
    <small class="muted" role="status">Sending…</small>
  {:else if r}
    <small class={r.ok ? 'muted' : 'bad'} role="status">{r.ok ? 'The test was sent. Check that it arrived.' : `The test failed: ${r.error}`}</small>
  {/if}
{/snippet}

{#snippet secretField(s: Secret, title: string, placeholder: string, isSet: boolean, kind: string)}
  {#if isSet && !replacing[s]}
    <div class="field setsecret">
      <span>{title}</span>
      <div class="row"><span class="muted">Set</span><button class="btn quiet" type="button" aria-label={`Replace ${title.toLowerCase()}`} onclick={() => (replacing[s] = true)}>Replace</button></div>
    </div>
  {:else}
    <label class="field"><span>{title}</span>
      <input type="password" bind:value={typed[s]} autocomplete="new-password" spellcheck="false" {placeholder} required={!optional(kind, s) && !isSet} />
      {#if optional(kind, s)}<span class="hint">Optional.</span>{/if}
    </label>
  {/if}
{/snippet}

{#if loadError}
  <div class="notice"><strong>Where alerts go could not be read.</strong><span>{loadError}</span></div>
{:else if view}
  {#if view.destinations.length}
    <div class="rows settings-rows">
      {#each view.destinations as x (x.id)}
        <div class="row">
          <div class="who">
            <b>{label(x)}</b> <span class="tag">{kinds[x.kind] ?? x.kind}</span>
            {#if x.to?.length}<small>{x.to.join(', ')}</small>{/if}
            {@render result(x.id)}
          </div>
          <div class="acts">
            <button class="btn" type="button" disabled={tested[x.id] === 'sending'} onclick={() => test(x.id, `settings/alerts/destinations/${encodeURIComponent(x.id)}/test`)} aria-label={`Send a test to ${label(x)}`}>Send a test</button>
            {#if !view.readOnly}
              <button class="btn" type="button" onclick={() => open(x)} aria-label={`Edit ${label(x)}`}>Edit</button>
              <button class="btn danger" type="button" onclick={() => remove(x)} aria-label={`Delete ${label(x)}`}>Delete</button>
            {/if}
          </div>
        </div>
      {/each}
    </div>
  {:else}
    <div class="empty">
      <h3>Alerts are not being sent anywhere</h3>
      <p class="muted">Add ntfy, Discord, email or another place. <a href="#/help/alerts/send-them-to-ntfy-discord-slack-and-others">How to set one up</a></p>
    </div>
  {/if}
  {#if view.readOnly}
    <p class="muted small footnote">Set in the config file. To change them here, remove its <span class="path">alerts</span> block and restart diskyard. <a href="#/help/alerts/set-them-in-the-config-file-instead">Help</a></p>
  {:else}
    <div class="row section addrow">
      <button class="btn primary" type="button" onclick={() => open('new')}>Add a destination</button>
    </div>
    <form class="inline-form remind" onsubmit={saveRemind}>
      <Field label="Repeat a problem every" bind:value={remind} inputmode="numeric" maxlength={4} aria-describedby="remind-hint" />
      <button class="btn" type="submit" aria-label="Save how often a problem is repeated">Save</button>
    </form>
    <p class="hint remind-hint" id="remind-hint">Hours, while it lasts; 0 for never.</p>
    <p class="error" role="alert">{remindError}</p>
  {/if}

  <h2 class="section">Heartbeat</h2>
  {#if view.heartbeat.set}
    <div class="rows settings-rows">
      <div class="row">
        <div class="who">
          <b>{monitors[view.heartbeat.kind ?? '']?.name ?? view.heartbeat.kind}</b>
          <small>Every {view.heartbeat.intervalMinutes} {view.heartbeat.intervalMinutes === 1 ? 'minute' : 'minutes'}{view.heartbeat.failOnDegraded ? ', warnings count as down' : ''}</small>
          {#if view.heartbeat.lastError}<small class="bad">The last report failed: {view.heartbeat.lastError}</small>{/if}
          {@render result('heartbeat')}
        </div>
        <div class="acts">
          <button class="btn" type="button" disabled={tested.heartbeat === 'sending'} onclick={() => test('heartbeat', 'settings/heartbeat/test')}>Report now</button>
          {#if !view.heartbeat.readOnly}
            <button class="btn" type="button" onclick={openBeat} aria-label="Edit the heartbeat">Edit</button>
            <button class="btn danger" type="button" onclick={removeBeat}>Turn off</button>
          {/if}
        </div>
      </div>
    </div>
    {#if view.heartbeat.readOnly}
      <p class="muted small footnote">Set in the config file. To change it here, remove its <span class="path">heartbeat</span> block and restart diskyard.</p>
    {/if}
  {:else}
    <div class="empty">
      <p class="muted">diskyard can report in to Uptime Kuma, Healthchecks or Gatus every few minutes, so a server that stops shows there. <a href="#/help/alerts/have-diskyard-report-in-by-itself">Help</a></p>
      <div><button class="btn" type="button" onclick={openBeat}>Set up a heartbeat</button></div>
    </div>
  {/if}
{/if}

{#if editing}
  <Modal kind="confirm" label={isNew ? 'Add a destination' : `Edit ${label(editing as DestinationSetting)}`} onclose={() => (editing = null)}>
    <form class="settings-form" onsubmit={save} novalidate>
      <h2>{isNew ? 'Add a destination' : `Edit ${label(editing as DestinationSetting)}`}</h2>
      <label class="field"><span>Kind</span>
        <select bind:value={d.kind} aria-label="Kind" disabled={!isNew && d.kind === 'email'}>
          {#each Object.keys(asks) as k (k)}
            {#if isNew || (d.kind === 'email') === (k === 'email')}<option value={k}>{kinds[k] ?? k}</option>{/if}
          {/each}
        </select>
      </label>
      {#if d.kind !== 'email'}
        <Field label="Name" bind:value={d.name} hint="Lowercase letters, digits and dashes." maxlength={32} required />
      {:else}
        <Field label="Mail server" bind:value={d.host} placeholder="smtp.example.com" required />
        <div class="pair">
          <label class="field"><span>Security</span>
            <select bind:value={d.tls} aria-label="Security">
              <option value="starttls">STARTTLS</option>
              <option value="tls">TLS</option>
              <option value="none">None</option>
            </select>
          </label>
          <Field label="Port" bind:value={d.port} hint="Optional." inputmode="numeric" maxlength={5} />
        </div>
        <Field label="From" bind:value={d.from} placeholder="nas@example.com" required />
        <Field label="To" bind:value={d.to} placeholder="you@example.com" hint="Several addresses: separate them with commas." required />
        <Field label="User name" bind:value={d.username} hint="Optional. With a user name, a password." />
      {/if}
      {#each shown.secrets as [s, title, placeholder] (s)}
        {#if d.kind !== 'email' || d.username.trim()}
          {@render secretField(s, title, placeholder, !!have[s], d.kind)}
        {/if}
      {/each}
      {#if shown.chat}
        <Field label="Chat ID" bind:value={d.chatId} placeholder="-1001234567890" hint="The chat’s number, or @channelname." required />
      {/if}
      {#if shown.apprise}
        <div class="pair">
          <Field label="Configuration key" bind:value={d.key} hint="Optional." />
          <Field label="Tag" bind:value={d.tag} hint="Optional." />
        </div>
      {/if}
      <p class="error" role="alert">{error}</p>
      <div class="foot">
        <button class="btn" type="button" onclick={() => (editing = null)}>Cancel</button>
        <button class="btn primary" type="submit" disabled={saving}>{saving ? 'Saving…' : 'Save'}</button>
      </div>
    </form>
  </Modal>
{/if}

{#if beat && view}
  {@const had = view.heartbeat.set ? view.heartbeat.secrets : {}}
  <Modal kind="confirm" label="Heartbeat" onclose={() => (beat = null)}>
    <form class="settings-form" onsubmit={saveBeat} novalidate>
      <h2>Heartbeat</h2>
      <label class="field"><span>Monitor</span>
        <select bind:value={beat.kind} aria-label="Monitor">
          {#each Object.entries(monitors) as [k, m] (k)}<option value={k}>{m.name}</option>{/each}
        </select>
      </label>
      {#if had.url && !beatReplacing.url}
        <div class="field setsecret">
          <span>{monitors[beat.kind].url}</span>
          <div class="row"><span class="muted">Set</span><button class="btn quiet" type="button" aria-label={`Replace ${monitors[beat.kind].url.toLowerCase()}`} onclick={() => (beatReplacing.url = true)}>Replace</button></div>
        </div>
      {:else}
        <div class="field">
          <label for="beat-url">{monitors[beat.kind].url}</label>
          <input id="beat-url" type="password" bind:value={beatTyped.url} autocomplete="new-password" spellcheck="false" placeholder="https://" aria-describedby="beat-url-hint" />
          <span class="hint" id="beat-url-hint">{monitors[beat.kind].hint}</span>
        </div>
      {/if}
      {#if beat.kind === 'gatus'}
        {#if had.token && !beatReplacing.token}
          <div class="field setsecret">
            <span>Token</span>
            <div class="row"><span class="muted">Set</span><button class="btn quiet" type="button" aria-label="Replace token" onclick={() => (beatReplacing.token = true)}>Replace</button></div>
          </div>
        {:else}
          <label class="field"><span>Token</span>
            <input type="password" bind:value={beatTyped.token} autocomplete="new-password" spellcheck="false" />
          </label>
        {/if}
        <Field label="Endpoint key" bind:value={beat.endpoint} placeholder="core_diskyard" />
      {/if}
      <Field label="Every" bind:value={beat.interval} hint="Minutes, 1 to 1440." inputmode="numeric" maxlength={4} />
      <label class="check"><input type="checkbox" bind:checked={beat.failOnDegraded} /> Report warnings as down</label>
      <p class="error" role="alert">{beatError}</p>
      <div class="foot">
        <button class="btn" type="button" onclick={() => (beat = null)}>Cancel</button>
        <button class="btn primary" type="submit" disabled={saving}>{saving ? 'Saving…' : 'Save'}</button>
      </div>
    </form>
  </Modal>
{/if}
