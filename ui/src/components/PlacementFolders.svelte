<script lang="ts">
  import { api, apiErr, fmtBytes } from '../lib/client';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import { clearDirty, confirmDiscard, trackDirty } from '../lib/dirty.svelte';
  import FolderPicker from './FolderPicker.svelte';
  import PlacementPreview from './PlacementPreview.svelte';
  import StoragePlanModal from './StoragePlanModal.svelte';
  import {
    DIRECTION_CHOICES,
    buildRuleFormBody,
    directionWords,
    emptyRuleForm,
    ruleToForm,
    stateWords,
    toBytes,
    type RuleForm,
  } from '../lib/placementRules';
  import type { components } from '../lib/api.gen';
  import { watchBadgeClass, watchStatuses, type WatchStatus } from '../lib/placementWatch';

  type RuleRecord = components['schemas']['PlacementRuleRecord'];
  type SaveBody = components['schemas']['PlacementRuleSaveBody'];
  type StoragePlan = components['schemas']['StoragePlan'];
  type StorageOp = components['schemas']['StorageOperation'];

  // Saved folder placement rules. Drafts: saving one changes nothing on
  // storage; activating one is a planned, confirmed storage operation offered
  // here. Viewers see the table read-only.
  let { readOnly = false }: { readOnly?: boolean } = $props();

  let rules = $state<RuleRecord[]>([]);
  // Live storage status per active rule, from the same list response.
  let statuses = $state<WatchStatus[]>([]);
  let roots = $state<string[]>([]);
  let err = $state('');

  let formOpen = $state(false);
  let editing = $state<RuleRecord | null>(null);
  let form = $state<RuleForm>(emptyRuleForm());
  let formErrors = $state<string[]>([]);
  let saving = $state(false);
  let deletingId = $state('');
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
    deletingId = rec.id;
    try {
      const res = await api.DELETE('/api/v1/storage/folders/{id}', {
        params: { path: { id: rec.id }, query: { revision: rec.revision } },
      });
      if (res.error) err = apiErr(res.error);
      else toast.ok('Folder rule deleted.');
      await load();
    } finally {
      deletingId = '';
    }
  }

  function showPreview(rec: RuleRecord) {
    previewRule = rec.rule;
    previewKey += 1;
  }

  // Activation: the server builds the plan from the saved rule (the UI never
  // sends a rule body), the dialog follows the operation, and the table
  // reloads when the run ends so the recorded state shows.
  let actPlan = $state<StoragePlan | null>(null);
  let actPlanErr = $state('');
  let actBusy = $state(false);
  let actOp = $state<StorageOp | null>(null);
  let actOpStopping = $state(false);
  let activatingId = $state('');

  async function activate(rec: RuleRecord) {
    if (activatingId || actPlan) return;
    activatingId = rec.id;
    err = '';
    try {
      const res = await api.POST('/api/v1/storage/plan', {
        body: {
          kind: 'placement',
          action: 'activate',
          placement: { ruleId: rec.id, revision: rec.revision },
        },
      });
      if (res.error) {
        err = apiErr(res.error);
        return;
      }
      actPlan = res.data ?? null;
      actPlanErr = '';
      actOp = null;
    } finally {
      activatingId = '';
    }
  }

  async function executeActivation(confirmPhrase: string) {
    if (!actPlan || actBusy) return;
    actBusy = true;
    actPlanErr = '';
    try {
      const res = await api.POST('/api/v1/storage/execute', {
        body: { planId: actPlan.planId, confirmPhrase },
      });
      if (res.error) {
        actPlanErr = apiErr(res.error);
        return;
      }
      // The dialog stays open and follows the operation; it runs on the
      // server whatever happens to this page.
      actOp = res.data?.operation ?? null;
      toast.ok(`Started: ${actPlan.summary}`);
    } finally {
      actBusy = false;
    }
  }

  async function loadActivationOp() {
    if (!actOp) return;
    const res = await api.GET('/api/v1/storage/operations/{id}', {
      params: { path: { id: actOp.id } },
    });
    if (res.data && actOp && res.data.id === actOp.id) {
      const wasRunning = actOp.status === 'running';
      actOp = res.data;
      if (wasRunning && res.data.status !== 'running') {
        // The run ended and may have recorded the rule active.
        await load();
      }
    }
  }

  $effect(() => {
    if (actOp?.status !== 'running') return;
    const timer = setInterval(() => void loadActivationOp(), 2000);
    return () => clearInterval(timer);
  });

  async function stopActivationOp() {
    if (!actOp || actOpStopping) return;
    actOpStopping = true;
    try {
      const res = await api.POST('/api/v1/storage/operations/{id}/stop', {
        params: { path: { id: actOp.id } },
      });
      if (res.error) toast.err(apiErr(res.error));
      else {
        actOp = res.data;
        await load();
      }
    } finally {
      actOpStopping = false;
    }
  }

  function closeActivation() {
    if (!actBusy) {
      actPlan = null;
      actOp = null;
      actPlanErr = '';
    }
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
              <td data-label="State">{stateWords(rec.state)}</td>
              {#if !readOnly}
                <td class="actions">
                  <div class="row">
                    <!-- Only a draft can be activated, edited or deleted; the server refuses the rest. -->
                    {#if rec.state === 'draft'}
                      <button class="btn sm" type="button" disabled={activatingId === rec.id} onclick={() => activate(rec)}>
                        {activatingId === rec.id ? 'Planning…' : 'Activate'}
                      </button>
                      <button class="btn sm" type="button" onclick={() => openForm(rec)}>Edit</button>
                    {/if}
                    <button class="btn sm" type="button" onclick={() => showPreview(rec)}>Preview</button>
                    {#if rec.state === 'draft'}
                      <button class="btn danger sm" type="button" disabled={deletingId === rec.id} onclick={() => remove(rec)}>
                        {deletingId === rec.id ? 'Deleting…' : 'Delete'}
                      </button>
                    {/if}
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
    plan={actPlan}
    busy={actBusy}
    error={actPlanErr}
    onExecute={executeActivation}
    operation={actOp}
    onStop={stopActivationOp}
    stopping={actOpStopping}
    onClose={closeActivation}
  />
</div>

<style>
  h2 { margin: 0; }
  fieldset { border: 0; padding: 0; min-width: 0; }
  .dir-row { justify-content: space-between; }
  .dir-path { overflow-wrap: anywhere; }
</style>
