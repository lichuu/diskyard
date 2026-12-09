<script lang="ts">
  // A small line for one disk or interface, on a scale shared by its
  // neighbours so they can be compared at a glance. Decoration: the numbers
  // beside it say the same in words.
  import { runs } from '../lib/perf';

  let { lines, max, cursor = null }: { lines: { values: (number | null)[]; slot: 1 | 2 }[]; max: number; cursor?: number | null } = $props();
  const H = 34;
  let width = $state(0);
  const n = $derived(lines[0]?.values.length ?? 0);
  const x = (i: number) => ((i + 0.5) / Math.max(1, n)) * width;
  const y = (v: number) => 2 + (1 - Math.min(v, max) / (max || 1)) * (H - 4);
  function d(values: (number | null)[]): string {
    return runs(values)
      .map((r) => (r.length === 1 ? `M${x(r[0][0]) - 1} ${y(r[0][1])}h2` : r.map(([i, v], k) => `${k ? 'L' : 'M'}${x(i).toFixed(1)} ${y(v).toFixed(1)}`).join('')))
      .join('');
  }
</script>

<div class="perf-spark" bind:clientWidth={width} aria-hidden="true">
  {#if width > 0}
    <svg width={width} height={H}>
      <line class="perf-grid" x1="0" x2={width} y1={H - 2} y2={H - 2} />
      {#each lines as l, k (k)}<path class={`perf-line thin s${l.slot}`} d={d(l.values)} />{/each}
      {#if cursor != null}<line class="perf-cursor" x1={x(cursor)} x2={x(cursor)} y1="0" y2={H} />{/if}
    </svg>
  {/if}
</div>
