<script lang="ts">
  // A share's snapshot schedule: what it is in a sentence and when the next
  // one is taken, and, for an admin, turning it on, changing it or turning it
  // off. It takes effect at once, without saving the share: this sits inside
  // the share editor's form, so it is a group, not a form, and Enter in it
  // never saves the share.
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { until } from '../lib/format';
  import { canChange, confirm, fail, toast } from '../lib/store.svelte';
  import type { Volume } from '../lib/types';

  let { share, volume, onchange }: { share: string; volume: Volume; onchange: (v: Volume) => void } = $props();

  type Keep = { frequent: number; hourly: number; daily: number; weekly: number; monthly: number };
  const none: Keep = { frequent: 0, hourly: 0, daily: 0, weekly: 0, monthly: 0 };
  const presets: { id: string; title: string; detail: string; keep: Keep }[] = [
    { id: 'day', title: 'Every hour', detail: 'Keeps the last day.', keep: { ...none, hourly: 24 } },
    { id: 'week', title: 'Every hour and every day', detail: 'Keeps a day of hourly and a week of daily snapshots.', keep: { ...none, hourly: 24, daily: 7 } },
    { id: 'month', title: 'Every day and every week', detail: 'Keeps two weeks of daily and two months of weekly snapshots.', keep: { ...none, daily: 14, weekly: 8 } },
  ];
  const days: Record<string, string> = { mon: 'Monday', tue: 'Tuesday', wed: 'Wednesday', thu: 'Thursday', fri: 'Friday', sat: 'Saturday', sun: 'Sunday' };

  const sn = $derived(volume.snapshots);
  const fromConfig = $derived(sn.scheduleSource === 'config');

  let editing = $state(false);
  let preset = $state('week');
  let keep = $state<Keep>({ ...none });
  let at = $state('00:00');
  let weekday = $state('sun');
  let dayOfMonth = $state('1');
  let busy = $state(false);
  let error = $state('');

  function sameKeep(a: Keep, b: Keep) {
    return (Object.keys(none) as (keyof Keep)[]).every((k) => a[k] === b[k]);
  }

  function edit() {
    const s = untrack(() => sn.schedule);
    keep = s ? { ...s.keep } : { ...presets[1].keep };
    at = s?.at || '00:00';
    weekday = s?.weekday || 'sun';
    dayOfMonth = String(s?.dayOfMonth || 1);
    preset = presets.find((p) => sameKeep(p.keep, keep))?.id ?? 'custom';
    error = '';
    editing = true;
  }

  function pick(id: string) {
    preset = id;
    const p = presets.find((x) => x.id === id);
    if (p) keep = { ...p.keep };
  }

  // "Every hour, keeping 24; every day at 00:00, keeping 7."
  function sentence(k: Keep, time: string, wd: string, dom: number): string {
    const t = time || '00:00';
    const parts = [
      k.frequent > 0 ? `every 15 minutes, keeping ${k.frequent}` : '',
      k.hourly > 0 ? `every hour, keeping ${k.hourly}` : '',
      k.daily > 0 ? `every day at ${t}, keeping ${k.daily}` : '',
      k.weekly > 0 ? `every ${days[wd || 'sun'] ?? wd} at ${t}, keeping ${k.weekly}` : '',
      k.monthly > 0 ? `on day ${dom || 1} of every month at ${t}, keeping ${k.monthly}` : '',
    ].filter(Boolean);
    if (!parts.length) return 'Nothing is kept, so nothing would be taken.';
    const s = parts.join('; ');
    return s[0].toUpperCase() + s.slice(1) + '.';
  }

  const counts = (Object.keys(none) as (keyof Keep)[]).map((k) => k);
  const names: Record<keyof Keep, string> = { frequent: 'Every 15 minutes', hourly: 'Hourly', daily: 'Daily', weekly: 'Weekly', monthly: 'Monthly' };
  const timed = $derived(keep.daily > 0 || keep.weekly > 0 || keep.monthly > 0);
  const preview = $derived(sentence(keep, at, weekday, Number(dayOfMonth)));

  async function save() {
    error = '';
    for (const k of counts) {
      if (!Number.isInteger(keep[k]) || keep[k] < 0) {
        error = `${names[k]}: type how many to keep, 0 or more.`;
        return;
      }
    }
    busy = true;
    const had = !!sn.schedule;
    try {
      const v = await api<Volume>('PUT', `shares/${encodeURIComponent(share)}/snapshots/schedule`, {
        keep, at: timed ? at.trim() : '', weekday: keep.weekly > 0 ? weekday : '', dayOfMonth: keep.monthly > 0 ? Number(dayOfMonth) || 0 : 0,
      });
      onchange(v);
      editing = false;
      toast(had ? `Changed the snapshot schedule of ${share}` : `Snapshots of ${share} are now taken on a schedule`);
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else error = a.message;
    }
    busy = false;
  }

  async function off() {
    const ok = await confirm(`Turn off the snapshot schedule of ${share}?`, 'No more snapshots are taken by themselves. The ones there are stay until you delete them.', 'Turn off');
    if (!ok) return;
    busy = true;
    try {
      await api('DELETE', `shares/${encodeURIComponent(share)}/snapshots/schedule`);
      toast(`Turned off the snapshot schedule of ${share}`);
      editing = false;
      onchange(await api<Volume>('GET', `shares/${encodeURIComponent(share)}/volume`));
    } catch (err) {
      fail(err);
    }
    busy = false;
  }

  function keys(e: KeyboardEvent) {
    if (e.key === 'Enter' && (e.target as HTMLElement).tagName === 'INPUT') {
      e.preventDefault();
      save();
    }
  }
