<script lang="ts">
  import { api, apiErr, fmtBytes } from '../lib/client';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import { clearDirty, confirmDiscard, trackDirty } from '../lib/dirty.svelte';
  import FolderPicker from './FolderPicker.svelte';
  import PlacementPreview from './PlacementPreview.svelte';
  import StoragePlanModal from './StoragePlanModal.svelte';
  import {
    DIRECTION_CHOICES,
    affectedShares,
    buildRuleFormBody,
    detachPlanBody,
    directionWords,
    drainChoices,
    drainPlanBody,
    emptyRuleForm,
    isStale,
    movePlanBody,
    rowActions,
    ruleToForm,
    stateWords,
    toBytes,
    type RuleAction,
    type RuleForm,
  } from '../lib/placementRules';
  import type { components } from '../lib/api.gen';
  import { watchBadgeClass, watchStatuses, type WatchStatus } from '../lib/placementWatch';

  type RuleRecord = components['schemas']['PlacementRuleRecord'];
  type SaveBody = components['schemas']['PlacementRuleSaveBody'];
  type StoragePlan = components['schemas']['StoragePlan'];
  type StorageOp = components['schemas']['StorageOperation'];
  type Share = components['schemas']['Share'];
  type PlanBody = components['schemas']['StorageOpRequest'];

  // Saved folder placement rules. Drafts: saving one changes nothing on
  // storage; activating one is a planned, confirmed storage operation offered
  // here. Move, drain and detach are planned the same way; pause and resume
  // change only the saved rule's state. Viewers see the table read-only.
  let { readOnly = false }: { readOnly?: boolean } = $props();

  let rules = $state<RuleRecord[]>([]);
  // Live storage status per active rule, from the same list response.
  let statuses = $state<WatchStatus[]>([]);
  let roots = $state<string[]>([]);
  let err = $state('');
  // The one row acting right now, and what it is doing, so its buttons show
  // a busy label and stay disabled while the request is in flight.
  let busyId = $state('');
  let busyAction = $state('');

  let formOpen = $state(false);
  let editing = $state<RuleRecord | null>(null);
  let form = $state<RuleForm>(emptyRuleForm());
  let formErrors = $state<string[]>([]);
  let saving = $state(false);
  let browseFor = $state<'client' | 'primary' | 'secondary' | ''>('');
  let newPrimary = $state('');
  let newSecondary = $state('');
  let previewRule = $state<RuleRecord['rule'] | null>(null);
  let previewKey = $state(0);

  async function load() {
    const res = await api.GET('/api/v1/storage/folders');
    if (res.error) {
      err = apiErr(res.error);
      return;
    }
    err = '';
    rules = res.data?.rules ?? [];
    statuses = watchStatuses(res.data?.watch);
  }
  async function loadRoots() {
    const res = await api.GET('/api/v1/folders');
    if (!res.error) roots = res.data?.roots ?? [];
  }
  $effect(() => {
    void load();
    if (!readOnly) void loadRoots();
  });

  async function closeForm() {
    if (await confirmDiscard(['storage-folder-rule'])) {
      formOpen = false;
      editing = null;
      browseFor = '';
    }
  }
  function openForm(record: RuleRecord | null) {
    editing = record;
    form = record ? ruleToForm(record.rule) : emptyRuleForm();
    formErrors = [];
    err = '';
    browseFor = '';
    formOpen = true;
  }

  function addPrimary(path: string) {
    const p = path.trim();
    if (p && !form.primaryDirs.includes(p)) form.primaryDirs = [...form.primaryDirs, p];
  }
  function addSecondary(path: string) {
    const p = path.trim();
    if (p && !form.secondaryDirs.includes(p)) form.secondaryDirs = [...form.secondaryDirs, p];
  }
  function pickedFolder(path: string) {
    if (browseFor === 'client') form.clientPath = path;
    else if (browseFor === 'secondary') addSecondary(path);
    else if (browseFor === 'primary') addPrimary(path);
    browseFor = '';
  }

  async function save(e: SubmitEvent) {
    e.preventDefault();
    if (saving) return;
    const { body, errors } = buildRuleFormBody(form);
    formErrors = errors;
    if (!body) return;
    saving = true;
    try {
      if (editing) {
        const res = await api.PUT('/api/v1/storage/folders/{id}', {
          params: { path: { id: editing.id } },
          body: { ...(body as object), revision: editing.revision } as SaveBody,
        });
        if (res.error) {
          err = apiErr(res.error);
          return;
        }
        toast.ok(`Folder rule for ${editing.rule.clientPath} updated.`);
      } else {
        const res = await api.POST('/api/v1/storage/folders', { body: body as SaveBody });
        if (res.error) {
          err = apiErr(res.error);
          return;
        }
        toast.ok(`Draft saved for ${form.clientPath}. Nothing has changed on disk.`);
      }
      clearDirty('storage-folder-rule');
      formOpen = false;
      editing = null;
      await load();
    } finally {
      saving = false;
    }
  }

  async function remove(rec: RuleRecord) {
    const ok = await confirmAction({
      title: 'Delete this folder rule?',
      message: `Delete the saved rule for ${rec.rule.clientPath}? Nothing on disk changes now or by deleting.`,
      confirmLabel: 'Delete',
      danger: true,
    });
    if (!ok) return;
    busyId = rec.id;
    busyAction = 'delete';
    try {
      const res = await api.DELETE('/api/v1/storage/folders/{id}', {
        params: { path: { id: rec.id }, query: { revision: rec.revision } },
      });
      if (res.error) err = apiErr(res.error);
      else toast.ok('Folder rule deleted.');
      await load();
    } finally {
      busyId = '';
      busyAction = '';
    }
  }

  function showPreview(rec: RuleRecord) {
    previewRule = rec.rule;
    previewKey += 1;
  }

  // The plan flow: activate, move, drain and detach all work the same way —
  // the server builds the plan from the saved rule (the UI never sends a
  // rule body), the dialog follows the operation, and the table reloads when
  // the run ends so the recorded state shows.
  let flowPlan = $state<StoragePlan | null>(null);
  let flowPlanErr = $state('');
  let flowBusy = $state(false);
  let flowOp = $state<StorageOp | null>(null);
  let flowOpStopping = $state(false);

  async function startPlanFlow(rec: RuleRecord, action: RuleAction, body: PlanBody) {
    if (busyId || flowPlan) return;
    busyId = rec.id;
    busyAction = action;
    err = '';
    try {
      const res = await api.POST('/api/v1/storage/plan', { body });
      if (res.error) {
        const msg = apiErr(res.error);
        // A 409 means the rule changed since the row was read: reload so
        // the row is the current one, then show what the server said.
        if (isStale(res)) await load();
        err = msg;
        return;
      }
      flowPlan = res.data ?? null;
      flowPlanErr = '';
      flowOp = null;
    } finally {
      busyId = '';
      busyAction = '';
    }
  }

  async function executeFlow(confirmPhrase: string) {
    if (!flowPlan || flowBusy) return;
    flowBusy = true;
    flowPlanErr = '';
    try {
      const res = await api.POST('/api/v1/storage/execute', {
        body: { planId: flowPlan.planId, confirmPhrase },
      });
      if (res.error) {
        flowPlanErr = apiErr(res.error);
        if (isStale(res)) await load();
        return;
      }
      // The dialog stays open and follows the operation; it runs on the
      // server whatever happens to this page.
      flowOp = res.data?.operation ?? null;
      toast.ok(`Started: ${flowPlan.summary}`);
    } finally {
      flowBusy = false;
    }
  }

  async function loadFlowOp() {
    if (!flowOp) return;
    const res = await api.GET('/api/v1/storage/operations/{id}', {
      params: { path: { id: flowOp.id } },
    });
    if (res.data && flowOp && res.data.id === flowOp.id) {
      const wasRunning = flowOp.status === 'running';
      flowOp = res.data;
      if (wasRunning && res.data.status !== 'running') {
        // The run ended and may have recorded a new state for the rule.
        await load();
      }
    }
  }

  $effect(() => {
    if (flowOp?.status !== 'running') return;
    const timer = setInterval(() => void loadFlowOp(), 2000);
    return () => clearInterval(timer);
  });

  async function stopFlowOp() {
    if (!flowOp || flowOpStopping) return;
    flowOpStopping = true;
    try {
      const res = await api.POST('/api/v1/storage/operations/{id}/stop', {
        params: { path: { id: flowOp.id } },
      });
      if (res.error) toast.err(apiErr(res.error));
      else {
        flowOp = res.data;
        await load();
      }
    } finally {
      flowOpStopping = false;
    }
  }

  function closeFlow() {
    if (!flowBusy) {
      flowPlan = null;
      flowOp = null;
      flowPlanErr = '';
    }
  }

  // Move: the run closes the folder and disconnects the clients of the
  // shares at or under it, so the consent panel says so, names those
  // shares, and gates the plan request behind the ticked box.
  let moveRec = $state<RuleRecord | null>(null);
  let moveClose = $state(false);
  let moveStopNfs = $state(false);
  let shares = $state<Share[]>([]);

  async function openMove(rec: RuleRecord) {
    if (busyId || flowPlan) return;
    moveRec = rec;
    moveClose = false;
    moveStopNfs = false;
    err = '';
    const res = await api.GET('/api/v1/shares');
    if (!res.error) shares = res.data?.shares ?? [];
  }
  const moveAffected = $derived(moveRec ? affectedShares(shares, moveRec.rule.clientPath) : []);
  const moveHasNfs = $derived(moveAffected.some((s) => s.nfs?.enabled));

  function planMove() {
    if (!moveRec || !moveClose) return;
    const rec = moveRec;
    const stopNfs = moveHasNfs && moveStopNfs;
    moveRec = null;
    void startPlanFlow(rec, 'move', movePlanBody({ id: rec.id, revision: rec.revision }, stopNfs) as PlanBody);
  }

  // Drain: nothing moves, but the choice of the tier that keeps new files
  // names the directories so the operator picks with the layout in mind.
  let drainRec = $state<RuleRecord | null>(null);
  let drainKeep = $state<'primary' | 'secondary'>('primary');

  function openDrain(rec: RuleRecord) {
    if (busyId || flowPlan) return;
    drainRec = rec;
    drainKeep = 'primary';
    err = '';
  }
  function planDrain() {
    if (!drainRec) return;
    const rec = drainRec;
    const keep = drainKeep;
    drainRec = null;
    void startPlanFlow(rec, 'drain', drainPlanBody({ id: rec.id, revision: rec.revision }, keep) as PlanBody);
  }

  // Pause and resume change only the saved rule's state: one audited call
  // under the revision rule, never a storage plan.
  async function setPaused(rec: RuleRecord, pause: boolean) {
    if (busyId) return;
    const ok = await confirmAction({
      title: pause ? 'Pause this folder rule?' : 'Resume this folder rule?',
      message: pause
        ? `Pause the rule for ${rec.rule.clientPath}? Automatic runs stop and the folder keeps being served exactly as it is. Nothing on disk changes.`
        : `Resume the rule for ${rec.rule.clientPath}? Automatic runs may start again. Nothing on disk changes.`,
      confirmLabel: pause ? 'Pause' : 'Resume',
    });
    if (!ok) return;
    busyId = rec.id;
    busyAction = pause ? 'pause' : 'resume';
    err = '';
    try {
      const res = pause
        ? await api.POST('/api/v1/storage/folders/{id}/pause', {
            params: { path: { id: rec.id }, query: { revision: rec.revision } },
          })
        : await api.POST('/api/v1/storage/folders/{id}/resume', {
            params: { path: { id: rec.id }, query: { revision: rec.revision } },
          });
      if (res.error) {
        const msg = apiErr(res.error);
        if (isStale(res)) await load();
        err = msg;
        return;
      }
      toast.ok(pause ? 'Folder rule paused.' : 'Folder rule resumed.');
      await load();
    } finally {
      busyId = '';
      busyAction = '';
    }
  }

  function onRowAction(rec: RuleRecord, action: RuleAction) {
    switch (action) {
      case 'activate':
        void startPlanFlow(rec, 'activate', {
          kind: 'placement',
          action: 'activate',
          placement: { ruleId: rec.id, revision: rec.revision },
        });
        break;
      case 'edit':
        openForm(rec);
        break;
      case 'preview':
        showPreview(rec);
        break;
      case 'delete':
        void remove(rec);
        break;
      case 'move':
        void openMove(rec);
        break;
      case 'pause':
        void setPaused(rec, true);
        break;
      case 'resume':
        void setPaused(rec, false);
        break;
      case 'drain':
        openDrain(rec);
        break;
      case 'detach':
        void startPlanFlow(rec, 'detach', detachPlanBody({ id: rec.id, revision: rec.revision }) as PlanBody);
        break;
    }
  }

  const ACTION_LABELS: Record<RuleAction, string> = {
    activate: 'Activate',
    edit: 'Edit',
    preview: 'Preview',
    delete: 'Delete',
    move: 'Move files',
    pause: 'Pause',
    resume: 'Resume',
    drain: 'Drain',
    detach: 'Detach',
  };
  // One short line under each menu entry, so nobody has to guess the word.
  const ACTION_HINTS: Record<RuleAction, string> = {
    activate: 'Start using this rule',
    edit: 'Change this draft',
    preview: 'See what would move',
    delete: 'Remove this draft',
    move: 'Fast to slow, now',
    pause: 'Stop automatic moves',
    resume: 'Allow automatic moves again',
    drain: 'Send new files to one side',
    detach: 'Back to one plain folder',
  };
  const BUSY_LABELS: Partial<Record<RuleAction, string>> = {
    activate: 'Planning…',
    move: 'Planning…',
    drain: 'Planning…',
    detach: 'Planning…',
    pause: 'Pausing…',
    resume: 'Resuming…',
    delete: 'Deleting…',
  };
  function busyLabel(rec: RuleRecord, action: RuleAction): string {
    if (busyId === rec.id && busyAction === action) return BUSY_LABELS[action] ?? 'Working…';
    return ACTION_LABELS[action];
  }

  // Each card leads with the one thing its state is for; the rest sit in More.
  const MAIN_ACTION: Record<string, RuleAction | undefined> = {
    draft: 'activate',
    active: 'move',
    paused: 'resume',
  };
  function mainAction(state: string): RuleAction | undefined {
    const a = MAIN_ACTION[state];
    return a && rowActions(state).includes(a) ? a : undefined;
  }
  function moreActions(state: string): RuleAction[] {
    const main = mainAction(state);
    return rowActions(state).filter((a) => a !== main);
  }
  const STATE_WORDS: Record<string, string> = {
    draft: 'Draft',
    active: 'Active',
    paused: 'Paused',
    draining: 'Draining',
  };
  function arrowWords(direction: string): string {
    if (direction === 'to_secondary') return 'when finished';
    if (direction === 'to_primary') return 'when there is room';
    return 'no moves';
  }
  function statusFor(rec: RuleRecord): WatchStatus | undefined {
    return statuses.find((s) => s.clientPath === rec.rule.clientPath);
  }
  function pick(e: MouseEvent, rec: RuleRecord, action: RuleAction) {
    (e.currentTarget as HTMLElement).closest('details')?.removeAttribute('open');
    onRowAction(rec, action);
  }
  // A directory typed but not yet added still counts when the form is saved.
  function takeTyped() {
    if (newPrimary.trim()) addPrimary(newPrimary);
    if (newSecondary.trim()) addSecondary(newSecondary);
    newPrimary = '';
    newSecondary = '';
  }
