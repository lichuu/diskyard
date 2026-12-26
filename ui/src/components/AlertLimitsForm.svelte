<script lang="ts">
  // The values that raise an alert. An empty field is Off; the server keeps 0.
  import { api, apiErr } from '../lib/client';
  import { clearDirty, trackDirty } from '../lib/dirty.svelte';
  import { toast } from '../lib/ui.svelte';
  import {
    LIMIT_PAIRS,
    LIMIT_SINGLES,
    limitsToForm,
    parseLimitsForm,
    type AlertLimitsLike,
    type LimitField,
    type LimitsForm,
  } from '../lib/alertLimits';

  interface Settings {
    remindHours: number;
    pushContact?: string;
    limits?: AlertLimitsLike;
  }

  let { settings, onSaved }: { settings: Settings; onSaved: (s: Settings) => void } = $props();

  const DIRTY_ID = 'alert-limits';
  let form = $state<LimitsForm>(limitsToForm(null, 24));
  let edited = $state(false);
  let errors = $state<Partial<Record<LimitField, string>>>({});
  let serverErr = $state('');
  let saving = $state(false);

  function reset() {
    form = limitsToForm(settings.limits, settings.remindHours);
    errors = {};
    serverErr = '';
    edited = false;
  }

  // A reload while someone is typing leaves their edits alone.
  $effect(() => {
    settings;
    if (!edited) reset();
  });

  async function save(e: SubmitEvent) {
    e.preventDefault();
    serverErr = '';
    const parsed = parseLimitsForm(form);
    if (!parsed.ok) {
      errors = parsed.errors;
      return;
    }
    errors = {};
    saving = true;
    // remindHours and pushContact are replaced: send back what was read.
    const next = { remindHours: parsed.remindHours, pushContact: settings.pushContact ?? '', limits: parsed.limits };
    const res = await api.PUT('/api/v1/alerts/settings', { body: { settings: next } }).catch(() => null);
    saving = false;
    if (!res || res.error || !res.data) {
      serverErr = res?.error ? apiErr(res.error) : 'Could not save.';
      return;
    }
    edited = false;
    clearDirty(DIRTY_ID);
    onSaved(res.data);
    toast.ok('Alert limits saved.');
  }

  function oninput() {
    edited = true;
  }
</script>

{#snippet cell(field: LimitField, label: string, unit: string)}
  <span class="with-unit limit">
    <input
      type="text"
      inputmode="numeric"
      autocomplete="off"
      placeholder="Off"
      aria-label={label}
      aria-invalid={errors[field] ? 'true' : undefined}
      aria-describedby={errors[field] ? `limit-err-${field}` : undefined}
      bind:value={form.values[field]}
      disabled={saving}
    />
    <span>{unit}</span>
  </span>
  {#if errors[field]}<span class="bad-text small" id="limit-err-{field}">{errors[field]}</span>{/if}
{/snippet}

<form
  class="card stack limits-form"
  aria-labelledby="alert-limits-h"
  novalidate
  onsubmit={save}
  {oninput}
  onchange={oninput}
  {@attach trackDirty({ id: DIRTY_ID, label: 'the alert limits', onDiscard: reset })}
>
  <h2 id="alert-limits-h">Alert limits</h2>
  <table class="limits">
    <thead>
      <tr><td></td><th scope="col">Warning</th><th scope="col">Critical</th></tr>
    </thead>
    <tbody>
      {#each LIMIT_PAIRS as p (p.warn)}
        <tr>
          <th scope="row">{p.label}</th>
          <td>{@render cell(p.warn, `${p.label} warning`, p.unit)}</td>
          <td>{@render cell(p.critical, `${p.label} critical`, p.unit)}</td>
        </tr>
      {/each}
      {#each LIMIT_SINGLES as s (s.field)}
        <tr>
          <th scope="row">{s.label}</th>
          <td>{@render cell(s.field, s.label, s.unit)}</td>
          <td></td>
        </tr>
      {/each}
      <tr>
        <th scope="row"><label for="limit-nvme-own">NVMe drive's own limits</label></th>
        <td>
          <input id="limit-nvme-own" type="checkbox" role="switch" bind:checked={form.nvmeOwnLimits} disabled={saving} />
        </td>
        <td></td>
      </tr>
      <tr>
        <th scope="row"><label for="limit-disk-errors">New disk errors</label></th>
        <td>
          <input id="limit-disk-errors" type="checkbox" role="switch" bind:checked={form.diskErrors} disabled={saving} />
        </td>
        <td></td>
      </tr>
    </tbody>
  </table>
  {#if serverErr}<div class="notice bad" role="alert">{serverErr}</div>{/if}
  <div><button class="btn primary" type="submit" disabled={saving}>{saving ? 'Saving…' : 'Save'}</button></div>
</form>

<style>
  .limits-form h2 { margin: 0; }
  .limits { border-collapse: collapse; width: 100%; max-width: 560px; }
  .limits th, .limits td { padding: 4px 0; text-align: left; vertical-align: top; border: 0; background: none; }
  .limits thead th { font-size: 12.5px; font-weight: 500; color: var(--muted); padding-bottom: 6px; }
  .limits tbody th { font-weight: 400; font-size: 13px; color: var(--text); padding-top: 10px; padding-right: 12px; }
  .limits td + td, .limits thead th + th { padding-left: 10px; }
  .limits td { width: 32%; }
  .limit input { flex: none; width: 64px; }
  .limits td > .bad-text { display: block; margin-top: 2px; }
  input[type='checkbox'] { margin-top: 10px; }
</style>
