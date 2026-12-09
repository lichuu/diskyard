<script lang="ts">
  // How to replace a pool's member, or add a disk to a pool: the person picks
  // the new disk, and the server writes out the commands for this pool, this
  // member and that disk. diskyard runs none of them; there is no button that
  // could.
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { bytes } from '../lib/format';
  import { fail } from '../lib/store.svelte';
  import type { Guide, GuideCandidate, GuideView, Pool } from '../lib/types';
  import Modal from './Modal.svelte';

  let { pool, member = '', onclose }: { pool: Pool; member?: string; onclose: () => void } = $props();

  const action = $derived(member ? 'replace' : 'add');
  // A pool of ZFS mirrors grows by a mirror: two new disks.
  const wantTwo = $derived(action === 'add' && pool.kind === 'zfs' && pool.layout === 'mirror');
  let candidates = $state<GuideCandidate[] | null>(null);
  let chosen = $state<string[]>([]);
  let guide = $state<Guide | null>(null);
  let error = $state('');
  let busy = $state(false);
  let copied = $state(-1);

  function query(disks: string[]): string {
    const q = new URLSearchParams({ action, kind: pool.kind, pool: pool.name });
    if (member) q.set('member', member);
    for (const d of disks) q.append('disk', d);
    return `storage/guide?${q}`;
  }

  async function ask(disks: string[]) {
    busy = true;
    error = '';
    try {
      const v = await api<GuideView>('GET', query(disks));
      candidates = v.candidates;
      guide = v.guide;
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else error = a.message;
    }
    busy = false;
  }
  onMount(() => {
    ask([]);
  });

  const offered = $derived((candidates ?? []).filter((c) => c.offered));
  const others = $derived((candidates ?? []).filter((c) => !c.offered));
  const need = $derived(wantTwo ? 2 : 1);

  function pick(name: string, on: boolean) {
    if (!wantTwo) chosen = on ? [name] : [];
    else chosen = on ? [...chosen.filter((n) => n !== name), name].slice(-2) : chosen.filter((n) => n !== name);
  }

  function describe(c: GuideCandidate): string {
    return [bytes(c.sizeBytes), c.model, c.serial ? `serial ${c.serial}` : ''].filter(Boolean).join(', ');
  }

  async function copy(i: number, text: string) {
    try {
      await navigator.clipboard.writeText(text);
      copied = i;
      setTimeout(() => { if (copied === i) copied = -1; }, 2000);
    } catch {
      // No clipboard without HTTPS: the command is selectable, so copying by hand still works.
    }
  }

  // A member's name can be a long by-id name; it goes in the body, where it can wrap.
  const title = $derived(member ? `Replace a disk in ${pool.name}` : `Add a disk to ${pool.name}`);
  const memberDisk = $derived(pool.members.find((m) => m.name === member)?.disk ?? '');
</script>

<Modal kind="joblog" label={title} {onclose}>
  <div class="bar">
    <h2>{title}</h2>
    <div class="spacer"></div>
    <button class="btn quiet" type="button" onclick={onclose}>Close</button>
  </div>
  <div class="body guide">
    {#if member}<p class="small muted">Replacing <span class="path">{member}</span>{memberDisk && memberDisk !== member ? `, on ${memberDisk}` : ''}</p>{/if}
    {#if error}<p class="error" role="alert">{error}</p>{/if}
    {#if !candidates}
      {#if !error}<p class="muted">Looking at the disks…</p>{/if}
    {:else if !guide}
      <p>
        {wantTwo ? 'Choose two new disks of about the same size for the new mirror.' : 'Choose the new disk.'}
        diskyard offers only disks in no pool, with nothing on them{member ? ', at least as large as the one they replace' : ''}.
      </p>
      {#if offered.length === 0}
        <p class="notice calm">No disk can be the new one. Connect a new disk, then use Check again on the Storage page.</p>
      {:else}
        <fieldset class="picks" aria-label="New disk">
          {#each offered as c (c.name)}
            <label class="pick">
              <input type={wantTwo ? 'checkbox' : 'radio'} name="disk" aria-label={c.name} aria-describedby={`pick-${c.name}`} checked={chosen.includes(c.name)} onchange={(e) => pick(c.name, e.currentTarget.checked)} />
              <span><b>{c.name}</b> <span class="muted" id={`pick-${c.name}`}>{describe(c)}</span>{#if c.byId}<span class="path">{c.byId}</span>{/if}</span>
            </label>
          {/each}
        </fieldset>
        <div class="actions">
          <button class="btn primary" type="button" disabled={busy || chosen.length !== need} onclick={() => ask(chosen)}>Show the steps</button>
        </div>
      {/if}
      {#if others.length}
        <details class="notoffered">
          <summary>Disks not offered ({others.length})</summary>
          <ul>
            {#each others as c (c.name)}<li><b>{c.name}</b> <span class="muted">{describe(c)}</span>: {c.reason}.</li>{/each}
          </ul>
        </details>
      {/if}
    {:else}
      <p>{guide.summary}</p>
      {#if guide.supported}
        <p class="notice calm small">diskyard runs none of this. Run each command yourself, as root, in order, and read each step before you run it.</p>
        <ol class="steps">
          {#each guide.steps as s, i (i)}
            <li>
              <p>{#if s.optional}<span class="tag">Optional</span>{' '}{/if}{s.text}</p>
              {#if s.warning}<p class="warning"><strong>Warning:</strong> {s.warning}</p>{/if}
              {#if s.command}
                <div class="cmd">
                  <pre>{s.command}</pre>
                  <button class="btn quiet" type="button" aria-label={`Copy step ${i + 1}`} onclick={() => copy(i, s.command!)}>{copied === i ? 'Copied' : 'Copy'}</button>
                </div>
              {/if}
              {#if s.line}
                <p class="small muted">In <span class="path">{s.file}</span>:</p>
                <div class="cmd">
                  <pre>{s.line}</pre>
                  <button class="btn quiet" type="button" aria-label={`Copy the line in step ${i + 1}`} onclick={() => copy(i, s.line!)}>{copied === i ? 'Copied' : 'Copy'}</button>
                </div>
              {/if}
            </li>
          {/each}
        </ol>
      {/if}
      {#if guide.docs.length}
        <p class="small muted footnote">{guide.supported ? 'These steps follow' : 'Read'} {guide.docs.join('; ')}.</p>
      {/if}
      {#if guide.supported}
        <div class="actions"><button class="btn" type="button" onclick={() => { guide = null; chosen = []; }}>Choose another disk</button></div>
      {/if}
    {/if}
  </div>
</Modal>
