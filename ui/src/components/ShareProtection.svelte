<script lang="ts">
  import { tick, untrack } from 'svelte';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import { shareLine, shareToneLabel, type ShareGroup, type ShareGroupId, type ShareTone } from '../lib/overview';
  import { checkAction, jobToRestoreFrom, jobToShow } from '../lib/protection';
  import type { ShareRecoveryStatus } from '../lib/recovery';
  import { uiState } from '../lib/ui.svelte';
  import type { components } from '../lib/api.gen';

  // Every share on Protection, grouped by what its backup has or lacks.
  type Job = components['schemas']['Job'];
  type Share = components['schemas']['Share'];
  type Group = ShareGroup<ShareRecoveryStatus>;

  interface Props {
    /** Null when the report could not be read. */
    groups: Group[] | null;
    jobs: Job[];
    shares: Share[];
    /** Which rows are open; a row not in it is shut. */
    open: Partial<Record<ShareGroupId, boolean>>;
    readOnly: boolean;
    now: number;
    isRunning: (job: Job) => boolean;
    onBackUp: (share: string) => void;
    onAddCheck: (repo: string) => void;
    onCheck: (jobs: Job[]) => Promise<void>;
    onShowJob: (job: Job) => void;
    onRestore: (job: Job) => void;
    onNoBackup: (share: string, noBackup: boolean) => Promise<void>;
  }
  let {
    groups, jobs, shares, open = $bindable(), readOnly, now, isRunning,
    onBackUp, onAddCheck, onCheck, onShowJob, onRestore, onNoBackup,
  }: Props = $props();

  let section = $state<HTMLElement | null>(null);
  let busy = $state(false);

  // The share as it is saved: its ID is what a job can name it by.
  function saved(sh: ShareRecoveryStatus): { id?: string; path: string } {
    return shares.find((s) => s.name === sh.name) ?? sh;
  }

  function badge(tone: ShareTone): string {
    if (tone === 'none') return 'Not needed';
    return shareToneLabel(tone === 'on' ? 'protected' : tone === 'broken' ? 'at_risk' : '');
  }

  /** The bell's sentence as a title: without its full stop. */
  function title(g: Group): string {
    return g.text.replace(/\.$/, '');
  }

  const checked: ShareGroupId[] = ['check-failing', 'never-checked', 'check-outdated'];
  const restorable: ShareGroupId[] = ['never-checked', 'check-outdated', 'backed-up'];

  function toggle(id: ShareGroupId) {
    open[id] = !open[id];
  }

  // A click anywhere on the line opens the row, except on its button.
  function lineClick(e: MouseEvent, id: ShareGroupId) {
    if ((e.target as HTMLElement).closest('button, a')) return;
    if (window.getSelection()?.toString()) return;
    toggle(id);
    (e.currentTarget as HTMLElement).querySelector<HTMLElement>('.row-toggle')?.focus({ preventScroll: true });
  }

  // One change at a time, without disabling the button that has the focus.
  async function mark(share: string, noBackup: boolean) {
    if (busy) return;
    busy = true;
    try {
      await onNoBackup(share, noBackup);
    } finally {
      busy = false;
    }
  }

  // The button used last. When it goes away or is disabled, the focus goes to
  // its share's or row's next button, its row, or the row its share is in now.
  let last: { el: HTMLElement; group: string; share: string } | null = null;
  function remember(e: FocusEvent) {
    const el = e.target as HTMLElement;
    last = {
      el,
      group: el.closest<HTMLElement>('[data-share-group]')?.dataset.shareGroup ?? '',
      share: el.closest<HTMLElement>('[data-protect-share]')?.dataset.protectShare ?? '',
    };
  }

  /** Puts the focus back in the list, on what was used last. */
  export async function refocus() {
    await tick();
    if (!last || !section) return;
    const { el, group, share } = last;
    if (el.isConnected && !(el as HTMLButtonElement).disabled) {
      el.focus({ preventScroll: true });
      return;
    }
    const row = section.querySelector(`[data-share-group="${CSS.escape(group)}"]`);
    const line = share ? row?.querySelector(`[data-protect-share="${CSS.escape(share)}"]`) : null;
    const now = share ? groups?.find((g) => g.shares.some((s) => s.name === share))?.id : undefined;
    const target =
      line?.querySelector<HTMLElement>('button') ??
      (share ? null : row?.querySelector<HTMLElement>('.group-line > .row-end button:not(:disabled)')) ??
      row?.querySelector<HTMLElement>('.row-toggle') ??
      (now ? section.querySelector<HTMLElement>(`[data-share-group="${now}"] .row-toggle`) : null) ??
      section.querySelector<HTMLElement>('.row-toggle');
    target?.focus({ preventScroll: true });
  }

  $effect(() => {
    void groups;
    void jobs;
    const at = document.activeElement;
    if (!last || (at !== document.body && at !== last.el)) return;
    if (!last.el.isConnected || (last.el as HTMLButtonElement).disabled) untrack(() => void refocus());
  });

  // A notice or the Overview names a group: open it, scroll there and focus it.
  $effect(() => {
    const r = uiState.reveal;
    if (!r || r.kind !== 'shares') return;
    untrack(() => {
      uiState.reveal = null;
      const id = groups?.find((g) => g.id === r.name)?.id;
      if (!id) return;
      open[id] = true;
      void tick().then(() => {
        const el = section?.querySelector<HTMLElement>(`[data-share-group="${id}"]`);
        el?.scrollIntoView({ block: el.offsetHeight > window.innerHeight ? 'start' : 'center' });
        el?.focus({ preventScroll: true });
      });
    });
  });
