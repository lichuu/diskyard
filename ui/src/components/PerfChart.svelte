<script lang="ts" module>
  // One line on a chart. slot picks the colour and the dash (1 solid,
  // 2 dashed, 3 dotted), so a line never relies on its colour alone.
  export interface Line {
    label: string;
    values: (number | null)[];
    slot: 1 | 2 | 3;
  }
  // One row of the numbers under a chart; slot null for a row with no line.
  export interface Row {
    label: string;
    slot: 1 | 2 | 3 | null;
    now: string;
    average: string;
    peak: string;
  }
</script>

<script lang="ts">
  import { niceMax, recorded, runs, timeTicks, valueText, type HistoryView } from '../lib/perf';

  let {
    title,
    view,
    lines,
    rows,
    unit,
    fixedMax = null,
    readout,
    empty = '',
    foot = '',
    cursor = $bindable(null),
  }: {
    title: string;
    view: HistoryView;
    lines: Line[];
    rows: Row[];
    unit: string;
    fixedMax?: number | null;
    // readout(i) is what the chart says at point i, in words.
    readout: (i: number) => string;
    empty?: string;
    // foot is a sentence under the numbers.
    foot?: string;
    cursor?: number | null;
  } = $props();

  const H = 150;
  const top = 6;
  const bottom = 22;
  let width = $state(0);
  // With no lines (no pool reports its space) the axis still spans the range.
  const n = $derived(lines[0]?.values.length ?? Math.round((Date.parse(view.end) - Date.parse(view.start)) / 1000 / view.step));
  const enough = $derived(lines.some((l) => recorded(l.values) >= 2));
  const peak = $derived(Math.max(0, ...lines.flatMap((l) => l.values.filter((v): v is number => v != null))));
  const yMax = $derived(fixedMax ?? niceMax(peak));
  const x = (i: number) => ((i + 0.5) / Math.max(1, n)) * width;
  const y = (v: number) => top + (1 - Math.min(v, yMax) / yMax) * (H - top - bottom);
  const startMs = $derived(Date.parse(view.start));
  const endMs = $derived(startMs + n * view.step * 1000);
  const ticks = $derived(timeTicks(startMs, endMs, view.range, Math.max(2, Math.floor(width / 110))));
  const tx = (ms: number) => ((ms - startMs) / (endMs - startMs)) * width;

  // Where the readout rests when nothing is pointed at, and where the
  // keyboard starts: the newest point at which every line that has anything
  // has a value (a rate has none in the first sample after a start, while a
  // level such as memory does), else the newest that holds any value.
  const latest = $derived.by(() => {
    const live = lines.filter((l) => l.values.some((x) => x != null));
    for (let i = n - 1; i >= 0; i--) if (live.length && live.every((l) => l.values[i] != null)) return i;
    for (let i = n - 1; i >= 0; i--) if (lines.some((l) => l.values[i] != null)) return i;
    return n - 1;
  });
  const at = $derived(cursor ?? latest);
  const said = $derived(n && lines.length ? readout(at) : '');

  function path(values: (number | null)[]): { d: string; dots: [number, number][] } {
    let d = '';
    const dots: [number, number][] = [];
    for (const run of runs(values)) {
      if (run.length === 1) dots.push([x(run[0][0]), y(run[0][1])]);
      else d += run.map(([i, v], k) => `${k ? 'L' : 'M'}${x(i).toFixed(1)} ${y(v).toFixed(1)}`).join('');
    }
    return { d, dots };
  }

  function point(e: PointerEvent) {
    const r = (e.currentTarget as SVGElement).getBoundingClientRect();
    if (!r.width || !n) return;
    cursor = Math.max(0, Math.min(n - 1, Math.floor(((e.clientX - r.left) / r.width) * n)));
  }

  function key(e: KeyboardEvent) {
    const page = Math.max(1, Math.round(n / 12));
    const moves: Record<string, number> = { ArrowLeft: -1, ArrowRight: 1, ArrowDown: -1, ArrowUp: 1, PageDown: -page, PageUp: page };
    let next: number | null = null;
    if (e.key in moves) next = at + moves[e.key];
    else if (e.key === 'Home') next = 0;
    else if (e.key === 'End') next = latest;
    else if (e.key === 'Escape') cursor = null;
    if (next == null) return;
    e.preventDefault();
    cursor = Math.max(0, Math.min(n - 1, next));
  }
