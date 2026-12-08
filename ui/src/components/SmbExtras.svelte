<script lang="ts" module>
  import { api } from '../lib/api';
  import type { SmbOption } from '../lib/types';

  // The list of settings the server allows is the same for every share.
  let catalogue: Promise<SmbOption[]> | null = null;
  const options = () => (catalogue ??= api<{ options: SmbOption[] }>('GET', 'smb/options').then((r) => r.options).catch(() => ((catalogue = null), [])));
</script>

<script lang="ts">
  // Two switches that write a tested set of Samba settings, and a picker for
  // single settings from the list the server allows.
  import type { SMB } from '../lib/types';

  let { smb }: { smb: SMB } = $props();
  let all = $state<SmbOption[]>([]);
  options().then((o) => (all = o));

  const extra = $derived(smb.extra ?? {});
  const chosen = $derived(Object.keys(extra).sort());
  const byName = $derived(new Map(all.map((o) => [o.name, o])));
  const groups: [string, string][] = [['files', 'Files and names'], ['access', 'Who may connect'], ['permissions', 'Permissions'], ['performance', 'Speed and safety']];
  const free = $derived(all.filter((o) => !(o.name in extra)));
  const hints: Record<string, string> = {
    mode: 'Four digits, such as 0660.',
    hosts: 'Addresses or networks, separated by spaces.',
    patterns: 'Names between slashes, such as /*.tmp/Thumbs.db/.',
    users: 'Account names separated by spaces; @name for a group.',
  };

  function add(name: string) {
    const o = byName.get(name);
    if (!o) return;
    smb.extra = { ...extra, [name]: o.kind === 'boolean' ? (o.default === 'yes' ? 'no' : 'yes') : o.default };
  }
  function set(name: string, value: string) {
    smb.extra = { ...extra, [name]: value };
  }
  function drop(name: string) {
    const rest = { ...extra };
    delete rest[name];
    smb.extra = Object.keys(rest).length ? rest : null;
  }
</script>

<label class="check tall">
  <input type="checkbox" aria-label="Use Windows permissions" checked={!!smb.windowsAcls} onchange={(e) => (smb.windowsAcls = e.currentTarget.checked)} />
  <span>Use Windows permissions
    <small>People set who may open each file and folder from the Security tab in Windows, and Samba keeps those lists exactly.</small></span>
</label>

<label class="check tall">
  <input type="checkbox" aria-label="Keep a log of changes" checked={!!smb.audit} onchange={(e) => (smb.audit = e.currentTarget.checked)} />
  <span>Keep a log of changes
    <small>Records who made, renamed or deleted each file over SMB, in the server’s journal.</small></span>
</label>

<details open={chosen.length > 0}>
  <summary>More Samba settings{chosen.length ? ` (${chosen.length})` : ''}</summary>
  <div class="group extras">
    <p class="hint">For the rare case the switches above do not cover. Each one is checked before it is written, and the preview of the file shows the result.</p>
    {#each chosen as name (name)}
      {@const o = byName.get(name)}
      <div class="extra">
        <label class="field">
          <span>{name}</span>
          {#if o && (o.kind === 'boolean' || o.kind === 'enum') && o.values}
            <select aria-label={name} value={extra[name]} onchange={(e) => set(name, e.currentTarget.value)}>
              {#each o.values as v (v)}<option value={v}>{v}</option>{/each}
            </select>
          {:else if o?.kind === 'integer'}
            <input type="number" aria-label={name} min={o.min ?? undefined} max={o.max ?? undefined} value={extra[name]} oninput={(e) => set(name, e.currentTarget.value)} />
          {:else}
            <input type="text" class="path" aria-label={name} value={extra[name]} oninput={(e) => set(name, e.currentTarget.value)} spellcheck="false" autocomplete="off" />
          {/if}
          {#if o}<span class="hint">{o.description}{hints[o.kind] ? ` ${hints[o.kind]}` : ''}</span>{/if}
        </label>
        <button class="btn quiet danger" type="button" aria-label={`Remove ${name}`} onclick={() => drop(name)}>Remove</button>
      </div>
    {/each}
    {#if free.length}
      <label class="field">
        <span>Add a setting</span>
        <select aria-label="Add a setting" value="" onchange={(e) => { add(e.currentTarget.value); e.currentTarget.value = ''; }}>
          <option value="">Choose one…</option>
          {#each groups as [id, title] (id)}
            <optgroup label={title}>
              {#each free.filter((o) => o.group === id) as o (o.name)}<option value={o.name}>{o.name}</option>{/each}
            </optgroup>
          {/each}
        </select>
      </label>
    {/if}
  </div>
</details>