</script>

<div class="stack">
  <div class="between head">
    <div>
      <h2>Folder rules</h2>
      <p class="muted lede">New files land on fast storage. Finished ones move to slow storage.</p>
    </div>
    {#if !readOnly}
      <button class="btn primary" type="button" onclick={() => openForm(null)}>New folder rule</button>
    {/if}
  </div>

  {#if err}<div class="notice bad" role="alert">{err}</div>{/if}

  {#if rules.length === 0}
    <div class="card empty">
      <strong>No folder rules yet</strong>
      <span class="muted">Pick a folder and the two places its files can live.</span>
    </div>
  {:else}
    <ul class="folders">
      {#each rules as rec (rec.id)}
        {@const st = statusFor(rec)}
        {@const main = mainAction(rec.state)}
        {@const more = moreActions(rec.state)}
        <li class="card folder" data-rule={rec.id}>
          <div class="between top">
            <strong class="path">{rec.rule.clientPath}</strong>
            <span class="row pills">
              {#if st}<span class="badge {watchBadgeClass(st.level)}">{st.badge}</span>{/if}
              <span class="badge state {rec.state}">{STATE_WORDS[rec.state] ?? stateWords(rec.state)}</span>
            </span>
          </div>

          <div class="flow" class:single={!rec.rule.secondary}>
            <div class="tier" class:lands={rec.state === 'draining' && rec.keepTier === 'primary'}>
              <span class="tier-name">Fast{#if rec.state === 'draining' && rec.keepTier === 'primary'}<span class="tag">New files land here</span>{/if}</span>
              <span class="dir-path">{rec.rule.primary?.directories?.join(', ') || '—'}</span>
              <span class="muted small">keeps {fmtBytes(rec.rule.primary?.reserveBytes ?? 0)} free</span>
            </div>
            {#if rec.rule.secondary}
              <div class="arrow" class:back={rec.rule.direction === 'to_primary'} class:off={rec.rule.direction === 'off' || rec.state === 'draining'} aria-hidden="true">
                <span class="line"></span>
                <span class="muted small">{rec.state === 'draining' ? 'draining' : arrowWords(rec.rule.direction)}</span>
              </div>
              <div class="tier" class:lands={rec.state === 'draining' && rec.keepTier === 'secondary'}>
                <span class="tier-name">Slow{#if rec.state === 'draining' && rec.keepTier === 'secondary'}<span class="tag">New files land here</span>{/if}</span>
                <span class="dir-path">{rec.rule.secondary.directories?.join(', ') || '—'}</span>
                <span class="muted small">keeps {fmtBytes(rec.rule.secondary.reserveBytes ?? 0)} free</span>
              </div>
            {/if}
          </div>

          {#if st && st.reasons.length > 0}
            <ul class="muted small reasons">
              {#each st.reasons as r, i (i)}<li>{r}</li>{/each}
            </ul>
          {/if}

          {#if !readOnly}
            <div class="row acts">
              {#if main}
                <button class="btn primary" type="button" disabled={busyId === rec.id} onclick={() => onRowAction(rec, main)}>
                  {busyLabel(rec, main)}
                </button>
              {/if}
              {#if more.length > 0}
                <details class="more">
                  <summary class="btn">More</summary>
                  <div class="menu">
                    {#each more as action (action)}
                      <button
                        class="menu-item"
                        class:danger={action === 'delete' || action === 'detach'}
                        type="button"
                        aria-label={ACTION_LABELS[action]}
                        disabled={busyId === rec.id}
                        onclick={(e) => pick(e, rec, action)}
                      >
                        <span>{busyLabel(rec, action)}</span>
                        <span class="muted small">{ACTION_HINTS[action]}</span>
                      </button>
                    {/each}
                  </div>
                </details>
              {/if}
            </div>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}

  {#if moveRec}
    <div class="card stack panel" data-panel="move">
      <div class="between">
        <h2>Move files from {moveRec.rule.clientPath}</h2>
        <button class="btn sm" type="button" onclick={() => (moveRec = null)}>Close</button>
      </div>
      <ul class="facts">
        <li>Open files get 2 minutes to finish.</li>
        <li>The folder is closed while files move.</li>
        <li>Nothing is removed until its copy is checked.</li>
      </ul>
      {#if moveAffected.length > 0}
        <div>
          <span class="muted small">Shares that go offline meanwhile</span>
          <ul class="shares">
            {#each moveAffected as s (s.name)}<li class="badge">{s.name}</li>{/each}
          </ul>
        </div>
      {/if}
      <label class="tick">
        <input type="checkbox" bind:checked={moveClose} />
        <span>Close this folder while files move</span>
      </label>
      {#if moveHasNfs}
        <label class="tick">
          <input type="checkbox" bind:checked={moveStopNfs} />
          <span>Also stop its NFS export meanwhile</span>
        </label>
      {/if}
      <div class="row">
        <button class="btn primary" type="button" disabled={!moveClose || busyId === moveRec.id} onclick={planMove}>
          {busyId === moveRec.id ? 'Planning…' : 'Continue'}
        </button>
      </div>
    </div>
  {/if}

  {#if drainRec}
    <div class="card stack panel" data-panel="drain">
      <div class="between">
        <h2>Where should new files in {drainRec.rule.clientPath} go?</h2>
        <button class="btn sm" type="button" onclick={() => (drainRec = null)}>Close</button>
      </div>
      <p class="muted lede">Nothing moves. Files already on the other side stay there.</p>
      <div class="choices">
        {#each drainChoices(drainRec.rule) as c (c.value)}
          <label class="choice" class:picked={drainKeep === c.value}>
            <input type="radio" name="drain-keep" value={c.value} bind:group={drainKeep} />
            <span>{c.label}</span>
          </label>
        {/each}
      </div>
      <div class="row">
        <button class="btn primary" type="button" disabled={busyId === drainRec.id} onclick={planDrain}>
          {busyId === drainRec.id ? 'Planning…' : 'Continue'}
        </button>
      </div>
    </div>
  {/if}

  {#if previewRule}
    {#key previewKey}
      <PlacementPreview initial={previewRule} />
    {/key}
  {/if}

  {#if formOpen}
    <form
      class="card stack panel"
      onsubmit={(e) => { takeTyped(); void save(e); }}
      use:trackDirty={{ id: 'storage-folder-rule', label: 'the folder rule', onDiscard: () => { formOpen = false; } }}
    >
      <div class="between">
        <h2>{editing ? `Edit rule for ${editing.rule.clientPath}` : 'New folder rule'}</h2>
        <button class="btn sm" type="button" onclick={closeForm}>Close</button>
      </div>

      <fieldset class="stack" disabled={saving}>
        <div class="row with-browse">
          <label class="field grow">
            Folder
            <input type="text" bind:value={form.clientPath} placeholder="/srv/imports" autocomplete="off" spellcheck="false" required />
          </label>
          {#if browseFor !== 'client'}
            <button class="btn" type="button" onclick={() => (browseFor = 'client')}>Browse…</button>
          {/if}
        </div>
        {#if browseFor === 'client'}
          <FolderPicker {roots} currentPath={form.clientPath} onSelect={pickedFolder} onClose={() => (browseFor = '')} />
        {/if}

        <div class="tiers">
          <div class="tier-form">
            <span class="tier-name">Fast storage</span>
            {#each form.primaryDirs as d, i (d)}
              <div class="row dir-row">
                <span class="dir-path">{d}</span>
                <button class="btn sm" type="button" aria-label={`Remove ${d}`} onclick={() => (form.primaryDirs = form.primaryDirs.filter((_, j) => j !== i))}>Remove</button>
              </div>
            {/each}
            <div class="row with-browse">
              <label class="field grow">
                {form.primaryDirs.length ? 'Another fast folder' : 'Fast folder'}
                <input type="text" bind:value={newPrimary} placeholder="/mnt/fast/imports" autocomplete="off" spellcheck="false" />
              </label>
              {#if browseFor !== 'primary'}
                <button class="btn" type="button" onclick={() => (browseFor = 'primary')}>Browse…</button>
              {/if}
            </div>
            {#if browseFor === 'primary'}
              <FolderPicker {roots} currentPath={form.primaryDirs[form.primaryDirs.length - 1] ?? ''} onSelect={pickedFolder} onClose={() => (browseFor = '')} />
            {/if}
            <div class="row keep">
              <label class="field">
                Keep free on fast
                <input type="number" bind:value={form.primaryReserve} min="0" step="any" required />
              </label>
              <select aria-label="Size unit" bind:value={form.unit}>
                <option value="GiB">GiB</option>
                <option value="MiB">MiB</option>
              </select>
            </div>
          </div>

          <div class="tier-form">
            <span class="tier-name">Slow storage</span>
            {#each form.secondaryDirs as d, i (d)}
              <div class="row dir-row">
                <span class="dir-path">{d}</span>
                <button class="btn sm" type="button" aria-label={`Remove ${d}`} onclick={() => (form.secondaryDirs = form.secondaryDirs.filter((_, j) => j !== i))}>Remove</button>
              </div>
            {/each}
            <div class="row with-browse">
              <label class="field grow">
                {form.secondaryDirs.length ? 'Another slow folder' : 'Slow folder'}
                <input type="text" bind:value={newSecondary} placeholder="/mnt/archive/imports" autocomplete="off" spellcheck="false" />
              </label>
              {#if browseFor !== 'secondary'}
                <button class="btn" type="button" onclick={() => (browseFor = 'secondary')}>Browse…</button>
              {/if}
            </div>
            {#if browseFor === 'secondary'}
              <FolderPicker {roots} currentPath={form.secondaryDirs[form.secondaryDirs.length - 1] ?? ''} onSelect={pickedFolder} onClose={() => (browseFor = '')} />
            {/if}
            {#if form.secondaryDirs.length || newSecondary.trim()}
              <div class="row keep">
                <label class="field">
                  Keep free on slow
                  <input type="number" bind:value={form.secondaryReserve} min="0" step="any" required />
                </label>
                <span class="muted">{form.unit}</span>
              </div>
            {/if}
          </div>
        </div>

        <div>
          <span class="field-title">Finished files</span>
          <div class="choices">
            {#each DIRECTION_CHOICES as c (c.value)}
              <label class="choice" class:picked={form.direction === c.value}>
                <input type="radio" name="direction" value={c.value} bind:group={form.direction} />
                <span>{c.label}</span>
              </label>
            {/each}
          </div>
        </div>

        {#if form.direction === 'to_primary'}
          <div class="row keep">
            <label class="field">
              Bring files back only while this much stays free
              <input type="number" bind:value={form.recoveryTarget} min="0" step="any" required />
            </label>
            <span class="muted">{form.unit}</span>
          </div>
        {/if}
      </fieldset>

      {#if formErrors.length}
        <div class="notice bad" role="alert">
          <ul style="margin: 0; padding-left: 18px;">
            {#each formErrors as e}<li>{e}</li>{/each}
          </ul>
        </div>
      {/if}

      <div class="row">
        <button class="btn primary" type="submit" disabled={saving}>{saving ? 'Saving…' : 'Save draft'}</button>
        <button class="btn" type="button" onclick={closeForm}>Cancel</button>
        <span class="muted small">A draft changes nothing on disk.</span>
      </div>
    </form>
  {/if}

  <StoragePlanModal
    plan={flowPlan}
    busy={flowBusy}
    error={flowPlanErr}
    onExecute={executeFlow}
    operation={flowOp}
    onStop={stopFlowOp}
    stopping={flowOpStopping}
    onClose={closeFlow}
  />
</div>

<style>
  h2 { margin: 0; }
  fieldset { border: 0; padding: 0; margin: 0; min-width: 0; }
  .small { font-size: 12.5px; }
  .lede { margin: 2px 0 0; }
  .head { align-items: flex-start; gap: 12px; flex-wrap: wrap; }
  .dir-path { overflow-wrap: anywhere; font-family: var(--mono, ui-monospace, SFMono-Regular, Menlo, monospace); font-size: 13px; }
  .dir-row { justify-content: space-between; flex-wrap: nowrap; }

  .empty { display: flex; flex-direction: column; gap: 4px; align-items: flex-start; }

  .folders { list-style: none; margin: 0; padding: 0; display: grid; gap: 12px; grid-template-columns: repeat(auto-fill, minmax(min(100%, 420px), 1fr)); }
  .folder { display: flex; flex-direction: column; gap: 12px; margin: 0; }
  .top { gap: 10px; align-items: flex-start; }
  .path { font-size: 16px; overflow-wrap: anywhere; min-width: 0; }
  .pills { gap: 6px; flex-wrap: wrap; justify-content: flex-end; }
  .badge.state.active { border-color: var(--ok); color: var(--ok); background: color-mix(in srgb, var(--ok) 10%, transparent); }
  .badge.state.paused, .badge.state.draining { border-color: var(--warn); color: var(--warn); background: color-mix(in srgb, var(--warn) 10%, transparent); }

  /* Where the files live: fast on the left, slow on the right, and the
     arrow says which way finished files go. */
  .flow { display: grid; grid-template-columns: minmax(0, 1fr) auto minmax(0, 1fr); gap: 10px; align-items: stretch; }
  .flow.single { grid-template-columns: minmax(0, 1fr); }
  .tier { display: flex; flex-direction: column; gap: 3px; padding: 10px 12px; border-radius: 9px; border: 1px solid var(--border); background: var(--surface-2); min-width: 0; }
  .tier.lands { border-color: var(--accent); box-shadow: inset 0 0 0 1px var(--accent); }
  .tier-name { font-weight: 600; font-size: 12.5px; color: var(--muted); display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .tag { font-weight: 600; color: var(--accent); }
  .arrow { display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 4px; min-width: 64px; text-align: center; }
  .arrow .line { position: relative; width: 100%; height: 2px; background: var(--accent); border-radius: 2px; }
  .arrow .line::after { content: ""; position: absolute; right: -1px; top: -4px; border: 5px solid transparent; border-left-color: var(--accent); border-right-width: 0; }
  .arrow.back .line::after { right: auto; left: -1px; border-left-color: transparent; border-left-width: 0; border-right: 5px solid var(--accent); }
  .arrow.off .line { background: var(--border); }
  .arrow.off .line::after { display: none; }
  .reasons { margin: 0; padding-left: 18px; }

  .acts { gap: 8px; margin-top: auto; }
  .more { position: relative; }
  .more > summary { list-style: none; cursor: pointer; }
  .more > summary::-webkit-details-marker { display: none; }
  .menu { position: absolute; z-index: 20; left: 0; top: calc(100% + 6px); min-width: 230px; padding: 6px; border-radius: 10px; border: 1px solid var(--border); background: var(--surface); box-shadow: 0 12px 30px rgba(0, 0, 0, 0.22); display: flex; flex-direction: column; gap: 2px; }
  .menu-item { display: flex; flex-direction: column; align-items: flex-start; gap: 1px; padding: 8px 10px; border: 0; border-radius: 7px; background: transparent; color: var(--text); font: inherit; text-align: left; cursor: pointer; }
  .menu-item:hover, .menu-item:focus-visible { background: var(--surface-2); }
  .menu-item.danger > span:first-child { color: var(--bad); }
  .menu-item:disabled { opacity: 0.55; cursor: default; }

  .panel h2 { font-size: 16px; }
  .facts { margin: 0; padding-left: 18px; display: grid; gap: 4px; }
  .shares { list-style: none; margin: 4px 0 0; padding: 0; display: flex; gap: 6px; flex-wrap: wrap; }
  .tick { display: flex; gap: 8px; align-items: flex-start; cursor: pointer; }
  .tick input { flex: none; margin-top: 3px; }
  .tick span { min-width: 0; }

  .with-browse { align-items: flex-end; flex-wrap: nowrap; gap: 8px; }
  .grow { flex: 1 1 auto; min-width: 0; }
  .tiers { display: grid; gap: 12px; grid-template-columns: repeat(auto-fit, minmax(min(100%, 280px), 1fr)); }
  .tier-form { display: flex; flex-direction: column; gap: 10px; padding: 12px; border-radius: 10px; border: 1px solid var(--border); background: var(--surface-2); min-width: 0; }
  .keep { align-items: flex-end; gap: 8px; flex-wrap: nowrap; }
  .keep .field { flex: 0 1 150px; }
  .keep select { width: auto; }
  .field-title { display: block; margin-bottom: 6px; color: var(--muted); font-size: 13px; }
  .choices { display: grid; gap: 8px; grid-template-columns: repeat(auto-fit, minmax(min(100%, 200px), 1fr)); }
  .choice { display: flex; gap: 8px; align-items: flex-start; padding: 10px 12px; border-radius: 9px; border: 1px solid var(--border); cursor: pointer; }
  .choice.picked { border-color: var(--accent); box-shadow: inset 0 0 0 1px var(--accent); }
  .choice input { flex: none; margin-top: 3px; }

  @media (max-width: 520px) {
    .flow { grid-template-columns: minmax(0, 1fr); }
    .arrow { flex-direction: row; min-width: 0; justify-content: flex-start; gap: 8px; }
    .arrow .line { width: 2px; height: 18px; }
    .arrow .line::after { right: -4px; top: auto; bottom: -1px; border: 5px solid transparent; border-top-color: var(--accent); border-bottom-width: 0; }
    .arrow.back .line::after { left: -4px; right: auto; bottom: auto; top: -1px; border: 5px solid transparent; border-top-width: 0; border-bottom: 5px solid var(--accent); }
    .with-browse { flex-wrap: wrap; }
  }
</style>