</script>

<section class="perf-card" aria-label={title}>
  <h2>{title}</h2>
  <p class="perf-readout">{said}</p>
  <div class="perf-plot" bind:clientWidth={width}>
    {#if width > 0}
      <svg width={width} height={H} role="slider" tabindex="0" aria-label={`${title} over time; use the arrow keys to read a moment`}
        aria-valuemin={0} aria-valuemax={Math.max(0, n - 1)} aria-valuenow={at} aria-valuetext={said}
        onpointermove={point} onpointerdown={point} onpointerleave={(e) => { if (e.pointerType === 'mouse') cursor = null; }}
        onkeydown={key} onblur={() => (cursor = null)}>
        <g aria-hidden="true">
          {#each [0, 0.5, 1] as f (f)}
            <line class="perf-grid" x1="0" x2={width} y1={y(yMax * f)} y2={y(yMax * f)} />
          {/each}
          {#each ticks as [ms, label] (ms)}
            {@const px = tx(ms)}
            {#if px > 24 && px < width - 24}
              <line class="perf-grid" x1={px} x2={px} y1={H - bottom} y2={H - bottom + 4} />
              <text class="perf-axis" x={px} y={H - 6} text-anchor="middle">{label}</text>
            {/if}
          {/each}
          {#if enough}
            {#each lines as l (l.label)}
              {@const p = path(l.values)}
              <path class={`perf-line s${l.slot}`} d={p.d} />
              {#each p.dots as [cx, cy], k (k)}<circle class={`perf-dot s${l.slot}`} cx={cx} cy={cy} r="2.5" />{/each}
            {/each}
            {#if cursor != null}
              <line class="perf-cursor" x1={x(cursor)} x2={x(cursor)} y1={top} y2={H - bottom} />
              {#each lines as l (l.label)}
                {#if l.values[cursor] != null}<circle class={`perf-mark s${l.slot}`} cx={x(cursor)} cy={y(l.values[cursor] as number)} r="4" />{/if}
              {/each}
            {/if}
          {:else}
            <text class="perf-empty" x={width / 2} y={top + (H - top - bottom) / 4 + 5} text-anchor="middle">{empty || 'Not enough history yet'}</text>
          {/if}
          <!-- The scale's labels go over the lines, each on a patch of the card's colour. -->
          {#if enough}{#each [0.5, 1] as f (f)}<text class="perf-axis" x="2" y={y(yMax * f) + 12}>{valueText(yMax * f, unit)}</text>{/each}{/if}
        </g>
      </svg>
    {/if}
  </div>
  {#if rows.length}
  <table class="perf-stats">
    <thead><tr><th scope="col"><span class="sr">What</span></th><th scope="col">Now</th><th scope="col">Average</th><th scope="col">Peak</th></tr></thead>
    <tbody>
      {#each rows as r (r.label)}
        <tr>
          <th scope="row">
            {#if r.slot}<svg class="perf-key" width="18" height="8" aria-hidden="true"><line class={`perf-line s${r.slot}`} x1="1" x2="17" y1="4" y2="4" /></svg>{:else}<span class="perf-key"></span>{/if}{r.label}
          </th>
          <td>{r.now}</td><td>{r.average}</td><td>{r.peak}</td>
        </tr>
      {/each}
    </tbody>
  </table>
  {/if}
  {#if foot}<p class="perf-note">{foot}</p>{/if}
  {#if view.range !== 'hour'}<p class="perf-note">Each point is the average over {view.step >= 86400 ? 'a day' : view.step >= 3600 ? 'an hour' : view.step / 60 + ' minutes'}; peak is the highest 10-second sample.</p>{/if}
</section>

