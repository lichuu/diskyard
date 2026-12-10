<script lang="ts">
  // Cloud mirrors, under the backups: a copy of one folder at a cloud
  // provider, kept with rclone. Not a backup: it keeps no history. Viewers
  // see the status and no buttons; admins run, check, stop, edit and remove.
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { canChange, confirm, fail, toast, onLive } from '../lib/store.svelte';
  import { ago, bytes, scheduleText, took, until, whenShort } from '../lib/format';
  import type { MirrorRecord, MirrorSettings, MirrorsView, MirrorView, PageRemote, RemoteSetting } from '../lib/types';
  import MirrorForm from './MirrorForm.svelte';
  import MirrorStorageForm from './MirrorStorageForm.svelte';
  import Modal from './Modal.svelte';

  let { adding = $bindable(false), roots }: { adding?: boolean; roots: string[] } = $props();

  const admin = canChange();
  let view = $state<MirrorsView | null>(null);
  let loadError = $state('');
  let settings = $state<MirrorSettings | null>(null);
  let settingsError = $state('');

  async function load() {
    try {
      view = await api<MirrorsView>('GET', 'mirrors');
      loadError = '';
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else loadError = a.message;
    }
    if (!admin) return;
    try {
      settings = await api<MirrorSettings>('GET', 'settings/mirrors');
      settingsError = '';
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else settingsError = a.message;
    }
  }
  onMount(() => {
    load();
    return onLive('backups', load);
  });
  // A run or check goes on in another process; look again until it ends.
  $effect(() => {
    if (!view?.mirrors?.some((m) => m.running)) return;
    const t = setTimeout(load, 2000);
    return () => clearTimeout(t);
  });

  const mirrors = $derived(view?.mirrors ?? []);
  const pageRemotes = $derived(view?.pageRemotes ?? []);
  const rcloneRemotes = $derived(view?.rclone.remotes ?? []);
  const shown = $derived(mirrors.length > 0 || (view?.shadowed ?? []).length > 0 || pageRemotes.length > 0);

  // ---- the words ----

  const modeWords: Record<string, string> = { copy: 'Copy', mirror: 'Mirror' };
  const outcomeWords: Record<string, string> = { ok: 'Worked', failed: 'Failed', refused: 'Refused', stopped: 'Stopped', running: 'Running' };
  const outcomeTone: Record<string, string> = { ok: 'healthy', failed: 'failed', refused: 'failed', stopped: 'degraded', running: 'unknown' };
  const actionWords: Record<string, string> = { copy: 'New', update: 'Changed', delete: 'Delete' };
  const steps: Record<string, string> = {
    starting: 'getting ready', rclone: 'starting rclone', 'checking the folder': 'checking the folder',
    copying: 'copying', mirroring: 'mirroring', 'checking what would change': 'checking what would change',
  };

  function standing(m: MirrorView): [string, string] {
    if (m.running) return ['unknown', m.runningKind === 'check' ? 'Checking' : 'Running'];
    const r = m.lastRun;
    if (r && (r.outcome === 'failed' || r.outcome === 'refused')) return ['failed', 'Failed'];
    if (m.stale) return ['degraded', 'Out of date'];
    if (!r) return ['unknown', 'Not run yet'];
    if (r.outcome === 'stopped') return ['degraded', 'Stopped'];
    return ['healthy', 'Up to date'];
  }

  function progress(r: MirrorRecord | null): string {
    const p = r?.progress;
    if (!p) return '';
    const parts: string[] = [];
    if (p.totalTransfers) parts.push(`${p.transfers.toLocaleString()} of ${p.totalTransfers.toLocaleString()} files`);
    if (p.totalBytes) parts.push(`${bytes(p.bytes)} of ${bytes(p.totalBytes)}`);
    else if (p.bytes) parts.push(bytes(p.bytes));
    if (p.deletes) parts.push(`${p.deletes.toLocaleString()} deleted`);
    if (p.speedBytes) parts.push(`${bytes(p.speedBytes)}/s`);
    if (p.etaSeconds) parts.push(`about ${took(p.etaSeconds)} left`);
    return parts.join(', ');
  }

  // How many deletions a run stopped at the limit wanted.
  function wanted(r: MirrorRecord | null): number {
    if (!r || r.kind !== 'run' || r.outcome !== 'failed' || !r.counts?.deletesRefused) return 0;
    return r.counts.deleted + r.counts.deletesRefused;
  }

  // ---- what an admin does ----

  let busy = $state<Record<string, boolean>>({});
  async function act(m: MirrorView, what: 'run' | 'check' | 'stop', body?: unknown) {
    busy[m.name] = true;
    try {
      await api('POST', `mirrors/${encodeURIComponent(m.name)}/${what}`, body);
      toast(what === 'run' ? `${m.name} started` : what === 'check' ? `Dry run of ${m.name} started` : `Stopping ${m.name}`);
      await load();
    } catch (err) {
      fail(err);
    }
    busy[m.name] = false;
  }

  async function allow(m: MirrorView, n: number) {
    const ok = await confirm(
      `Delete ${n.toLocaleString()} file${n === 1 ? '' : 's'} from ${m.destination}?`,
      `They're no longer in ${m.folder}. This is over the limit of ${m.maxDelete?.toLocaleString()} per run, and a mirror can't bring them back.`,
      'Delete and run',
    );
    if (ok) act(m, 'run', { allowDeletes: n });
  }

  let form = $state<{ editing: string | null } | null>(null);
  $effect(() => {
    if (adding) {
      form = { editing: null };
      adding = false;
    }
  });
  const pageEntry = (name: string) => settings?.mirrors?.find((x) => x.name === name && !x.shadowed) ?? null;

  async function remove(name: string) {
    const ok = await confirm(`Remove ${name}?`, 'Syncing stops. Files already at the destination stay there.', 'Remove');
    if (!ok) return;
    try {
      await api('DELETE', `settings/mirrors/${encodeURIComponent(name)}`);
      toast(`Removed ${name}`);
    } catch (err) {
      fail(err);
    }
    load();
  }

  let remoteForm = $state<{ editing: RemoteSetting | null } | null>(null);
  async function removeRemote(r: PageRemote) {
    const ok = await confirm(`Remove ${r.name}?`, 'Its keys are deleted from this server. Nothing in the bucket changes.', 'Remove');
    if (!ok) return;
    try {
      await api('DELETE', `settings/mirrors/remotes/${encodeURIComponent(r.name)}`);
      toast(`Removed ${r.name}`);
    } catch (err) {
      fail(err);
    }
    load();
  }

  let looking = $state(false);
  async function lookAgain() {
    looking = true;
    try {
      view!.rclone = await api<MirrorsView['rclone']>('POST', 'mirrors/remotes');
      setTimeout(load, 2500);
    } catch (err) {
      fail(err);
    }
    looking = false;
  }

  // ---- history and log ----

  let history = $state<{ name: string; runs: MirrorRecord[]; which: 'run' | 'check'; log: { text: string; truncated: boolean } | null } | null>(null);
  async function loadLog() {
    if (!history) return;
    const h = history;
    try {
      h.log = await api<{ text: string; truncated: boolean }>('GET', `mirrors/${encodeURIComponent(h.name)}/log?which=${h.which}`);
    } catch (err) {
      h.log = { text: asApiError(err).message, truncated: false };
    }
  }
  async function openHistory(m: MirrorView) {
    history = { name: m.name, runs: [], which: 'run', log: null };
    loadLog();
    try {
      history.runs = (await api<{ runs: MirrorRecord[] | null }>('GET', `mirrors/${encodeURIComponent(m.name)}/history`)).runs ?? [];
    } catch (err) {
      fail(err);
    }
  }
  function showLog(which: 'run' | 'check') {
    if (!history) return;
    history.which = which;
    history.log = null;
    loadLog();
  }