</script>

<div class="snapsched">
  {#if !sn.canSnapshot}
    <p class="small muted">Snapshots cannot be scheduled here: {sn.reason}</p>
  {:else if !editing}
    {#if sn.schedule}
      <p class="sentence">{sentence(sn.schedule.keep, sn.schedule.at, sn.schedule.weekday, sn.schedule.dayOfMonth)}</p>
      {#if sn.nextRun}<p class="small muted">The next one is taken {until(sn.nextRun)}.</p>{/if}
    {:else}
      <p class="small muted">No snapshots are taken by themselves.</p>
    {/if}
    {#if fromConfig}
      <p class="small muted">Set in the config file. To set it here instead, remove the share from the <span class="path">snapshots</span> list in the config, restart diskyard, then set it here.</p>
    {:else if canChange()}
      <div class="acts">
        <button class="btn" type="button" disabled={busy} onclick={edit}>{sn.schedule ? 'Change schedule' : 'Take snapshots on a schedule'}</button>
        {#if sn.schedule}<button class="btn danger" type="button" disabled={busy} onclick={off}>Turn off</button>{/if}
      </div>
    {/if}
  {:else}
    <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
    <div class="schededit" role="group" aria-label={`Snapshot schedule of ${share}`} onkeydown={keys}>
      <div class="choices compact" role="radiogroup" aria-label="How often">
        {#each presets as p (p.id)}
          <label class="choice"><input type="radio" name={`sched-${share}`} aria-label={p.title} aria-describedby={`sched-${p.id}`} checked={preset === p.id} onchange={() => pick(p.id)} /><b>{p.title}</b><small id={`sched-${p.id}`}>{p.detail}</small></label>
        {/each}
        <label class="choice"><input type="radio" name={`sched-${share}`} aria-label="Something else" aria-describedby="sched-custom" checked={preset === 'custom'} onchange={() => (preset = 'custom')} /><b>Something else</b><small id="sched-custom">Choose how many of each to keep.</small></label>
      </div>
      {#if preset === 'custom'}
        <div class="keepgrid">
          {#each counts as k (k)}
            <label class="field"><span>{names[k]}</span><input type="number" min="0" max="1000" inputmode="numeric" bind:value={keep[k]} aria-label={`${names[k]}: how many to keep`} /></label>
          {/each}
        </div>
        <p class="hint">How many of each to keep; 0 takes none of that kind.</p>
      {/if}
      {#if timed}
        <details class="when">
          <summary>Time of day{keep.weekly > 0 ? ' and day' : ''}</summary>
          <div class="keepgrid">
            <label class="field"><span>At</span><input type="time" bind:value={at} aria-label="Time of day" /></label>
            {#if keep.weekly > 0}
              <label class="field"><span>Weekly on</span>
                <select bind:value={weekday} aria-label="Day of the week">{#each Object.entries(days) as [k, n] (k)}<option value={k}>{n}</option>{/each}</select>
              </label>
            {/if}
            {#if keep.monthly > 0}
              <label class="field"><span>Monthly on day</span><input type="number" min="1" max="28" inputmode="numeric" bind:value={dayOfMonth} aria-label="Day of the month" /></label>
            {/if}
          </div>
        </details>
      {/if}
      <p class="sentence" aria-live="polite">{preview}</p>
      {#if error}<p class="small bad" role="alert">{error}</p>{/if}
      <p class="small muted">Starts now, without saving the share. The first one is taken at the next time due.</p>
      <div class="acts">
        <button class="btn primary" type="button" disabled={busy} onclick={save}>{busy ? 'Saving…' : 'Save schedule'}</button>
        <button class="btn quiet" type="button" onclick={() => (editing = false)}>Cancel</button>
      </div>
    </div>
  {/if}
</div>
