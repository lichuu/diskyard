<script lang="ts">
  import type { BackupProgram } from '../lib/jobEdit';

  // Which program makes, or checks, a restic-format backup. value is ''
  // until the server has said which one a new job uses.
  let {
    value = $bindable(),
    name,
    onpick,
  }: { value: BackupProgram | ''; name: string; onpick?: () => void } = $props();

  const programs: [BackupProgram, string][] = [
    ['rustic', 'Rustic'],
    ['restic', 'restic'],
  ];
</script>

<div role="radiogroup" aria-label="Program">
  <span class="field-title">Program</span>
  <div class="choices short">
    {#each programs as [v, label] (v)}
      <label class={['choice', { picked: value === v }]}>
        <input type="radio" {name} value={v} checked={value === v} onchange={() => { value = v; onpick?.(); }} />
        <span>{label}</span>
      </label>
    {/each}
  </div>
</div>
