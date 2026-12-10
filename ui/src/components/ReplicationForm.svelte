<script lang="ts">
  // Setting up or changing the replication of one share (admins only), in
  // three steps: what goes where, when, and what to do on the copy's
  // server first. That last step shows diskyard's public key and the exact
  // commands to run there, and asks the person to check the server's host
  // key before diskyard trusts it. A key that changed is never accepted on
  // its own: the person has to trust the new one here.
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { confirm, fail, toast } from '../lib/store.svelte';
  import type { HostScan, Replication, ReplicationInput, ReplicationSetup, ScheduleInput, Volume } from '../lib/types';
  import Field from './Field.svelte';
  import Modal from './Modal.svelte';

  let { editing, taken, onclose, onsaved }: {
    editing: Replication | null;
    taken: string[];
    onclose: () => void;
    onsaved: () => void;
  } = $props();

  const e0 = untrack(() => editing);
  const isNew = !e0;
  const dayNames: [string, string][] = [['mon', 'Mon'], ['tue', 'Tue'], ['wed', 'Wed'], ['thu', 'Thu'], ['fri', 'Fri'], ['sat', 'Sat'], ['sun', 'Sun']];

  // ---- the shares that can have a copy ----
  let volumes = $state<Volume[] | null>(null);
  let volumesError = $state('');
  async function loadVolumes() {
    try {
      volumes = (await api<{ volumes: Volume[] | null }>('GET', 'volumes?refresh=1')).volumes ?? [];
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else volumesError = a.message;
    }
  }
  loadVolumes();
  const takenNow = untrack(() => taken);
  const choosable = $derived((volumes ?? []).filter((v) => v.kind !== 'directory' && !takenNow.includes(v.share)));
  const plain = $derived((volumes ?? []).filter((v) => v.kind === 'directory'));

  // ---- what is being edited ----
  type Sched = { at: string; mode: 'daily' | 'days' | 'monthly'; days: string[]; dayOfMonth: string };
  const s0 = e0?.schedule;
  let f = $state({
    share: e0?.share ?? '',
    remote: e0 ? !!e0.target.host : true,
    host: e0?.target.host ?? '',
    port: e0?.target.port ? String(e0.target.port) : '',
    user: e0?.target.user ?? '',
    place: e0?.target.dataset || e0?.target.path || '',
    own: !!s0?.own,
    schedule: {
      at: s0?.own ? s0.at : '03:00',
      mode: s0?.dayOfMonth ? 'monthly' : s0?.days?.length ? 'days' : 'daily',
      days: s0?.days?.length ? [...s0.days] : ['sun'],
      dayOfMonth: String(s0?.dayOfMonth || 1),
    } as Sched,
    limit: e0?.limitKiB ? String(e0.limitKiB) : '',
    prune: !!e0?.keep,
    keep: e0?.keep ? { ...e0.keep } : { frequent: 0, hourly: 24, daily: 14, weekly: 8, monthly: 12 },
  });

  const vol = $derived((volumes ?? []).find((v) => v.share === f.share) ?? null);
  const kind = $derived<'zfs' | 'btrfs' | ''>(vol ? (vol.kind === 'subvolume' ? 'btrfs' : vol.kind === 'dataset' ? 'zfs' : '') : (e0?.kind ?? ''));
  // A Btrfs copy on another server is received by root: btrfs receive needs it.
  const userShown = $derived(f.user || (kind === 'btrfs' ? 'root' : 'diskyard'));

  const num = (s: string) => (s.trim() ? Number(s.trim()) : 0);
  function body(): ReplicationInput {
    const s = f.schedule;
    const sched: ScheduleInput | null = f.own
      ? { at: s.at.trim(), days: s.mode === 'days' ? s.days : [], dayOfMonth: s.mode === 'monthly' ? num(s.dayOfMonth) : 0 }
      : null;
    const place = f.place.trim();
    return {
      share: f.share,
      target: f.remote
        ? { host: f.host.trim(), port: num(f.port), user: userShown.trim(), ...(kind === 'btrfs' ? { path: place } : { dataset: place }) }
        : kind === 'btrfs' ? { path: place } : { dataset: place },
      schedule: sched,
      limitKiB: num(f.limit),
      keep: f.prune ? { ...f.keep } : null,
    };
  }

  // ---- steps ----
  const steps = ['What and where', 'When', 'Set it up there'];
  let step = $state(0);
  let error = $state('');
  let saving = $state(false);

  function stepError(): string {
    if (step === 0) {
      if (!f.share) return 'Choose the share to replicate.';
      if (f.remote && !f.host.trim()) return 'Type the server the copy goes to.';
      if (!f.place.trim()) return kind === 'btrfs' ? 'Type the folder the copy goes in.' : 'Type the dataset the copy goes to.';
    }
    if (step === 1 && f.own && !f.schedule.at) return 'Choose the time it runs.';
    return '';
  }

  function go(to: number) {
    error = '';
    if (to > step) {
      error = stepError();
      if (error) return;
    }
    step = to;
    if (step === 2) prepare();
  }

  // ---- the far side ----
  let setup = $state<ReplicationSetup | null>(null);
  let setupError = $state('');
  let scan = $state<HostScan | 'reading' | null>(null);
  let scanError = $state('');
  let tested = $state<{ ok: boolean; message: string } | 'testing' | null>(null);

  async function prepare() {
    setup = null;
    setupError = '';
    tested = null;
    try {
      setup = await api<ReplicationSetup>('POST', 'settings/replications/setup', body());
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
        return;
      }
      setupError = a.message;
    }
    if (f.remote && !setupError) look();
  }

  async function look() {
    scan = 'reading';
    scanError = '';
    try {
      scan = await api<HostScan>('POST', 'settings/replications/scan', { host: f.host.trim(), port: num(f.port) });
    } catch (err) {
      scan = null;
      scanError = asApiError(err).message;
    }
  }

  // The key diskyard would trust: ed25519 when the server offers it.
  const offered = $derived(scan && scan !== 'reading' ? (scan.keys ?? []) : []);
  const pick = $derived(offered.find((k) => k.type === 'ssh-ed25519') ?? offered[0] ?? null);

  async function trust() {
    if (!pick || !scan || scan === 'reading') return;
    if (scan.changed) {
      const ok = await confirm(
        `Trust the new key of ${scan.host}?`,
        `The key ${scan.host} offers now is not the one diskyard trusted. That happens when the server was reinstalled, and also when something else answers in its place. Trust it only once you have checked the fingerprint on the server itself.`,
        'Trust the new key',
      );
      if (!ok) return;
    }
    try {
      scan = await api<HostScan>('POST', 'settings/replications/trust', { host: scan.host, port: scan.port, fingerprint: pick.fingerprint });
      toast(`diskyard trusts ${scan.host} now`);
    } catch (err) {
      fail(err);
    }
  }

  async function test() {
    tested = 'testing';
    try {
      tested = await api<{ ok: boolean; message: string }>('POST', 'settings/replications/test', body());
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
        return;
      }
      tested = { ok: false, message: a.message };
    }
  }

  let copied = $state('');
  async function copy(text: string) {
    try {
      await navigator.clipboard.writeText(text);
      copied = text;
      setTimeout(() => (copied = copied === text ? '' : copied), 2000);
    } catch {
      toast('The browser would not copy it: select the text and copy it by hand.', true);
    }
  }

  async function save(ev: SubmitEvent) {
    ev.preventDefault();
    if (isNew && step < steps.length - 1) {
      go(step + 1);
      return;
    }
    error = '';
    saving = true;
    try {
      if (isNew) await api('POST', 'settings/replications', body());
      else await api('PUT', `settings/replications/${encodeURIComponent(f.share)}`, body());
      toast(isNew ? `${f.share} is replicated now; the first run sends everything` : `Saved the replication of ${f.share}`);
      onsaved();
      onclose();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else error = a.message;
    }
    saving = false;
  }

  const title = isNew ? 'Replicate a share' : `Edit the replication of ${untrack(() => e0!.share)}`;