</script>

{#snippet record(r: MirrorRecord, label: string)}
  <dt>{label}</dt>
  <dd>
    <span class="state {outcomeTone[r.outcome] ?? 'unknown'}">{outcomeWords[r.outcome] ?? r.outcome}</span>
    <span class="muted">{ago(r.started)}{r.finished ? `, took ${took(r.durationSeconds)}` : ''}{r.trigger === 'manual' && r.by ? `, by ${r.by}` : ''}</span>
    {#if r.outcome !== 'running'}<span class="detail {r.outcome === 'failed' || r.outcome === 'refused' ? 'bad' : 'muted'}">{r.result}</span>{/if}
    {#if r.error && r.outcome !== 'ok' && !r.result.includes(r.error)}<span class="detail bad">rclone said: {r.error}</span>{/if}
    {#if r.heartbeatError}<span class="detail bad">Heartbeat failed: {r.heartbeatError}</span>{/if}
  </dd>
{/snippet}

{#if loadError}
  <h2 class="section">Cloud mirrors</h2>
  <div class="notice"><strong>Couldn’t load cloud mirrors.</strong><span>{loadError}</span></div>
{:else if view && shown}
  <h2 class="section" id="cloud-mirrors">Cloud mirrors</h2>
  <p class="muted mirror-intro">Syncs a folder to cloud storage with rclone. A mirror keeps no history, so it isn’t a backup. <a href="#/help/mirrors">Help</a></p>

  {#if view.error}<div class="notice"><strong>Couldn’t load the mirrors set up here.</strong><span>{view.error}</span></div>{/if}
  {#if settingsError}<div class="notice"><strong>Couldn’t load mirror settings.</strong><span>{settingsError}</span></div>{/if}
  {#if !view.rclone.installed}
    <div class="notice">
      <strong>rclone isn’t installed.</strong>
      <span>Mirrors need rclone {view.rclone.minVersion} or later on the server. <a href="#/help/mirrors/installing-rclone">How to install it</a></span>
    </div>
  {:else if view.rclone.error}
    <div class="notice"><strong>Couldn’t list rclone’s remotes.</strong><span>{view.rclone.error}</span></div>
  {/if}
  {#each view.shadowed ?? [] as name (name)}
    <div class="notice">
      <strong>{name} is also in the config file, and that one is used.</strong>
      <span>Remove this copy, or delete {name} from the config file and restart diskyard.</span>
      {#if admin}<div><button class="btn danger" type="button" onclick={() => remove(name)} aria-label={`Remove ${name} set on this page`}>Remove</button></div>{/if}
    </div>
  {/each}
  {#each view.problems ?? [] as p (p.key)}
    <div class="notice"><strong>{p.message}</strong></div>
  {/each}

  <div class="pools">
    {#each mirrors as m (m.name)}
      {@const [tone, word] = standing(m)}
      {@const mine = admin && m.origin === 'page' ? pageEntry(m.name) : null}
      {@const want = wanted(m.lastRun)}
      <section class="pool mirror" aria-label={`Cloud mirror ${m.name}`}>
        <header>
          <h3>{m.name}</h3>
          <span class="tag">{modeWords[m.mode] ?? m.mode}</span>
          <span class="state {tone}">{word}</span>
        </header>
        <p class="mirror-route"><span class="path">{m.folder}</span> <span class="muted" aria-label="to">→</span> <span class="path">{m.destination}</span></p>
        {#if m.error}<p class="small bad">{m.error}</p>{/if}
        {#if m.startError}<p class="small bad">{m.startError}</p>{/if}
        <div class="job">
          {#if m.running}
            {@const r = m.runningKind === 'check' ? m.lastCheck : m.lastRun}
            <p class="working" role="status">{m.runningKind === 'check' ? 'Checking' : 'Running'} now: {steps[r?.step ?? ''] ?? r?.step ?? 'starting'}…{#if progress(r)}<span class="detail muted">{progress(r)}</span>{/if}</p>
          {/if}
          <dl class="facts">
            <dt>Runs</dt>
            <dd><span>{scheduleText(m.schedule)}</span>{#if m.nextRun && !m.running}<span class="muted">next {until(m.nextRun)}</span>{/if}</dd>
            {#if m.lastRun}{@render record(m.lastRun, 'Last run')}{:else}<dt>Last run</dt><dd><span class="muted">Not run yet</span></dd>{/if}
            {#if m.lastOk && m.lastRun?.outcome !== 'ok'}<dt>Last good run</dt><dd><span class="muted">{ago(m.lastOk)}</span></dd>{/if}
          </dl>
          {#if want && admin}
            <div class="notice mirror-allow">
              <strong>Stopped at the delete limit.</strong>
              <span>{want.toLocaleString()} files are missing from {m.folder}. Check the folder before allowing this.</span>
              <div><button class="btn danger" type="button" disabled={busy[m.name] || m.running} onclick={() => allow(m, want)}>Delete {want.toLocaleString()} files and run</button></div>
            </div>
          {/if}
          {#if m.lastCheck && m.lastCheck.outcome !== 'running'}
            {@const c = m.lastCheck}
            <details class="mirror-check">
              <summary>Last dry run{c.mode !== m.mode ? ` as a ${c.mode}` : ''}, {ago(c.started)}: {c.outcome === 'ok' ? c.result : outcomeWords[c.outcome]}</summary>
              {#if c.outcome !== 'ok'}<p class="small bad">{c.result}</p>{/if}
              {#if c.items?.length}
                <table class="history mirror-items">
                  <thead><tr><th>What</th><th>File</th><th>Size</th></tr></thead>
                  <tbody>
                    {#each c.items as it (it.action + it.name)}
                      <tr><td><span class="state {it.action === 'delete' ? 'failed' : 'unknown'}">{actionWords[it.action] ?? it.action}</span></td><td class="path">{it.name}</td><td>{bytes(it.size)}</td></tr>
                    {/each}
                  </tbody>
                </table>
              {/if}
              {#if c.moreItems > 0}<p class="muted small">{c.items?.length ? `And ${c.moreItems.toLocaleString()} more.` : `${c.moreItems.toLocaleString()} files.`}</p>{/if}
            </details>
          {/if}
          <details class="where">
            <summary>Settings</summary>
            <dl>
              <dt>Mode</dt><dd>{m.mode === 'mirror' ? `Mirror: files deleted here are deleted there too, up to ${m.maxDelete?.toLocaleString()} per run.` : 'Copy: nothing is deleted at the destination.'}</dd>
              {#if m.limitUploadKiB}<dt>Upload limit</dt><dd>{m.limitUploadKiB.toLocaleString()} KiB/s</dd>{/if}
              {#if m.excludes?.length}<dt>Excludes</dt><dd>{#each m.excludes as e, i (i)}<span class="path">{e}</span>{i < m.excludes.length - 1 ? ', ' : ''}{/each}</dd>{/if}
              {#if m.heartbeat}<dt>Reports to</dt><dd>{m.heartbeat.kind}</dd>{/if}
              {#if admin}<dt>Set</dt><dd>{m.origin === 'page' ? 'On this page' : 'In the config file, so it can’t be edited here.'}</dd>{/if}
            </dl>
          </details>
          {#if admin}
            <div class="actions">
              {#if m.running}
                <button class="btn danger" type="button" disabled={busy[m.name]} onclick={() => act(m, 'stop')} aria-label={`Stop: ${m.name}`}>Stop</button>
              {:else}
                <button class="btn" type="button" disabled={busy[m.name] || !view.rclone.installed} onclick={() => act(m, 'run')} aria-label={`Run now: ${m.name}`}>Run now</button>
                <button class="btn" type="button" disabled={busy[m.name] || !view.rclone.installed} onclick={() => act(m, 'check')} aria-label={`Dry run: ${m.name}`}>Dry run</button>
              {/if}
              {#if mine}
                <button class="btn" type="button" onclick={() => (form = { editing: m.name })} aria-label={`Edit ${m.name}`}>Edit</button>
                <button class="btn danger" type="button" disabled={m.running} onclick={() => remove(m.name)} aria-label={`Remove ${m.name}`}>Remove</button>
              {/if}
              <button class="btn quiet" type="button" onclick={() => openHistory(m)} aria-label={`History and log: ${m.name}`}>History and log</button>
            </div>
          {/if}
        </div>
      </section>
    {/each}
  </div>

  {#if admin}
    <details class="where mirror-storage">
      <summary>Cloud storage</summary>
      <p class="small muted">Add Backblaze B2 or S3-compatible storage here. For anything else, run <span class="path">rclone config</span> on the server. <a href="#/help/mirrors/storage">Help</a></p>
      <ul class="mirror-remotes">
        {#each pageRemotes as r (r.name)}
          {@const setting = settings?.remotes?.find((x) => x.name === r.name) ?? null}
          <li>
            <span class="name">{r.name}</span>
            <span class="muted">{r.kind === 'b2' ? 'Backblaze B2' : `${r.provider} S3`}{r.usedBy?.length ? `, used by ${r.usedBy.join(', ')}` : ''}</span>
            <span class="spacer"></span>
            {#if setting}<button class="btn quiet" type="button" onclick={() => (remoteForm = { editing: setting })} aria-label={`Edit ${r.name}`}>Edit</button>{/if}
            <button class="btn quiet" type="button" disabled={!!r.usedBy?.length} onclick={() => removeRemote(r)} aria-label={`Remove ${r.name}`}>Remove</button>
          </li>
        {/each}
        {#each rcloneRemotes as name (name)}
          <li><span class="name">{name}</span><span class="muted">from rclone config</span></li>
        {/each}
      </ul>
      <div class="actions">
        <button class="btn" type="button" onclick={() => (remoteForm = { editing: null })}>Add B2 or S3 storage</button>
        <button class="btn quiet" type="button" disabled={looking || !view.rclone.installed} onclick={lookAgain}>{looking ? 'Refreshing…' : 'Refresh'}</button>
        {#if view.rclone.checkedAt}<span class="small muted">Checked {ago(view.rclone.checkedAt)}{view.rclone.version ? `, ${view.rclone.version}` : ''}</span>{/if}
      </div>
    </details>
  {/if}
{/if}

{#if form && settings && view}
  <MirrorForm
    editing={form.editing ? (pageEntry(form.editing) ?? null) : null}
    mirror={form.editing ? (mirrors.find((m) => m.name === form?.editing) ?? null) : null}
    rclone={view.rclone}
    {settings}
    remotes={[...pageRemotes.map((r) => r.name), ...rcloneRemotes]}
    {roots}
    onaddremote={() => (remoteForm = { editing: null })}
    onclose={() => (form = null)}
    onsaved={load}
  />
{/if}

{#if remoteForm && settings}
  <MirrorStorageForm editing={remoteForm.editing} providers={settings.s3Providers ?? []} onclose={() => (remoteForm = null)} onsaved={load} />
{/if}

{#if history}
<Modal kind="joblog" label={`History of cloud mirror ${history.name}`} onclose={() => (history = null)}>
  <div class="bar">
    <h2>{history.name}</h2>
    <div class="spacer"></div>
    <button class="btn quiet" type="button" onclick={() => (history = null)}>Close</button>
  </div>
  <div class="body">
    {#if history.runs.length}
      <table class="history">
        <thead><tr><th>Started</th><th>What</th><th>Result</th><th>Took</th><th></th></tr></thead>
        <tbody>
          {#each history.runs as r (r.started + r.kind)}
            <tr>
              <td>{whenShort(r.started)}</td>
              <td>{r.kind === 'check' ? 'Dry run' : 'Run'}{r.trigger === 'manual' ? ', manual' : r.trigger === 'catch-up' ? ', catch-up' : ''}</td>
              <td><span class="state {outcomeTone[r.outcome] ?? 'unknown'}">{outcomeWords[r.outcome] ?? r.outcome}</span></td>
              <td>{r.finished ? took(r.durationSeconds) : ''}</td>
              <td class="muted">{r.result}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {:else}
      <p class="muted">Nothing has run yet.</p>
    {/if}
    <div class="logpick">
      <button class="btn quiet" type="button" aria-pressed={history.which === 'run'} onclick={() => showLog('run')}>Last run</button>
      <button class="btn quiet" type="button" aria-pressed={history.which === 'check'} onclick={() => showLog('check')}>Last dry run</button>
    </div>
    {#if !history.log}
      <p class="muted">Reading the log…</p>
    {:else if !history.log.text}
      <p class="muted">No log yet.</p>
    {:else}
      {#if history.log.truncated}<p class="muted small">Showing the end of the log.</p>{/if}
      <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
      <pre class="logtext" tabindex="0" aria-label="Log">{history.log.text}</pre>
    {/if}
  </div>
</Modal>
{/if}
