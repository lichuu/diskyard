<script lang="ts">
  // Adding or changing a backup set on the page (admins only), in steps.
  // A backup diskyard runs (a restic job) asks where it goes, what it backs
  // up, when, and how it is checked; one diskyard only watches asks where it
  // is. Passwords and keys are typed here and sent once: the server never
  // sends them back, only whether each is set. Commands to run before and
  // after, an exclude file, LVM and folders on other machines are set in the
  // config file only.
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { fail, toast } from '../lib/store.svelte';
  import type { BackupJobInput, BackupSetting, BackupTest, ScheduleInput } from '../lib/types';
  import Field from './Field.svelte';
  import FolderPicker from './FolderPicker.svelte';
  import Modal from './Modal.svelte';

  let { editing, runs, roots, onclose, onsaved }: {
    editing: BackupSetting | null;
    runs: boolean;
    roots: string[];
    onclose: () => void;
    onsaved: () => void;
  } = $props();

  const kinds: Record<string, string> = { restic: 'restic', borg: 'Borg', pbs: 'Proxmox Backup Server', kopia: 'Kopia' };
  const dayNames: [string, string][] = [['mon', 'Mon'], ['tue', 'Tue'], ['wed', 'Wed'], ['thu', 'Thu'], ['fri', 'Fri'], ['sat', 'Sat'], ['sun', 'Sun']];
  const isNew = untrack(() => !editing);
  const job = untrack(() => (editing ? !!editing.job : runs));

  // ---- what is being edited ----

  const e0 = untrack(() => editing);
  const j0 = e0?.job;
  let b = $state({
    name: e0?.name ?? '',
    kind: (e0?.kind ?? 'restic') as string,
    repository: e0?.repository ?? '',
    maxAge: e0?.maxAgeHours ? String(e0.maxAgeHours) : '',
    namespace: e0?.namespace ?? '',
    host: e0?.host ?? '',
    backupId: e0?.backupId ?? '',
  });
  type Sched = { at: string; mode: 'daily' | 'days' | 'monthly'; days: string[]; dayOfMonth: string };
  const schedOf = (s: ScheduleInput | undefined, at: string): Sched => ({
    at: s?.at || at,
    mode: s?.dayOfMonth ? 'monthly' : s?.days?.length ? 'days' : 'daily',
    days: s?.days?.length ? [...s.days] : ['sun'],
    dayOfMonth: String(s?.dayOfMonth || 1),
  });
  let j = $state({
    schedule: schedOf(j0?.schedule, '02:00'),
    sources: (j0?.sources?.length ? j0.sources.map((s) => ({ ...s })) : [{ path: '', requireContent: true }]),
    excludes: (j0?.excludes ?? []).join('\n'),
    tags: (j0?.tags ?? []).join(', '),
    jobHost: j0?.host ?? '',
    limit: j0?.limitUploadKiB ? String(j0.limitUploadKiB) : '',
    keep: j0?.retention
      ? { last: j0.retention.keepLast, daily: j0.retention.keepDaily, weekly: j0.retention.keepWeekly, monthly: j0.retention.keepMonthly, yearly: j0.retention.keepYearly }
      : { last: 0, daily: 7, weekly: 4, monthly: 12, yearly: 0 },
    retain: j0 ? !!j0.retention : true,
    pruneOn: j0?.retention?.pruneOn ?? 'sun',
    maxUnused: j0?.retention?.maxUnused ?? '',
    verify: j0 ? !!j0.verify : true,
    verifySchedule: schedOf(j0?.verify?.schedule, '12:00'),
    readData: j0?.verify?.readDataSubset ?? '',
    restoreSample: j0?.verify?.restoreSample ?? true,
    heartbeat: j0?.heartbeat?.kind ?? '',
    endpoint: j0?.heartbeat?.endpoint ?? '',
    verifyEndpoint: j0?.heartbeat?.verifyEndpoint ?? '',
  });
  // A new job tests its repository once a month.
  if (isNew) j.verifySchedule.mode = 'monthly';

  // ---- secrets ----

  const have: Record<string, boolean> = untrack(() => ({ ...(editing?.secrets ?? {}) }));
  let typed = $state<Record<string, string>>({});
  let replacing = $state<Record<string, boolean>>({});

  type Secret = { id: string; title: string; optional?: boolean; hint?: string };
  const repoSecrets = $derived.by((): Secret[] => {
    const r = b.repository.trim();
    const pw: Secret = b.kind === 'borg'
      ? { id: 'password', title: 'Passphrase', optional: true, hint: 'Leave empty for a repository made without encryption.' }
      : b.kind === 'pbs'
        ? { id: 'password', title: 'Password or API token secret' }
        : { id: 'password', title: 'Repository password' };
    const out = [pw];
    if (b.kind === 'restic') {
      if (r.startsWith('s3:')) out.push({ id: 'awsAccessKeyId', title: 'Access key ID' }, { id: 'awsSecretAccessKey', title: 'Secret access key' });
      if (r.startsWith('b2:')) out.push({ id: 'b2AccountId', title: 'B2 key ID' }, { id: 'b2AccountKey', title: 'B2 application key' });
      if (r.startsWith('azure:')) out.push({ id: 'azureAccountName', title: 'Azure account name' }, { id: 'azureAccountKey', title: 'Azure account key' });
      if (r.startsWith('rest:')) out.push({ id: 'restUser', title: 'REST server user', optional: true }, { id: 'restPassword', title: 'REST server password', optional: true });
    }
    if (b.kind === 'pbs') out.push({ id: 'pbsFingerprint', title: 'Server fingerprint', optional: true, hint: 'Needed when the server’s certificate is its own, not from a known authority.' });
    return out;
  });
  const beatSecrets = $derived.by((): Secret[] => {
    if (!job || !j.heartbeat) return [];
    if (j.heartbeat === 'gatus') return [{ id: 'heartbeatUrl', title: 'Gatus URL', hint: 'Gatus’s own address.' }, { id: 'heartbeatToken', title: 'Gatus token' }];
    return [
      { id: 'heartbeatUrl', title: j.heartbeat === 'healthchecks' ? 'Ping URL' : 'Push URL', hint: 'Reported after each backup.' },
      { id: 'heartbeatVerifyUrl', title: 'Test URL', optional: true, hint: 'Reported after each scheduled test; leave empty for none.' },
    ];
  });

  const repoHint: Record<string, string> = {
    restic: 'A folder on this server, or sftp:user@host:/path, rest:https://…, s3:…, b2:… or azure:….',
    borg: 'A folder on this server, ssh://user@host/path or user@host:path.',
    pbs: 'user@realm@host:datastore, or user@realm!token@host:port:datastore.',
    kopia: 'The config file “kopia repository connect --config-file” wrote, such as /etc/kopia/nas.config.',
  };
  const repoPlaceholder: Record<string, string> = {
    restic: '/mnt/backup/restic', borg: '/mnt/backup/borg', pbs: 'backup@pbs@pbs.example.com:store', kopia: '/etc/kopia/nas.config',
  };

  // ---- steps ----

  const steps = job ? ['Where it goes', 'What it backs up', 'When', 'Checks'] : ['Where it is'];
  let step = $state(0);
  let error = $state('');
  let saving = $state(false);
  let tested = $state<BackupTest | 'testing' | null>(null);
  let picking = $state<number | null>(null);

  const list = (s: string) => s.split(/\n/).map((x) => x.trim()).filter(Boolean);
  const num = (s: string) => (s.trim() ? Number(s.trim()) : 0);
  const sched = (s: Sched): ScheduleInput => ({
    at: s.at.trim(), days: s.mode === 'days' ? s.days : [], dayOfMonth: s.mode === 'monthly' ? num(s.dayOfMonth) : 0,
  });

  function body() {
    const secrets: Record<string, string> = {};
    for (const s of [...repoSecrets, ...beatSecrets]) {
      if ((!have[s.id] || replacing[s.id]) && typed[s.id]) secrets[s.id] = typed[s.id];
    }
    let jobBody: BackupJobInput | null = null;
    if (job) {
      jobBody = {
        schedule: sched(j.schedule),
        host: j.jobHost.trim(),
        tags: j.tags.split(/[,\s]+/).filter(Boolean),
        sources: j.sources.filter((s) => s.path.trim()).map((s) => ({ path: s.path.trim(), requireContent: s.requireContent })),
        excludes: list(j.excludes),
        limitUploadKiB: num(j.limit),
        retention: j.retain
          ? { keepLast: j.keep.last || 0, keepDaily: j.keep.daily || 0, keepWeekly: j.keep.weekly || 0, keepMonthly: j.keep.monthly || 0, keepYearly: j.keep.yearly || 0, pruneOn: j.pruneOn, maxUnused: j.maxUnused.trim() }
          : null,
        verify: j.verify ? { schedule: sched(j.verifySchedule), readDataSubset: j.readData.trim(), restoreSample: j.restoreSample, sampleUnder: [] } : null,
        heartbeat: j.heartbeat ? { kind: j.heartbeat, endpoint: j.endpoint.trim(), verifyEndpoint: j.verifyEndpoint.trim() } : null,
      };
    }
    return {
      name: b.name.trim(), kind: job ? 'restic' : b.kind, repository: b.repository.trim(), maxAgeHours: num(b.maxAge),
      namespace: b.kind === 'pbs' ? b.namespace.trim() : '', host: b.kind === 'restic' || b.kind === 'kopia' ? b.host.trim() : '',
      backupId: b.kind === 'pbs' ? b.backupId.trim() : '', secrets, job: jobBody,
    };
  }

  function stepError(): string {
    if (step === 0) {
      if (!b.name.trim()) return 'Type a name for the backup.';
      if (!b.repository.trim()) return 'Type where the backup is kept.';
    }
    if (job && step === 1 && !j.sources.some((s) => s.path.trim())) return 'Add at least one folder to back up.';
    return '';
  }

  function next() {
    error = stepError();
    if (!error) step++;
  }

  async function test() {
    error = stepError();
    if (error) return;
    tested = 'testing';
    try {
      tested = await api<BackupTest>('POST', isNew ? 'settings/backups/test' : `settings/backups/${encodeURIComponent(editing!.name)}/test`, body());
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
        return;
      }
      tested = { ok: false, state: '', summary: '', error: a.message };
    }
  }

  async function save(e: SubmitEvent) {
    e.preventDefault();
    if (job && step < steps.length - 1 && isNew) {
      next();
      return;
    }
    error = '';
    saving = true;
    try {
      const saved = isNew
        ? await api<BackupSetting>('POST', 'settings/backups', body())
        : await api<BackupSetting>('PUT', `settings/backups/${encodeURIComponent(editing!.name)}`, body());
      toast(isNew ? `Added ${saved.name}${job ? '; its first run is at its next scheduled time' : '; checking it now'}` : `Saved ${saved.name}`);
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

  const title = isNew ? (job ? 'Add a backup diskyard runs' : 'Watch a backup') : `Edit ${untrack(() => editing!.name)}`;
</script>

{#snippet secretField(s: Secret)}
  {#if have[s.id] && !replacing[s.id]}
    <div class="field setsecret">
      <span>{s.title}</span>
      <div class="row"><span class="muted">Set</span><button class="btn quiet" type="button" aria-label={`Replace ${s.title.toLowerCase()}`} onclick={() => (replacing[s.id] = true)}>Replace</button></div>
    </div>
  {:else}
    <label class="field"><span>{s.title}</span>
      <input type="password" bind:value={typed[s.id]} autocomplete="new-password" spellcheck="false" />
      {#if s.hint || s.optional}<span class="hint">{[s.optional ? 'Optional.' : '', s.hint ?? ''].filter(Boolean).join(' ')}</span>{/if}
    </label>
  {/if}
{/snippet}

{#snippet schedule(s: Sched, label: string)}
  <fieldset class="sched">
    <legend>{label}</legend>
    <div class="pair">
      <label class="field"><span>At</span><input type="time" bind:value={s.at} aria-label={`${label}: time of day`} /></label>
      <label class="field"><span>On</span>
        <select bind:value={s.mode} aria-label={`${label}: which days`}>
          <option value="daily">Every day</option>
          <option value="days">Some days of the week</option>
          <option value="monthly">One day a month</option>
        </select>
      </label>
    </div>
    {#if s.mode === 'days'}
      <div class="daypick" role="group" aria-label={`${label}: days`}>
        {#each dayNames as [d, n] (d)}
          <label class="check"><input type="checkbox" checked={s.days.includes(d)} onchange={(ev) => (s.days = (ev.currentTarget as HTMLInputElement).checked ? [...s.days, d] : s.days.filter((x) => x !== d))} /> {n}</label>
        {/each}
      </div>
    {:else if s.mode === 'monthly'}
      <Field label="Day of the month" bind:value={s.dayOfMonth} hint="1 to 28." inputmode="numeric" maxlength={2} />
    {/if}
  </fieldset>
{/snippet}

<Modal kind="confirm" label={title} {onclose}>
  <form class="settings-form backup-form" onsubmit={save} novalidate>
    <h2>{title}</h2>
    {#if steps.length > 1}
      <ol class="stepper" aria-label="Steps">
        {#each steps as s, i (s)}
          <li>
            <button type="button" class="btn quiet" aria-current={i === step ? 'step' : undefined} disabled={isNew && i > step} onclick={() => { error = ''; step = i; }}>
              <span class="num" aria-hidden="true">{i + 1}</span> {s}
            </button>
          </li>
        {/each}
      </ol>
    {/if}

    {#if step === 0}
      {#if !job}
        <label class="field"><span>Kind</span>
          <select bind:value={b.kind} aria-label="Kind" disabled={!isNew}>
            {#each Object.entries(kinds) as [k, n] (k)}<option value={k}>{n}</option>{/each}
          </select>
        </label>
      {/if}
      <Field label="Name" bind:value={b.name} hint={isNew ? 'Letters, digits, dots, dashes and underscores. It cannot be changed later.' : 'A backup’s name cannot be changed.'} maxlength={63} readonly={!isNew} required />
      <Field label={b.kind === 'kopia' ? 'Kopia config file' : 'Repository'} bind:value={b.repository} placeholder={repoPlaceholder[job ? 'restic' : b.kind]} hint={repoHint[job ? 'restic' : b.kind]} required />
      {#each repoSecrets as s (s.id)}{@render secretField(s)}{/each}
      {#if !isNew && editing && b.repository.trim() !== editing.repository}
        <p class="hint">The repository changed, so its password and keys must be typed again.</p>
      {/if}
      {#if !job}
        {#if b.kind === 'pbs'}
          <div class="pair">
            <Field label="Namespace" bind:value={b.namespace} hint="Optional." />
            <Field label="Backup group" bind:value={b.backupId} placeholder="host/nas" hint="Optional: count only this group." />
          </div>
        {:else if b.kind === 'restic' || b.kind === 'kopia'}
          <Field label="Only from host" bind:value={b.host} hint="Optional: count only snapshots taken on this host." />
        {/if}
        <Field label="Out of date after" bind:value={b.maxAge} placeholder="36" hint="Hours without a new snapshot. Empty: 36." inputmode="numeric" maxlength={5} />
      {/if}
      <div class="testrow">
        <button class="btn" type="button" disabled={tested === 'testing'} onclick={test}>{tested === 'testing' ? 'Reading the repository…' : 'Test'}</button>
        {#if tested && tested !== 'testing'}
          <p class={tested.ok ? 'small muted' : 'small bad'} role="status">{tested.ok ? `It could be read. ${tested.summary}` : tested.state ? `It could not be read. ${tested.error || tested.summary}` : tested.error}</p>
        {:else}
          <p class="small muted">Reads the repository the way the status check does. Nothing is saved.</p>
        {/if}
      </div>
    {:else if step === 1}
      <p class="small muted">Folders on this server inside {roots.join(', ') || 'the share roots'}. Folders on other machines and LVM snapshots are set in the config file.</p>
      {#each j.sources as s, i (i)}
        <div class="source">
          <label class="field"><span>Folder {i + 1}</span>
            <input type="text" bind:value={s.path} spellcheck="false" autocomplete="off" placeholder={roots[0] ? `${roots[0]}/…` : '/srv/…'} />
          </label>
          <div class="acts">
            <button class="btn" type="button" onclick={() => (picking = i)} aria-label={`Choose folder ${i + 1}`}>Choose…</button>
            {#if j.sources.length > 1}<button class="btn quiet" type="button" onclick={() => (j.sources = j.sources.filter((_, k) => k !== i))} aria-label={`Remove folder ${i + 1}`}>Remove</button>{/if}
          </div>
          <label class="check"><input type="checkbox" bind:checked={s.requireContent} /> Fail if it is empty or does not answer</label>
        </div>
      {/each}
      <div class="addrow"><button class="btn" type="button" onclick={() => (j.sources = [...j.sources, { path: '', requireContent: true }])}>Add a folder</button></div>
      <label class="field"><span>Leave out</span>
        <textarea bind:value={j.excludes} rows="3" spellcheck="false" placeholder="*.tmp"></textarea>
        <span class="hint">Optional. One pattern per line, as restic’s --exclude reads it.</span>
      </label>
    {:else if step === 2}
      {@render schedule(j.schedule, 'Back up')}
      <label class="check"><input type="checkbox" bind:checked={j.retain} /> Forget old snapshots</label>
      {#if j.retain}
        <div class="keepgrid">
          <label class="field"><span>Last</span><input type="number" min="0" bind:value={j.keep.last} aria-label="Keep the last" /></label>
          <label class="field"><span>Daily</span><input type="number" min="0" bind:value={j.keep.daily} aria-label="Keep daily" /></label>
          <label class="field"><span>Weekly</span><input type="number" min="0" bind:value={j.keep.weekly} aria-label="Keep weekly" /></label>
          <label class="field"><span>Monthly</span><input type="number" min="0" bind:value={j.keep.monthly} aria-label="Keep monthly" /></label>
          <label class="field"><span>Yearly</span><input type="number" min="0" bind:value={j.keep.yearly} aria-label="Keep yearly" /></label>
        </div>
        <label class="field"><span>Free the space</span>
          <select bind:value={j.pruneOn} aria-label="When to free the space">
            <option value="">Never</option>
            <option value="daily">After every run</option>
            {#each dayNames as [d] (d)}<option value={d}>On {({ mon: 'Mondays', tue: 'Tuesdays', wed: 'Wednesdays', thu: 'Thursdays', fri: 'Fridays', sat: 'Saturdays', sun: 'Sundays' } as Record<string, string>)[d]}</option>{/each}
          </select>
          <span class="hint">Pruning frees what forgotten snapshots held. It is slow, so once a week is usual.</span>
        </label>
      {/if}
    {:else}
      <label class="check"><input type="checkbox" bind:checked={j.verify} /> Test the repository on a schedule</label>
      {#if j.verify}
        {@render schedule(j.verifySchedule, 'Test')}
        <Field label="Read back" bind:value={j.readData} placeholder="5%" hint="Optional: how much of the data to read back each time, such as 5% or 500M. Empty checks the structure only." />
        <label class="check"><input type="checkbox" bind:checked={j.restoreSample} /> Restore one file and check it</label>
      {/if}
      <label class="field"><span>Report each run to</span>
        <select bind:value={j.heartbeat} aria-label="Report each run to">
          <option value="">Nowhere</option>
          <option value="healthchecks">Healthchecks</option>
          <option value="uptime-kuma">Uptime Kuma</option>
          <option value="gatus">Gatus</option>
        </select>
      </label>
      {#each beatSecrets as s (s.id)}{@render secretField(s)}{/each}
      {#if j.heartbeat === 'gatus'}
        <div class="pair">
          <Field label="Endpoint key" bind:value={j.endpoint} placeholder="backups_nightly" />
          <Field label="Test endpoint key" bind:value={j.verifyEndpoint} hint="Optional." />
        </div>
      {/if}
      <details class="more">
        <summary>More</summary>
        <Field label="Out of date after" bind:value={b.maxAge} placeholder="36" hint="Hours without a new snapshot. Empty: 36." inputmode="numeric" maxlength={5} />
        <Field label="Upload limit" bind:value={j.limit} hint="Optional, in KiB per second." inputmode="numeric" maxlength={9} />
        <div class="pair">
          <Field label="Host name" bind:value={j.jobHost} hint="Optional: restic’s --host." />
          <Field label="Tags" bind:value={j.tags} hint="Optional, separated by commas." />
        </div>
      </details>
      <p class="small muted">Commands to run before and after a backup are set in the config file only.</p>
    {/if}

    <p class="error" role="alert">{error}</p>
    <div class="foot">
      {#if step > 0}<button class="btn" type="button" onclick={() => { error = ''; step--; }}>Back</button>{/if}
      <div class="spacer"></div>
      <button class="btn" type="button" onclick={onclose}>Cancel</button>
      {#if isNew && step < steps.length - 1}
        <button class="btn primary" type="submit">Next</button>
      {:else}
        <button class="btn primary" type="submit" disabled={saving}>{saving ? 'Saving…' : isNew ? 'Add backup' : 'Save'}</button>
      {/if}
    </div>
  </form>
</Modal>

{#if picking != null}
  <FolderPicker start={j.sources[picking]?.path || roots[0] || ''} {roots} onpick={(p) => { if (picking != null) j.sources[picking].path = p; picking = null; }} onclose={() => (picking = null)} />
{/if}
