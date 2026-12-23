<script lang="ts">
  import { readoutWords, timeTicks, usageRuns, usageScale, type UsagePoint, type UsageWords } from '../lib/usage';

  let {
    points,
    size,
    t0,
    t1,
    bucket,
    now,
    words,
    label,
    decimal = false,
    verb = 'used',
    joined = false,
  }: {
    points: UsagePoint[];
    /** The pool's size: where it is full. */
    size: number;
    /** The span along the bottom, Unix seconds. */
    t0: number;
    t1: number;
    bucket: number;
    now: number;
    words: UsageWords | null;
    /** What the chart is, for a screen reader: "Space used in user over 24 hours". */
    label: string;
    /** GB of 1000^3 bytes, as storage is billed, in place of GiB. */
    decimal?: boolean;
    /** After a size in the read-out: "47.3 GiB used on Dec 9". */
    verb?: string;
    /** Draw across gaps: the readings are taken only now and then. */
    joined?: boolean;
  } = $props();

  const TOP = 7;
  const PLOT = 60;
  const AXIS = 19;
  const GUTTER = 50;
  const HEIGHT = TOP + PLOT + AXIS;

  let width = $state(0);
  let active = $state<number | null>(null);
  let touched = $state(false);

  const plotW = $derived(Math.max(0, width - GUTTER));
  const scale = $derived(
    usageScale(Math.min(...points.map((p) => p.used)), Math.max(...points.map((p) => p.used)), size, decimal),
  );
  const x = (ts: number) => ((ts - t0) / Math.max(1, t1 - t0)) * plotW;
  const y = (v: number) => TOP + PLOT - ((v - scale.lo) / Math.max(1, scale.hi - scale.lo)) * PLOT;
  const runs = $derived(usageRuns(points, joined ? Infinity : bucket));
  const paths = $derived(
    runs.map((run) => run.map((p, i) => `${i === 0 ? 'M' : 'L'}${x(p.ts).toFixed(1)},${y(p.used).toFixed(1)}`).join('')),
  );
  // A label is at most about 45px wide; none so near the left edge that it would be cut.
  const xTicks = $derived(
    timeTicks(t0, t1, Math.max(2, Math.min(7, Math.floor(plotW / 60)))).filter((t) => x(t.ts) >= 20),
  );
  const last = $derived(points[points.length - 1]);
  const shown = $derived(active === null ? null : points[active]);
  const readout = $derived(shown ? readoutWords(shown, now, bucket, undefined, decimal, verb) : null);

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

<div class="usage">
  <p class="usage-words">
    {#if readout}
      <span class="usage-readout">{readout}</span>
    {:else if words}
      <span>{words.change}.</span>
      {#if words.full}<span class="usage-full">{words.full}.</span>{/if}
    {/if}
  </p>
  <div
    class="usage-plot"
    style="height: {HEIGHT}px"
    bind:clientWidth={width}
    role="slider"
    tabindex="0"
    aria-label={label}
    aria-valuemin={0}
    aria-valuemax={points.length - 1}
    aria-valuenow={active ?? points.length - 1}
    aria-valuetext={readoutWords(shown ?? last, now, bucket, undefined, decimal, verb)}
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
          <line class="grid" x1="0" x2={plotW} y1={y(t.value)} y2={y(t.value)} />
          {#if t.label}<text class="tick" x={width} y={y(t.value)} text-anchor="end" dominant-baseline="central">{t.label}</text>{/if}
        {/each}
        {#if scale.full}
          <line class="full" x1="0" x2={plotW} y1={y(scale.hi)} y2={y(scale.hi)} />
          <text class="tick" x={width} y={y(scale.hi)} text-anchor="end" dominant-baseline="central">Full</text>
        {/if}
        <line class="base" x1="0" x2={plotW} y1={TOP + PLOT + 0.5} y2={TOP + PLOT + 0.5} />
        {#each xTicks as t}
          <text class="tick" x={x(t.ts)} y={TOP + PLOT + 14} text-anchor="middle">{t.label}</text>
        {/each}
        {#each paths as d, i}
          {#if runs[i].length > 1}
            <path class="line" {d} />
          {:else}
            <circle class="lone" cx={x(runs[i][0].ts)} cy={y(runs[i][0].used)} r="1.75" />
          {/if}
        {/each}
        {#if shown}
          <line class="cross" x1={x(shown.ts)} x2={x(shown.ts)} y1={TOP} y2={TOP + PLOT} />
          <circle class="dot" cx={x(shown.ts)} cy={y(shown.used)} r="4" />
        {:else if last?.now}
          <circle class="dot" cx={x(last.ts)} cy={y(last.used)} r="3" />
        {/if}
      </svg>
    {/if}
  </div>
</div>

<style>
  .usage { display: grid; gap: 2px; min-width: 0; }
  .usage-words { margin: 0; min-height: 19px; font-size: 12.5px; color: var(--muted); display: flex; flex-wrap: wrap; gap: 0 6px; }
  .usage-full, .usage-readout { color: var(--text); }
  .usage-plot { position: relative; min-width: 0; touch-action: pan-y; cursor: crosshair; border-radius: 4px; }
  .usage-plot:focus { outline: none; }
  .usage-plot:focus-visible { outline: 2px solid var(--accent); outline-offset: 3px; }
  svg { display: block; overflow: visible; }
  .grid { stroke: var(--border); stroke-width: 1; shape-rendering: crispEdges; }
  .base { stroke: var(--border); stroke-width: 1; }
  .full { stroke: var(--muted); stroke-width: 1.25; stroke-dasharray: 5 4; }
  .tick { fill: var(--muted); font-size: 11px; font-variant-numeric: tabular-nums; }
  .line { fill: none; stroke: var(--chart-space); stroke-width: 1.75; stroke-linejoin: round; stroke-linecap: round; }
  .lone { fill: var(--chart-space); }
  .cross { stroke: var(--muted); stroke-width: 1; opacity: 0.6; }
  .dot { fill: var(--chart-space); stroke: var(--surface); stroke-width: 2; }
</style>