</script>

{#snippet rowButton(g: Group)}
  {const act = $derived(checkAction(jobs, g.shares.map(saved)))}
  {#if act?.kind === 'run'}
    <button class="btn sm primary" type="button" disabled={act.jobs.some(isRunning)} onclick={() => void onCheck(act.jobs)}>Check now</button>
  {:else if act?.kind === 'add'}
    <button class="btn sm primary" type="button" onclick={() => onAddCheck(act.repo)}>Add a check</button>
  {:else if act?.kind === 'show'}
    <button class="btn sm primary" type="button" aria-label="Show job {act.job.name}" onclick={() => onShowJob(act.job)}>Show job</button>
  {/if}
{/snippet}

{#snippet shareButtons(g: Group, sh: ShareRecoveryStatus)}
  {#if g.id === 'not-backed-up' || g.id === 'backup-failing'}
    {const job = $derived(jobToShow(jobs, saved(sh)))}
    <!-- A share whose own backup job has not run, is late or paused needs that job, not a second one. -->
    {#if job && (g.id === 'backup-failing' || job.kind === 'backup.restic')}
      <button class="btn sm primary" type="button" aria-label="Show job for {sh.name}" onclick={() => onShowJob(job)}>Show job</button>
    {:else if g.id === 'not-backed-up'}
      <button class="btn sm" type="button" aria-label="Back up {sh.name}" onclick={() => onBackUp(sh.name)}>Back up</button>
    {/if}
  {/if}
  {#if g.id === 'not-backed-up'}
    <button class="btn sm" type="button" aria-label="No backup needed for {sh.name}" onclick={() => void mark(sh.name, true)}>No backup needed</button>
  {:else if g.id === 'no-backup-needed'}
    <button class="btn sm" type="button" aria-label="Needs a backup: {sh.name}" onclick={() => void mark(sh.name, false)}>Needs a backup</button>
  {:else if restorable.includes(g.id)}
    {const job = $derived(jobToRestoreFrom(jobs, saved(sh)))}
    {#if job}
      <button class="btn sm" type="button" aria-label="Restore {sh.name}" onclick={() => onRestore(job)}>Restore</button>
    {/if}
  {/if}
{/snippet}

<section class="stack group" aria-label="Shares" bind:this={section} onfocusin={remember}>
  <h2>Shares</h2>
  {#if groups === null}
    <p class="muted">Could not check backup protection.</p>
  {:else}
    <ul class="rows share-rows">
      {#each groups as g (g.id)}
        {const isOpen = $derived(Boolean(open[g.id]))}
        <li class={['row', { open: isOpen }]} data-share-group={g.id} tabindex="-1">
          <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions (the toggle button is the keyboard way in) -->
          <div class="row-line group-line" onclick={(e) => lineClick(e, g.id)}>
            <button class="row-toggle" type="button" aria-expanded={isOpen} aria-controls="shares-{g.id}" aria-label={title(g)} onclick={() => toggle(g.id)}>
              <ChevronRight size={16} strokeWidth={1.75} aria-hidden="true" />
            </button>
            <span class="row-title">{title(g)}</span>
            <span class="pills"><span class="badge state {g.tone}">{badge(g.tone)}</span></span>
            <div class="row-end">
              {#if !readOnly && checked.includes(g.id)}{@render rowButton(g)}{/if}
            </div>
          </div>
          {#if isOpen}
            <div class="row-detail" id="shares-{g.id}">
              <ul class="rows">
                {#each g.shares as sh (sh.name)}
                  <li class="row" data-protect-share={sh.name}>
                    <div class="row-line share-line">
                      <div class="share-what">
                        <span class="row-title">{sh.name}</span>
                        <span class="muted small">{shareLine(sh, now)}</span>
                      </div>
                      {#if !readOnly}<div class="row-end">{@render shareButtons(g, sh)}</div>{/if}
                    </div>
                  </li>
                {/each}
              </ul>
            </div>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</section>

<style>
  h2, p { margin: 0; }
  .group { gap: 10px; }
  .group + :global(section) { margin-top: 8px; }
  .pills { justify-content: flex-start; }
  .pills .badge { white-space: nowrap; }
  /* The state and the button stand in the columns the jobs below have. */
  .share-rows { --row-cols: 20px minmax(0, 1fr) 172px 206px; }
  .group-line { padding-block: 9px; cursor: pointer; }
  .row-title { white-space: normal; overflow-wrap: anywhere; }
  .share-line { grid-template-columns: minmax(0, 1fr) auto; }
  .share-line:hover { background: none; }
  .share-what { display: flex; flex-direction: column; gap: 1px; min-width: 0; }
  @media (max-width: 1220px) {
    .group-line { grid-template-columns: 20px minmax(0, 1fr) auto; gap: 3px 12px; }
    .group-line > .row-toggle { align-self: start; }
    .group-line > .pills { grid-column: 2; grid-row: 2; }
    .group-line > .row-end { grid-column: 3; grid-row: 1 / 3; }
  }
  @media (max-width: 640px) {
    /* Two buttons go under the name; one has room beside it. */
    .share-line:has(.btn + .btn) { grid-template-columns: minmax(0, 1fr); }
    .share-line:has(.btn + .btn) > .row-end { grid-column: 1; grid-row: 2; justify-content: flex-start; margin-top: 4px; }
    .share-line > .row-end { grid-column: 2; }
  }
</style>
