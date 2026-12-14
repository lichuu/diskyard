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
    keepTierWords,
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
</script>

<div class="stack">
  <div class="card stack">
    <div class="between">
      <div>
        <h2 style="margin: 0 0 2px;">Folder rules</h2>
        <div class="muted">
          One saved policy per folder: where its files live and which way finished files may move.
          A saved rule is a draft — it changes nothing until it is activated.
        </div>
      </div>
      {#if !readOnly}
        <button class="btn primary" type="button" onclick={() => openForm(null)}>New folder rule</button>
      {/if}
    </div>

    {#if err}<div class="notice bad" role="alert">{err}</div>{/if}

    {#if rules.length === 0}
      <div class="muted">No folder rules yet.</div>
    {:else}
    <div class="table-wrap">
      <table class="cards">
        <thead>
          <tr>
            <th>Folder</th>
            <th>Primary</th>
            <th>Secondary</th>
            <th>Finished files</th>
            <th>State</th>
            {#if !readOnly}<th></th>{/if}
          </tr>
        </thead>
        <tbody>
          {#each rules as rec (rec.id)}
            <tr>
              <td><strong>{rec.rule.clientPath}</strong></td>
              <td data-label="Primary">
                {rec.rule.primary?.directories?.join(', ') || '—'}
                <div class="muted">keep {fmtBytes(rec.rule.primary?.reserveBytes ?? 0)} free</div>
              </td>
              <td data-label="Secondary">
                {#if rec.rule.secondary}
                  {rec.rule.secondary.directories?.join(', ') || '—'}
                  <div class="muted">keep {fmtBytes(rec.rule.secondary.reserveBytes ?? 0)} free</div>
                {:else}
                  <span class="muted">None</span>
                {/if}
              </td>
              <td data-label="Finished files">{directionWords(rec.rule.direction)}</td>
              <td data-label="State">
                {stateWords(rec.state)}
                {#if rec.state === 'draining' && rec.keepTier}
                  <div class="muted">{keepTierWords(rec.rule, rec.keepTier)}</div>
                {/if}
              </td>
              {#if !readOnly}
                <td class="actions">
                  <div class="row">
                    <!-- Each state offers exactly the actions the server would allow. -->
                    {#each rowActions(rec.state) as action (action)}
                      <button
                        class="btn sm"
                        class:danger={action === 'delete' || action === 'detach'}
                        type="button"
                        disabled={busyId === rec.id}
                        onclick={() => onRowAction(rec, action)}
                      >
                        {busyLabel(rec, action)}
                      </button>
                    {/each}
                  </div>
                </td>
              {/if}
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
    {/if}

    {#if statuses.length > 0}
      <!-- Storage status block: one badge per watched rule, reasons in plain words under it. -->
      <div class="stack" style="margin-top: 14px;">
        <strong>Folder storage status</strong>
        <div class="muted">What the machine says each active rule's branches are sitting on right now.</div>
        {#each statuses as s (s.id)}
          <div class="stack" style="gap: 3px;">
            <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center;">
              <span class="badge {watchBadgeClass(s.level)}">{s.badge}</span>
              <code class="dir-path">{s.clientPath}</code>
            </div>
            {#if s.reasons.length > 0}
              <ul class="muted" style="margin: 0; padding-left: 18px;">
                {#each s.reasons as r, i (i)}<li>{r}</li>{/each}
              </ul>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </div>

  {#if moveRec}
    <div class="card stack">
      <div class="between">
        <h2 style="margin: 0;">Move files of {moveRec.rule.clientPath}</h2>
        <button class="btn sm" type="button" onclick={() => (moveRec = null)}>Close</button>
      </div>
      <div class="muted">
        A move closes the folder for the length of its run: new opens fail, files already open are
        given two minutes to finish, then the shares at or under it are withdrawn and their clients
        disconnected. Nothing is killed; if something stays open the run changes nothing and puts
        everything back.
      </div>
      <div class="stack">
        <strong>Shares this closes</strong>
        {#if moveAffected.length > 0}
          <ul style="margin: 0; padding-left: 18px;">
            {#each moveAffected as s (s.name)}
              <li><strong>{s.name}</strong> — <code class="dir-path">{s.path}</code></li>
            {/each}
          </ul>
        {:else}
          <div class="muted">No share sits at or under this folder; the run still closes the folder itself.</div>
        {/if}
      </div>
      <label class="row" style="gap: 8px; align-items: flex-start; flex-wrap: nowrap;">
        <input type="checkbox" style="flex: none; margin-top: 3px;" bind:checked={moveClose} />
        <span style="min-width: 0;">Close this folder for the run</span>
      </label>
      {#if moveHasNfs}
        <label class="row" style="gap: 8px; align-items: flex-start; flex-wrap: nowrap;">
          <input type="checkbox" style="flex: none; margin-top: 3px;" bind:checked={moveStopNfs} />
          <span style="min-width: 0;">
            Also stop the NFS export{moveAffected.filter((s) => s.nfs?.enabled).length > 1 ? 's' : ''} for the run — an
            NFSv3 client's unsent writes cannot be checked.
          </span>
        </label>
      {/if}
      <div class="row">
        <button
          class="btn primary"
          type="button"
          disabled={!moveClose || busyId === moveRec.id}
          onclick={planMove}
        >
          {busyId === moveRec.id ? 'Planning…' : 'Plan the move'}
        </button>
      </div>
    </div>
  {/if}

  {#if drainRec}
    <div class="card stack">
      <div class="between">
        <h2 style="margin: 0;">Drain files of {drainRec.rule.clientPath}</h2>
        <button class="btn sm" type="button" onclick={() => (drainRec = null)}>Close</button>
      </div>
      <div class="muted">
        Draining moves nothing: every new file goes to the tier you choose, and the files already on
        the other tier stay there, readable and editable, until they are moved.
      </div>
      {#each drainChoices(drainRec.rule) as c (c.value)}
        <label class="row" style="gap: 8px; align-items: flex-start;">
          <input type="radio" name="drain-keep" value={c.value} bind:group={drainKeep} />
          <span>{c.label}</span>
        </label>
      {/each}
      <div class="row">
        <button class="btn primary" type="button" disabled={busyId === drainRec.id} onclick={planDrain}>
          {busyId === drainRec.id ? 'Planning…' : 'Plan the drain'}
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
    <form class="card stack" onsubmit={save} use:trackDirty={{ id: 'storage-folder-rule', label: 'the folder rule', onDiscard: () => { formOpen = false; } }}>
      <div class="between">
        <h2 style="margin: 0;">{editing ? `Edit rule for ${editing.rule.clientPath}` : 'New folder rule'}</h2>
        <button class="btn sm" type="button" onclick={closeForm}>Close</button>
      </div>
      <div class="muted">Saving keeps this as a draft. No files move and nothing is mounted.</div>

      <fieldset class="stack" disabled={saving}>
        <label class="field">
          Folder clients use
          <input type="text" bind:value={form.clientPath} placeholder="/srv/imports" autocomplete="off" spellcheck="false" required />
        </label>
        {#if !browseFor}
          <div class="row">
            <button class="btn sm" type="button" onclick={() => (browseFor = 'client')}>Browse…</button>
          </div>
        {:else if browseFor === 'client'}
          <FolderPicker {roots} currentPath={form.clientPath} onSelect={pickedFolder} onClose={() => (browseFor = '')} />
        {/if}

        <label class="field">
          What to do with finished files
          <select bind:value={form.direction}>
            {#each DIRECTION_CHOICES as c}
              <option value={c.value}>{c.label}</option>
            {/each}
          </select>
        </label>

        <label class="field">
          Sizes are entered in
          <select bind:value={form.unit}>
            <option value="GiB">GiB</option>
            <option value="MiB">MiB</option>
          </select>
        </label>

        <div class="stack">
          <strong>Primary storage</strong>
          {#each form.primaryDirs as d, i (d)}
            <div class="row dir-row">
              <code class="dir-path">{d}</code>
              <button class="btn sm" type="button" onclick={() => (form.primaryDirs = form.primaryDirs.filter((_, j) => j !== i))}>Remove</button>
            </div>
          {/each}
          <div class="row" style="align-items: flex-end;">
            <label class="field" style="flex: 1 1 200px;">
              Add a primary directory
              <input type="text" bind:value={newPrimary} placeholder="/mnt/fast/imports" autocomplete="off" spellcheck="false" />
            </label>
            <button class="btn sm" type="button" onclick={() => { addPrimary(newPrimary); newPrimary = ''; }}>Add</button>
            {#if browseFor !== 'primary'}
              <button class="btn sm" type="button" onclick={() => (browseFor = 'primary')}>Browse…</button>
            {/if}
          </div>
          {#if browseFor === 'primary'}
            <FolderPicker {roots} currentPath={form.primaryDirs[form.primaryDirs.length - 1] ?? ''} onSelect={pickedFolder} onClose={() => (browseFor = '')} />
          {/if}
          <div class="row" style="align-items: flex-end;">
            <label class="field" style="flex: 0 1 160px;">
              Reserve to keep free
              <input type="number" bind:value={form.primaryReserve} min="0" step="any" required />
            </label>
            <span class="muted">{form.unit}</span>
          </div>
        </div>

        <div class="stack">
          <strong>Secondary storage{form.direction === 'off' ? ' (optional)' : ''}</strong>
          {#each form.secondaryDirs as d, i (d)}
            <div class="row dir-row">
              <code class="dir-path">{d}</code>
              <button class="btn sm" type="button" onclick={() => (form.secondaryDirs = form.secondaryDirs.filter((_, j) => j !== i))}>Remove</button>
            </div>
          {/each}
          <div class="row" style="align-items: flex-end;">
            <label class="field" style="flex: 1 1 200px;">
              Add a secondary directory
              <input type="text" bind:value={newSecondary} placeholder="/mnt/archive/imports" autocomplete="off" spellcheck="false" />
            </label>
            <button class="btn sm" type="button" onclick={() => { addSecondary(newSecondary); newSecondary = ''; }}>Add</button>
            {#if browseFor !== 'secondary'}
              <button class="btn sm" type="button" onclick={() => (browseFor = 'secondary')}>Browse…</button>
            {/if}
          </div>
          {#if browseFor === 'secondary'}
            <FolderPicker {roots} currentPath={form.secondaryDirs[form.secondaryDirs.length - 1] ?? ''} onSelect={pickedFolder} onClose={() => (browseFor = '')} />
          {/if}
          {#if form.secondaryDirs.length}
            <div class="row" style="align-items: flex-end;">
              <label class="field" style="flex: 0 1 160px;">
                Reserve to keep free
                <input type="number" bind:value={form.secondaryReserve} min="0" step="any" required />
              </label>
              <span class="muted">{form.unit}</span>
            </div>
          {/if}
        </div>

        {#if form.direction === 'to_primary'}
          <div class="row" style="align-items: flex-end;">
            <label class="field" style="flex: 0 1 200px;">
              Only bring files back when this much stays free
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
  fieldset { border: 0; padding: 0; min-width: 0; }
  .dir-row { justify-content: space-between; }
  .dir-path { overflow-wrap: anywhere; }
</style>