</script>

<Modal kind="confirm" label={title} {onclose}>
  <form class="settings-form backup-form repl-form" onsubmit={save} novalidate>
    <h2>{title}</h2>
    <ol class="stepper" aria-label="Steps">
      {#each steps as s, i (s)}
        <li>
          <button type="button" class="btn quiet" aria-current={i === step ? 'step' : undefined} disabled={isNew && i > step} onclick={() => go(i)}>
            <span class="num" aria-hidden="true">{i + 1}</span> {s}
          </button>
        </li>
      {/each}
    </ol>

    {#if step === 0}
      {#if isNew}
        {#if volumesError}
          <p class="error">The shares could not be read: {volumesError}</p>
        {:else if !volumes}
          <p class="muted">Reading the shares…</p>
        {:else}
          <label class="field"><span>Share</span>
            <select bind:value={f.share} aria-label="Share">
              <option value="" disabled>Choose a share</option>
              {#each choosable as v (v.share)}<option value={v.share}>{v.share} ({v.kind === 'dataset' ? `ZFS ${v.dataset}` : 'Btrfs subvolume'})</option>{/each}
            </select>
            {#if !choosable.length}<span class="hint">No share can be replicated: {takenNow.length ? 'each one that can is already, or ' : ''}none is a ZFS dataset or Btrfs subvolume of its own.</span>{/if}
          </label>
          {#if plain.length}
            <p class="small muted">{plain.map((v) => v.share).join(', ')} {plain.length === 1 ? 'is a plain folder' : 'are plain folders'}, with no snapshots to send, so {plain.length === 1 ? 'it cannot' : 'they cannot'} be replicated. Keep a copy elsewhere with a backup instead.</p>
          {/if}
        {/if}
      {:else}
        <Field label="Share" value={f.share} readonly hint="To replicate another share, add a replication of it." />
      {/if}

      <fieldset class="where-to">
        <legend>The copy goes to</legend>
        <label class="check"><input type="radio" name="where" checked={f.remote} onchange={() => (f.remote = true)} /> Another server, over SSH</label>
        <label class="check"><input type="radio" name="where" checked={!f.remote} onchange={() => (f.remote = false)} /> Another pool or disk on this server</label>
      </fieldset>
      {#if f.remote}
        <div class="pair">
          <Field label="Server" bind:value={f.host} placeholder="backup.example.com" hint="Its name or address." required />
          <Field label="SSH port" bind:value={f.port} placeholder="22" inputmode="numeric" maxlength={5} />
        </div>
        <Field label="User there" bind:value={f.user} placeholder={kind === 'btrfs' ? 'root' : 'diskyard'} hint={kind === 'btrfs' ? 'btrfs receive needs root, so this is root.' : 'An account of its own, made in the last step. Empty: diskyard.'} />
      {/if}
      {#if kind === 'btrfs'}
        <Field label={f.remote ? 'Folder there' : 'Folder'} bind:value={f.place} placeholder={`/mnt/copies/${f.share || 'media'}`} hint="A Btrfs subvolume the snapshots are received into." required />
      {:else}
        <Field label={f.remote ? 'Dataset there' : 'Dataset'} bind:value={f.place} placeholder={`tank/copies/${f.share || 'media'}`} hint="The first run makes it. The dataset above it must exist." required />
      {/if}
    {:else if step === 1}
      <fieldset class="where-to">
        <legend>It runs</legend>
        <label class="check"><input type="radio" name="when" checked={!f.own} onchange={() => (f.own = false)} /> After each scheduled snapshot of {f.share}</label>
        <label class="check"><input type="radio" name="when" checked={f.own} onchange={() => (f.own = true)} /> At a time of its own</label>
      </fieldset>
      <p class="small muted">
        {f.own ? 'Each run sends every snapshot taken since the last one.' : 'The copy is then at most one snapshot behind.'}
        If {f.share} has no snapshot schedule, {f.own ? '' : 'it runs daily at 03:00 instead, and '}each run takes a snapshot to send, removed again once a newer one is on the copy.
      </p>
      {#if f.own}
        <fieldset class="sched">
          <legend>Replicate</legend>
          <div class="pair">
            <label class="field"><span>At</span><input type="time" bind:value={f.schedule.at} aria-label="Replicate: time of day" /></label>
            <label class="field"><span>On</span>
              <select bind:value={f.schedule.mode} aria-label="Replicate: which days">
                <option value="daily">Every day</option>
                <option value="days">Some days of the week</option>
                <option value="monthly">One day a month</option>
              </select>
            </label>
          </div>
          {#if f.schedule.mode === 'days'}
            <div class="daypick" role="group" aria-label="Replicate: days">
              {#each dayNames as [d, n] (d)}
                <label class="check"><input type="checkbox" checked={f.schedule.days.includes(d)} onchange={(e) => (f.schedule.days = (e.currentTarget as HTMLInputElement).checked ? [...f.schedule.days, d] : f.schedule.days.filter((x) => x !== d))} /> {n}</label>
              {/each}
            </div>
          {:else if f.schedule.mode === 'monthly'}
            <Field label="Day of the month" bind:value={f.schedule.dayOfMonth} hint="1 to 28." inputmode="numeric" maxlength={2} />
          {/if}
        </fieldset>
      {/if}
      <label class="check"><input type="checkbox" bind:checked={f.prune} /> Remove old snapshots from the copy</label>
      {#if f.prune}
        <div class="keepgrid">
          <label class="field"><span>15 minutes</span><input type="number" min="0" bind:value={f.keep.frequent} aria-label="Keep of every 15 minutes" /></label>
          <label class="field"><span>Hourly</span><input type="number" min="0" bind:value={f.keep.hourly} aria-label="Keep hourly" /></label>
          <label class="field"><span>Daily</span><input type="number" min="0" bind:value={f.keep.daily} aria-label="Keep daily" /></label>
          <label class="field"><span>Weekly</span><input type="number" min="0" bind:value={f.keep.weekly} aria-label="Keep weekly" /></label>
          <label class="field"><span>Monthly</span><input type="number" min="0" bind:value={f.keep.monthly} aria-label="Keep monthly" /></label>
        </div>
        <p class="small muted">Only snapshots diskyard sent are removed, and never the newest one both sides have. {f.remote && kind === 'zfs' ? 'The account there also needs the destroy permission; the last step includes it.' : ''}</p>
      {:else}
        <p class="small muted">Everything sent stays on the copy until you remove it there.</p>
      {/if}
      <Field label="Speed limit" bind:value={f.limit} hint="Optional, in KiB a second." inputmode="numeric" maxlength={9} />
    {:else}
      {#if setupError}
        <p class="error" role="alert">{setupError}</p>
      {:else if !setup}
        <p class="muted">Working out the steps…</p>
      {:else}
        {#if setup.encrypted}
          <p class="small notice-line">{f.share} is encrypted, so it is sent as it is stored. The copy cannot be opened without {f.share}’s key, and the server there never sees the data.</p>
        {/if}
        {#if setup.steps?.length}
          <p class="small">{f.remote ? `On ${f.host.trim()}, as root:` : 'On this server, as root:'}</p>
          <ol class="replsteps">
            {#each setup.steps as s (s.command)}
              <li>
                <span>{s.text}</span>
                <div class="cmd">
                  <code>{s.command}</code>
                  <button class="btn quiet" type="button" onclick={() => copy(s.command)} aria-label={`Copy: ${s.text}`}>{copied === s.command ? 'Copied' : 'Copy'}</button>
                </div>
              </li>
            {/each}
          </ol>
        {/if}
        {#if setup.note}<p class="small muted">{setup.note}</p>{/if}

        {#if f.remote}
          <h3 class="small">Trust this server</h3>
          {#if scanError}
            <p class="small bad" role="status">{scanError}</p>
            <button class="btn" type="button" onclick={look}>Look again</button>
          {:else if !scan || scan === 'reading'}
            <p class="muted small">Asking {f.host.trim()} for its host key…</p>
          {:else if scan.trusted}
            <p class="small"><span class="state healthy">Trusted</span> diskyard knows {scan.host}’s host key, <code>{(scan.keys ?? []).find((k) => k.trusted)?.fingerprint}</code>.</p>
          {:else}
            {#if scan.changed}
              <div class="notice bad-notice" role="alert">
                <strong>{scan.host}’s host key has changed since diskyard trusted it.</strong>
                <span>Runs refuse to connect until you trust a key again. It was {(scan.trustedKeys ?? []).map((k) => k.fingerprint).join(', ')}. If you did not reinstall that server or change its keys, do not trust the new one: something else may be answering in its place.</span>
              </div>
            {/if}
            {#if pick}
              <p class="small">{scan.host} offers this {pick.type.replace(/^ssh-/, '')} key. Check it on the server itself with <code>ssh-keygen -lf /etc/ssh/ssh_host_{pick.type.replace(/^ssh-/, '').replace(/^ecdsa-sha2-nistp\d+$/, 'ecdsa')}_key.pub</code> before you trust it:</p>
              <p class="fingerprint"><code>{pick.fingerprint}</code></p>
              <button class={scan.changed ? 'btn danger' : 'btn'} type="button" onclick={trust}>{scan.changed ? 'Trust the new key' : 'Trust this server'}</button>
            {:else}
              <p class="small bad">{scan.host} offered no host key.</p>
            {/if}
          {/if}
        {/if}

        <div class="testrow">
          <button class="btn" type="button" disabled={tested === 'testing' || (f.remote && !(scan && scan !== 'reading' && scan.trusted))} onclick={test}>{tested === 'testing' ? 'Testing…' : f.remote ? 'Test the connection' : 'Check it'}</button>
          {#if tested && tested !== 'testing'}
            <p class={tested.ok ? 'small muted' : 'small bad'} role="status">{tested.message}</p>
          {:else}
            <p class="small muted">{f.remote ? 'Signs in as a run would and looks for the place the copy goes. Nothing is sent.' : 'Looks for the place the copy goes. Nothing is sent.'}</p>
          {/if}
        </div>
      {/if}
    {/if}

    <p class="error" role="alert">{error}</p>
    <div class="foot">
      {#if step > 0}<button class="btn" type="button" onclick={() => go(step - 1)}>Back</button>{/if}
      <div class="spacer"></div>
      <button class="btn" type="button" onclick={onclose}>Cancel</button>
      {#if isNew && step < steps.length - 1}
        <button class="btn primary" type="submit">Next</button>
      {:else}
        <button class="btn primary" type="submit" disabled={saving}>{saving ? 'Saving…' : isNew ? 'Replicate' : 'Save'}</button>
      {/if}
    </div>
  </form>
</Modal>
