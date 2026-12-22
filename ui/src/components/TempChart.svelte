<script lang="ts">
  // A disk's temperature over the last day, drawn like the pools' space
  // charts: a °C axis, the warning limit as a dashed line, and the reading
  // under the pointer or the arrow keys.
  import { timeTicks, whenWords } from '../lib/usage';
  import { tempRangeWords, tempScale, type TempPoint } from '../lib/diskTemp';

  let {
    points,
    t0,
    t1,
    now,
    warn,
    label,
  }: {
    points: TempPoint[];
    t0: number;
    t1: number;
    now: number;
    /** The warning limit for this disk, °C; 0 is off. */
    warn: number;
    label: string;
  } = $props();

  const TOP = 7;
  const PLOT = 60;
  const AXIS = 19;
  const GUTTER = 44;
  const HEIGHT = TOP + PLOT + AXIS;
  const GAP = 30 * 60;

  let width = $state(0);
  let active = $state<number | null>(null);
  let touched = $state(false);

  const plotW = $derived(Math.max(0, width - GUTTER));
  const scale = $derived(tempScale(Math.min(...points.map((p) => p.c)), Math.max(...points.map((p) => p.c)), warn));
  const x = (ts: number) => ((ts - t0) / Math.max(1, t1 - t0)) * plotW;
  const y = (v: number) => TOP + PLOT - ((v - scale.lo) / Math.max(1, scale.hi - scale.lo)) * PLOT;
  // Readings more than half an hour apart are not joined: the server was off.
  const runs = $derived.by(() => {
    const out: TempPoint[][] = [];
    for (const p of points) {
      const run = out[out.length - 1];
      if (run && p.ts - run[run.length - 1].ts <= GAP) run.push(p);
      else out.push([p]);
    }
    return out;
  });
  const paths = $derived(runs.map((run) => run.map((p, i) => `${i === 0 ? 'M' : 'L'}${x(p.ts).toFixed(1)},${y(p.c).toFixed(1)}`).join('')));
  const xTicks = $derived(timeTicks(t0, t1, Math.max(2, Math.min(7, Math.floor(plotW / 60)))).filter((t) => x(t.ts) >= 20));
  const last = $derived(points[points.length - 1]);
  const shown = $derived(active === null ? null : points[active]);
  const words = (p: TempPoint) => `${Math.round(p.c)}°C at ${whenWords(p.ts, now, 0)}`;
  const warnShown = $derived(warn > 0 && warn >= scale.lo && warn <= scale.hi);

  function nearest(clientX: number, el: HTMLElement): number {
    const left = el.getBoundingClientRect().left;
    const ts = t0 + ((clientX - left) / Math.max(1, plotW)) * (t1 - t0);
    let lo = 0;
    let hi = points.length - 1;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      if (points[mid].ts < ts) lo = mid + 1;
      else hi = mid;
    }
    return lo > 0 && ts - points[lo - 1].ts < points[lo].ts - ts ? lo - 1 : lo;
  }

  function onpointermove(e: PointerEvent) {
    if (e.pointerType === 'touch' && !touched) return;
    active = nearest(e.clientX, e.currentTarget as HTMLElement);
  }

  function onpointerdown(e: PointerEvent) {
    touched = e.pointerType === 'touch';
    active = nearest(e.clientX, e.currentTarget as HTMLElement);
  }

  function release() {
    touched = false;
    active = null;
  }

  function onkeydown(e: KeyboardEvent) {
    const n = points.length;
    const at = active ?? n - 1;
    const page = Math.max(1, Math.round(n / 10));
    const to: Record<string, number> = {
      ArrowLeft: at - 1, ArrowDown: at - 1, ArrowRight: at + 1, ArrowUp: at + 1,
      PageDown: at - page, PageUp: at + page, Home: 0, End: n - 1,
    };
    if (e.key === 'Escape') {
      active = null;
      return;
    }
    if (!(e.key in to)) return;
    e.preventDefault();
    active = Math.max(0, Math.min(n - 1, to[e.key]));
  }
