<script lang="ts">
  import { api } from '../lib/client';
  import { activityCharts } from '../lib/activity';
  import { latestMetricVal, svgPoints } from '../lib/helpers';
  import type { components } from '../lib/api.gen';

  type MetricsHistory = components['schemas']['MetricsHistory'];
  let metrics = $state<MetricsHistory | null>(null);

  async function load() {
    if (document.visibilityState !== 'visible') return;
    const res = await api.GET('/api/v1/metrics/history', { params: { query: { range: '1h' } } }).catch(() => null);
    if (res?.data) metrics = res.data;
  }

  $effect(() => {
    void load();
    const timer = setInterval(load, 15_000);
    return () => clearInterval(timer);
  });
</script>

{#if metrics}
  <a class="side-activity" href="#/overview" aria-label="Activity in the last hour, open Overview">
    {#each activityCharts as ch}
      {@const pts = metrics.series?.[ch.key]}
      {#if ch.key !== 'storage_used_pct' && (pts?.length ?? 0) > 0}
        <span class="sa-row">
          <span class="sa-label">{'short' in ch ? ch.short : ch.label}</span>
          <span class="sa-val">{latestMetricVal(pts, ch.unit)}</span>
          <svg viewBox="0 0 196 22" preserveAspectRatio="none" aria-hidden="true">
            <polyline fill="none" stroke={ch.color} stroke-width="1.4" vector-effect="non-scaling-stroke" points={svgPoints(pts, 196, 22, 3)} />
          </svg>
        </span>
      {/if}
    {/each}
  </a>
{/if}

<style>
  .side-activity { display: grid; gap: 9px; margin-top: auto; padding: 12px 10px 4px; border-top: 1px solid var(--border); color: inherit; text-decoration: none; }
  .sa-row { display: grid; grid-template-columns: 1fr auto; gap: 1px 8px; font-size: 12px; }
  .sa-label { color: var(--muted); }
  .sa-val { font-weight: 600; font-variant-numeric: tabular-nums; }
  svg { grid-column: 1 / -1; width: 100%; height: 22px; display: block; }
  .side-activity:hover .sa-label { color: var(--text); }
  @media (max-width: 780px), (max-height: 620px) {
    .side-activity { display: none; }
  }
</style>
