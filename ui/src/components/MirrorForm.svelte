<script lang="ts">
  // Adding or changing a cloud mirror set on the page (admins only). A new
  // mirror is a copy. Switching a copy to a mirror, which deletes at the
  // destination, needs a check of what it would delete, for these settings,
  // read here and ticked before saving; the server holds the same rule.
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { fail, toast } from '../lib/store.svelte';
  import { ago, bytes } from '../lib/format';
  import type { MirrorInput, MirrorRecord, MirrorSettings, MirrorsView, MirrorView, ScheduleInput } from '../lib/types';
  import Field from './Field.svelte';
  import FolderPicker from './FolderPicker.svelte';
  import Modal from './Modal.svelte';

  let { editing, mirror, rclone, settings, remotes, roots, onaddremote, onclose, onsaved }: {
    editing: (MirrorInput & { shadowed: boolean }) | null;
    mirror: MirrorView | null;
    rclone: MirrorsView['rclone'];
    settings: MirrorSettings;
    remotes: string[];
    roots: string[];
    onaddremote: () => void;
    onclose: () => void;
    onsaved: () => void;
  } = $props();

  const dayNames: [string, string][] = [['mon', 'Mon'], ['tue', 'Tue'], ['wed', 'Wed'], ['thu', 'Thu'], ['fri', 'Fri'], ['sat', 'Sat'], ['sun', 'Sun']];
  const isNew = untrack(() => !editing);
  const e0 = untrack(() => editing);
  const colon = (e0?.destination ?? '').indexOf(':');
  const s0 = e0?.schedule;

  let m = $state({
    name: e0?.name ?? '',
    folder: e0?.folder ?? '',
    remote: colon > 0 ? e0!.destination.slice(0, colon) : untrack(() => remotes[0] ?? ''),
    path: colon > 0 ? e0!.destination.slice(colon + 1) : '',
    mode: (e0?.mode ?? 'copy') as 'copy' | 'mirror',
    at: s0?.at || '01:30',
    when: (s0?.dayOfMonth ? 'monthly' : s0?.days?.length ? 'days' : 'daily') as 'daily' | 'days' | 'monthly',
    days: s0?.days?.length ? [...s0.days] : ['sun'],
    dayOfMonth: String(s0?.dayOfMonth || 1),
    maxDelete: String(e0?.maxDelete ?? untrack(() => settings.defaultMaxDelete)),
    limit: e0?.limitUploadKiB ? String(e0.limitUploadKiB) : '',
    excludes: (e0?.excludes ?? []).join('\n'),
  });

  let error = $state('');
  let saving = $state(false);
  let picking = $state(false);

  const list = (s: string) => s.split(/\n/).map((x) => x.trim()).filter(Boolean);
  const num = (s: string) => (s.trim() ? Number(s.trim()) : 0);
  const destination = $derived(m.remote ? `${m.remote}:${m.path.trim()}` : '');

  function body(): MirrorInput {
    const schedule: ScheduleInput = { at: m.at.trim(), days: m.when === 'days' ? m.days : [], dayOfMonth: m.when === 'monthly' ? num(m.dayOfMonth) : 0 };
    return {
      name: m.name.trim(), folder: m.folder.trim(), destination, mode: m.mode, schedule,
      maxDelete: m.mode === 'mirror' && m.maxDelete.trim() ? num(m.maxDelete) : null,
      limitUploadKiB: num(m.limit), excludes: list(m.excludes),
    };
  }

  // ---- switching a copy to a mirror ----

  const switching = $derived(!isNew && e0?.mode === 'copy' && m.mode === 'mirror');
  // What decides what a mirror deletes: a check of the old settings, as a
  // mirror, is good for the new ones only if none of these changed.
  const sameWhat = $derived(
    !!e0 && m.folder.trim() === e0.folder && destination === e0.destination && list(m.excludes).join('\n') === (e0.excludes ?? []).join('\n'),
  );
  let check = $state<MirrorRecord | null>(untrack(() => (mirror?.checkCurrent && mirror.lastCheck?.mode === 'mirror' ? mirror.lastCheck : null)));
  let checking = $state(false);
  let checkError = $state('');
  let seen = $state(false);

  async function runCheck() {
    checking = true;
    checkError = '';
    check = null;
    seen = false;
    try {
      await api('POST', `mirrors/${encodeURIComponent(e0!.name)}/check`, { mode: 'mirror' });
      for (;;) {
        await new Promise((r) => setTimeout(r, 1500));
        const v = await api<MirrorsView>('GET', 'mirrors');
        const mv = v.mirrors?.find((x) => x.name === e0!.name);
        if (!mv) throw new Error(`${e0!.name} is gone.`);
        if (mv.running) continue;
        const c = mv.lastCheck;
        if (c && c.outcome === 'ok' && c.mode === 'mirror' && mv.checkCurrent) check = c;
        else checkError = c?.result || 'The check did not finish. Look at its log under History and log.';
        break;
      }
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
        return;
      }
      checkError = a.message;
    }
    checking = false;
  }

  async function save(e: SubmitEvent) {
    e.preventDefault();
    error = '';
    if (!m.name.trim()) error = 'Type a name for the mirror.';
    else if (!m.folder.trim()) error = 'Choose the folder to mirror.';
    else if (!m.remote) error = 'Choose where the copy goes. If the storage is not listed, add it first.';
    else if (switching && !sameWhat) error = 'Save the other changes first, with the mirror still a copy. Then check what would change as a mirror, and switch it.';
    else if (switching && !check) error = 'Check what it would delete first.';
    else if (switching && !seen) error = 'Tick the box to say you have read what it would delete.';
    if (error) return;
    saving = true;
    try {
      const saved = isNew
        ? await api<MirrorInput>('POST', 'settings/mirrors', body())
        : await api<MirrorInput>('PUT', `settings/mirrors/${encodeURIComponent(e0!.name)}`, body());
      toast(isNew ? `Added ${saved.name}; it first runs at its next scheduled time` : `Saved ${saved.name}`);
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

  const title = isNew ? 'Mirror a folder to cloud storage' : `Edit ${untrack(() => e0!.name)}`;
  const deletes = $derived(check?.counts?.deleted ?? 0);
  const actionWords: Record<string, string> = { copy: 'New', update: 'Changed', delete: 'Delete' };
</script>

<Modal kind="confirm" label={title} {onclose}>
  <form class="settings-form mirror-form" onsubmit={save} novalidate>
    <h2>{title}</h2>
    {#if !rclone.installed}
      <div class="notice"><strong>rclone is not installed, so this mirror cannot run yet.</strong><span>Install it on the server: <span class="path">apt install rclone</span>, or <span class="path">pacman -S rclone</span> on Arch. diskyard needs rclone {rclone.minVersion} or later.</span></div>
    {/if}
    {#if isNew}
      <p class="small muted">A mirror keeps a copy of one folder at a cloud provider. It is not a backup: it keeps no history. <a href="#/help/mirrors" target="_blank" rel="noopener">Help</a></p>
    {/if}
    <Field label="Name" bind:value={m.name} hint={isNew ? 'Letters, digits, dots, dashes and underscores. It cannot be changed later.' : 'A mirror’s name cannot be changed.'} maxlength={63} readonly={!isNew} required />

    <div class="source">
      <label class="field"><span>Folder</span>
        <input type="text" bind:value={m.folder} aria-label="Folder" spellcheck="false" autocomplete="off" placeholder={roots[0] ? `${roots[0]}/…` : '/srv/…'} />
        <span class="hint">A share’s folder, or a folder inside one.</span>
      </label>
      <div class="acts"><button class="btn" type="button" onclick={() => (picking = true)} aria-label="Choose the folder">Choose…</button></div>
    </div>

    <div class="pair destpair">
      <label class="field"><span>Storage</span>
        <select bind:value={m.remote} aria-label="Storage">
          {#if !remotes.length}<option value="">None set up yet</option>{/if}
          {#each remotes as r (r)}<option value={r}>{r}</option>{/each}
          {#if m.remote && !remotes.includes(m.remote)}<option value={m.remote}>{m.remote} (not found)</option>{/if}
        </select>
      </label>
      <label class="field"><span>Path there</span>
        <input type="text" bind:value={m.path} aria-label="Path there" spellcheck="false" autocomplete="off" placeholder="bucket/folder" />
      </label>
    </div>
    <p class="hint destline">
      {#if m.remote && m.path.trim()}Copies to <span class="path">{destination}</span>.{' '}{/if}<button class="linkish" type="button" onclick={onaddremote}>Add B2 or S3 storage</button>; other providers are set up with <span class="path">rclone config</span>.
    </p>

    <fieldset class="modes">
      <legend>Mode</legend>
      <label class="check"><input type="radio" name="mode" value="copy" bind:group={m.mode} /> <span><strong>Copy</strong>: new and changed files are copied. Nothing is ever deleted there.</span></label>
      <label class="check"><input type="radio" name="mode" value="mirror" bind:group={m.mode} disabled={isNew} /> <span><strong>Mirror</strong>: files gone from the folder are deleted there too, so it matches the folder.</span></label>
      {#if isNew}<p class="hint">A new mirror starts as a copy. Once it has run, check what it would delete as a mirror, then switch it here.</p>{/if}
    </fieldset>

    {#if switching}
      <div class="mirror-switch" role="group" aria-label="What it would delete">
        {#if !sameWhat}
          <p class="small bad">Save the other changes first, with the mirror still a copy. Then check what would change as a mirror, and switch it.</p>
        {:else if check}
          <p class="small">Checked {ago(check.finished)}: {check.result}</p>
          {#if check.items?.some((it) => it.action === 'delete')}
            <table class="history mirror-items">
              <thead><tr><th>What</th><th>File</th><th>Size</th></tr></thead>
              <tbody>
                {#each check.items.filter((it) => it.action === 'delete') as it (it.name)}
                  <tr><td><span class="state failed">{actionWords[it.action]}</span></td><td class="path">{it.name}</td><td>{bytes(it.size)}</td></tr>
                {/each}
              </tbody>
            </table>
            {#if deletes > check.items.filter((it) => it.action === 'delete').length}<p class="muted small">Only the first names are listed.</p>{/if}
          {/if}
          <label class="check"><input type="checkbox" bind:checked={seen} /> {deletes ? `I have read this. Delete ${deletes.toLocaleString()} file${deletes === 1 ? '' : 's'} there at the next run.` : 'I have read this. Nothing would be deleted now.'}</label>
          <button class="btn quiet" type="button" disabled={checking} onclick={runCheck}>Check again</button>
        {:else}
          <p class="small">Before {e0?.name} deletes anything at the destination, see what it would delete. Nothing changes there during a check.</p>
          <button class="btn" type="button" disabled={checking} onclick={runCheck}>{checking ? 'Checking…' : 'Check what would change as a mirror'}</button>
          {#if checkError}<p class="small bad" role="status">{checkError}</p>{/if}
        {/if}
      </div>
    {/if}

    <fieldset class="sched">
      <legend>Runs</legend>
      <div class="pair">
        <label class="field"><span>At</span><input type="time" bind:value={m.at} aria-label="Runs: time of day" /></label>
        <label class="field"><span>On</span>
          <select bind:value={m.when} aria-label="Runs: which days">
            <option value="daily">Every day</option>
            <option value="days">Some days of the week</option>
            <option value="monthly">One day a month</option>
          </select>
        </label>
      </div>
      {#if m.when === 'days'}
        <div class="daypick" role="group" aria-label="Runs: days">
          {#each dayNames as [d, n] (d)}
            <label class="check"><input type="checkbox" checked={m.days.includes(d)} onchange={(ev) => (m.days = (ev.currentTarget as HTMLInputElement).checked ? [...m.days, d] : m.days.filter((x) => x !== d))} /> {n}</label>
          {/each}
        </div>
      {:else if m.when === 'monthly'}
        <Field label="Day of the month" bind:value={m.dayOfMonth} hint="1 to 28." inputmode="numeric" maxlength={2} />
      {/if}
    </fieldset>

    <details class="more">
      <summary>More</summary>
      {#if m.mode === 'mirror'}
        <Field label="Most deletions in one run" bind:value={m.maxDelete} hint={`0 to 1,000,000. A run that would delete more stops and asks. Empty: ${settings.defaultMaxDelete.toLocaleString()}.`} inputmode="numeric" maxlength={7} />
      {/if}
      <Field label="Upload limit" bind:value={m.limit} hint="Optional, in KiB per second." inputmode="numeric" maxlength={9} />
      <label class="field"><span>Leave out</span>
        <textarea bind:value={m.excludes} rows="3" spellcheck="false" placeholder="*.tmp"></textarea>
        <span class="hint">Optional. One pattern per line, as rclone’s --exclude reads it.</span>
      </label>
    </details>

    <p class="error" role="alert">{error}</p>
    <div class="foot">
      <div class="spacer"></div>
      <button class="btn" type="button" onclick={onclose}>Cancel</button>
      <button class="btn primary" type="submit" disabled={saving}>{saving ? 'Saving…' : isNew ? 'Add mirror' : 'Save'}</button>
    </div>
  </form>
</Modal>

{#if picking}
  <FolderPicker start={m.folder || roots[0] || ''} {roots} onpick={(p) => { m.folder = p; picking = false; }} onclose={() => (picking = false)} />
{/if}