</script>

<div class="temp">
  <p class="temp-words">
    {#if shown}<span class="temp-readout">{words(shown)}</span>{:else}<span>{tempRangeWords(points)}</span>{/if}
  </p>
  <div
    class="temp-plot"
    style="height: {HEIGHT}px"
    bind:clientWidth={width}
    role="slider"
    tabindex="0"
    aria-label={label}
    aria-valuemin={0}
    aria-valuemax={points.length - 1}
    aria-valuenow={active ?? points.length - 1}
    aria-valuetext={words(shown ?? last)}
    {onpointermove}
    {onpointerdown}
    onpointerleave={release}
    onpointerup={(e) => e.pointerType === 'touch' && release()}
    onpointercancel={release}
    onfocus={() => { if (active === null) active = points.length - 1; }}
    onblur={() => (active = null)}
    {onkeydown}
  >
    {#if plotW > 0}
      <svg width={width} height={HEIGHT} aria-hidden="true">
        {#each scale.ticks as t}
          <line class="grid" x1="0" x2={plotW} y1={y(t)} y2={y(t)} />
          {#if !warnShown || Math.abs(y(t) - y(warn)) >= 12}
            <text class="tick" x={width} y={y(t)} text-anchor="end" dominant-baseline="central">{t}°C</text>
          {/if}
        {/each}
        {#if warnShown}
          <line class="warn" x1="0" x2={plotW} y1={y(warn)} y2={y(warn)} />
          {#if !scale.ticks.includes(warn)}
            <text class="tick warn-tick" x={width} y={y(warn)} text-anchor="end" dominant-baseline="central">{warn}°C</text>
          {/if}
        {/if}
        <line class="base" x1="0" x2={plotW} y1={TOP + PLOT + 0.5} y2={TOP + PLOT + 0.5} />
        {#each xTicks as t}
          <text class="tick" x={x(t.ts)} y={TOP + PLOT + 14} text-anchor="middle">{t.label}</text>
        {/each}
        {#each paths as d, i}
          {#if runs[i].length > 1}
            <path class="line" {d} />
          {:else}
            <circle class="lone" cx={x(runs[i][0].ts)} cy={y(runs[i][0].c)} r="1.75" />
          {/if}
        {/each}
        {#if shown}
          <line class="cross" x1={x(shown.ts)} x2={x(shown.ts)} y1={TOP} y2={TOP + PLOT} />
          <circle class="dot" cx={x(shown.ts)} cy={y(shown.c)} r="4" />
        {:else if last}
          <circle class="dot" cx={x(last.ts)} cy={y(last.c)} r="3" />
        {/if}
      </svg>
    {/if}
  </div>
</div>

<style>
  .temp { display: grid; gap: 2px; min-width: 0; max-width: 640px; }
  .temp-words { margin: 0; min-height: 19px; font-size: 12.5px; color: var(--muted); }
  .temp-readout { color: var(--text); }
  .temp-plot { position: relative; min-width: 0; touch-action: pan-y; cursor: crosshair; border-radius: 4px; }
  .temp-plot:focus { outline: none; }
  .temp-plot:focus-visible { outline: 2px solid var(--accent); outline-offset: 3px; }
  svg { display: block; overflow: visible; }
  .grid { stroke: var(--border); stroke-width: 1; shape-rendering: crispEdges; }
  .base { stroke: var(--border); stroke-width: 1; }
  .warn { stroke: var(--warn); stroke-width: 1.25; stroke-dasharray: 5 4; }
  .tick { fill: var(--muted); font-size: 11px; font-variant-numeric: tabular-nums; }
  .warn-tick { fill: var(--warn); }
  .line { fill: none; stroke: var(--chart-disk); stroke-width: 1.75; stroke-linejoin: round; stroke-linecap: round; }
  .lone { fill: var(--chart-disk); }
  .cross { stroke: var(--muted); stroke-width: 1; opacity: 0.6; }
  .dot { fill: var(--chart-disk); stroke: var(--surface); stroke-width: 2; }
</style>
