<script lang="ts">
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { canChange, fail, toast } from '../lib/store.svelte';
  import type { Can, FolderPermsView, InsideCount, ListPerms, NamedPerm, PermChange, PermPreview, PermResult, PermRun } from '../lib/types';
  import Modal from './Modal.svelte';

  // Who may open one folder, and changing it (DESIGN.md, "Folder
  // permissions"). Changes are for admins; everyone else sees the words.
  let { path, onclose }: { path: string; onclose: () => void } = $props();

  type Kind = 'user' | 'group';
  // id is the uid or gid as read (-1 for a row added here).
  type Row = { kind: Kind; name: string; id: number; can: Can | ''; words: string; known: boolean };

  let view = $state<FolderPermsView | null>(null);
  let error = $state('');
  // The form: what the folder should have. Each starts as the folder has it.
  let owner = $state('');
  let group = $state('');
  let ownerCan = $state<Can | ''>('');
  let groupCan = $state<Can | ''>('');
  let othersCan = $state<Can | ''>('');
  let takeGroup = $state(false);
  let rows = $state<Row[]>([]);
  let defRows = $state<Row[]>([]);
  let recursive = $state(false);
  let hardLinks = $state(false);
  let adding = $state('');
  let addingCan = $state<Can>('r');
  let defAdding = $state('');
  let defAddingCan = $state<Can>('r');

  let preview = $state<PermPreview | null>(null);
  let previewError = $state('');
  let saving = $state(false);
  let run = $state<PermRun | null>(null);
  let done = $state<string[] | null>(null);

  const admin = $derived(canChange());
  const editable = $derived(admin && !!view?.canChange);
  const canWords: Record<Can, string> = { rw: 'Read and write', r: 'Read only', none: 'Nothing' };

  const toRows = (l: ListPerms | null): Row[] =>
    (l?.entries ?? []).map((e: NamedPerm) => ({ kind: e.kind, name: e.name, id: e.id, can: e.can, words: e.words, known: e.known }));

  function fill(v: FolderPermsView) {
    view = v;
    owner = v.owner.name;
    group = v.group.name;
    ownerCan = v.ownerCan.can;
    groupCan = v.groupCan.can;
    othersCan = v.othersCan.can;
    takeGroup = v.newFilesTakeGroup;
    rows = toRows(v);
    defRows = toRows(v.defaults);
    recursive = false;
    hardLinks = false;
    preview = null;
    previewError = '';
    // The last change to everything inside this folder shows when the
    // dialog opens; one going on is followed.
    if (v.run && (!run || (v.run.outcome === 'running' && run.outcome !== 'running'))) {
      run = v.run;
      if (v.run.outcome === 'running') watch();
    }
  }

  async function load() {
    error = '';
    try {
      fill(await api<FolderPermsView>('GET', 'folders/permissions?path=' + encodeURIComponent(path)));
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else error = a.message;
    }
  }
  $effect(() => {
    untrack(load);
  });

  const key = (r: { kind: Kind; name: string }) => `${r.kind}:${r.name}`;

  // The change is the difference between the form and what was read.
  function edits(before: Row[], after: Row[]) {
    const was = new Map(before.map((r) => [key(r), r]));
    const now = new Map(after.map((r) => [key(r), r]));
    const grant = after.filter((r) => r.can !== '' && was.get(key(r))?.can !== r.can).map((r) => ({ kind: r.kind, name: r.name, can: r.can as Can }));
    // An entry for id 0 shows as root, which is never named in a change: it
    // is taken out by its number, as one whose account is gone already is.
    const revoke = before.filter((r) => !now.has(key(r))).map((r) => ({ kind: r.kind, name: r.id === 0 ? '0' : r.name }));
    return { grant, revoke };
  }
  const change = $derived.by((): PermChange => {
    const v = view;
    if (!v) return {};
    const c: PermChange = {};
    if (owner !== v.owner.name) c.owner = owner;
    if (group !== v.group.name) c.group = group;
    if (ownerCan && ownerCan !== v.ownerCan.can) c.ownerCan = ownerCan;
    if (groupCan && groupCan !== v.groupCan.can) c.groupCan = groupCan;
    if (othersCan && othersCan !== v.othersCan.can) c.othersCan = othersCan;
    if (takeGroup !== v.newFilesTakeGroup) c.newFilesTakeGroup = takeGroup;
    const a = edits(toRows(v), rows);
    if (a.grant.length) c.grant = a.grant;
    if (a.revoke.length) c.revoke = a.revoke;
    const d = edits(toRows(v.defaults), defRows);
    if (d.grant.length) c.defaultGrant = d.grant;
    if (d.revoke.length) c.defaultRevoke = d.revoke;
    return c;
  });
  const empty = $derived(Object.keys(change).length === 0);

  // Ask the server what the change would do, shortly after the form settles.
  let asked = 0;
  $effect(() => {
    const body = { path, change: $state.snapshot(change), recursive, hardLinks: recursive && hardLinks };
    if (!editable || Object.keys(body.change).length === 0) {
      preview = null;
      previewError = '';
      return;
    }
    const n = ++asked;
    const t = setTimeout(async () => {
      try {
        const p = await api<PermPreview>('POST', 'folders/permissions/preview', body);
        if (n === asked) [preview, previewError] = [p, ''];
      } catch (err) {
        const a = asApiError(err);
        if (a.status === 401) {
          onclose();
          fail(a);
        } else if (n === asked) [preview, previewError] = [null, a.message];
      }
    }, 250);
    return () => clearTimeout(t);
  });

  // Who can still be added to a list: share users and groups not on it.
  const offer = (list: Row[]) => {
    const on = new Set(list.map(key));
    return [
      ...(view?.choices.users ?? []).filter((u) => !on.has('user:' + u)).map((u) => ({ value: 'user:' + u, label: u })),
      ...(view?.choices.groups ?? []).filter((g) => !on.has('group:' + g)).map((g) => ({ value: 'group:' + g, label: 'group ' + g })),
    ];
  };
  function add(list: Row[], value: string, can: Can) {
    const [kind, name] = [value.slice(0, value.indexOf(':')) as Kind, value.slice(value.indexOf(':') + 1)];
    list.push({ kind, name, id: -1, can, words: '', known: true });
  }

  async function save(e: SubmitEvent) {
    e.preventDefault();
    if (!view || empty) return;
    saving = true;
    error = '';
    try {
      const res = await api<PermResult>('PUT', 'folders/permissions', { path, version: view.version, change: $state.snapshot(change), recursive, hardLinks: recursive && hardLinks });
      done = res.changes;
      if (res.run) {
        run = res.run;
        watch();
      } else toast(`Changed who may open ${path}.`);
      await load();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else error = a.message;
    }
    saving = false;
  }

  // While a change to everything inside goes on, its record is read every
  // second, until the run ends or the dialog closes.
  let timer: ReturnType<typeof setInterval> | undefined;
  function watch() {
    clearInterval(timer);
    timer = setInterval(async () => {
      try {
        const r = await api<{ run: PermRun | null }>('GET', 'folders/permissions/run');
        if (r.run && r.run.path === path) run = r.run;
        if (!r.run || r.run.outcome !== 'running') {
          clearInterval(timer);
          await load();
        }
      } catch (err) {
        clearInterval(timer);
        error = asApiError(err).message;
      }
    }, 1000);
  }
  $effect(() => () => clearInterval(timer));

  async function stop() {
    try {
      await api('POST', 'folders/permissions/run/stop');
    } catch (err) {
      error = asApiError(err).message;
    }
  }

  // The hard-link choice shows once the preview found some, and stays while
  // it is ticked.
  const linksFound = $derived(recursive && ((preview?.inside?.hardLinks ?? 0) > 0 || hardLinks));
  const percent = (r: PermRun) => (r.total > 0 ? Math.min(100, Math.round((100 * r.progress.done) / r.total)) : 0);
  const running = $derived(run?.outcome === 'running');
</script>

{#snippet levelSelect(label: string, value: Can | '', words: string, set: (v: Can | '') => void, disabled = false)}
  <select aria-label={label} {disabled} value={value} onchange={(e) => set(e.currentTarget.value as Can | '')}>
    {#if value === '' || !['rw', 'r', 'none'].includes(value)}<option value="">As it is ({words})</option>{/if}
    {#each ['rw', 'r', 'none'] as c (c)}<option value={c}>{canWords[c as Can]}</option>{/each}
  </select>
{/snippet}

{#snippet names(n: InsideCount)}
  {#if (n.failures ?? []).length}
    <details class="perm-names" open>
      <summary>Not changed ({n.failed.toLocaleString()}{n.failed > (n.failures ?? []).length ? `, the first ${(n.failures ?? []).length} named` : ''})</summary>
      <ul>{#each n.failures ?? [] as f (f)}<li><code>{f}</code></li>{/each}</ul>
    </details>
  {/if}
  {#if !n.hardLinksIncluded && (n.hardLinkNames ?? []).length}
    <details class="perm-names">
      <summary>Hard links left as they are ({n.hardLinks.toLocaleString()}{n.hardLinks > (n.hardLinkNames ?? []).length ? `, the first ${(n.hardLinkNames ?? []).length} named` : ''})</summary>
      <ul>{#each n.hardLinkNames ?? [] as f (f)}<li><code>{f}</code></li>{/each}</ul>
    </details>
  {/if}
  {#if (n.skippedNames ?? []).length}
    <details class="perm-names">
      <summary>Left as they are ({n.skipped.toLocaleString()}{n.skipped > (n.skippedNames ?? []).length ? `, the first ${(n.skippedNames ?? []).length} named` : ''})</summary>
      <ul>{#each n.skippedNames ?? [] as f (f)}<li><code>{f}</code></li>{/each}</ul>
    </details>
  {/if}
{/snippet}

{#snippet entries(list: Row[], title: string, empty: string)}
  <div class="perm-list" role="group" aria-label={title}>
    {#each list as r, i (key(r))}
      <div class="perm-row">
        <span class="who"><b>{r.name}</b> <small>{r.kind === 'group' ? 'group' : 'user'}{r.known ? '' : ', no name on this host'}</small></span>
        {#if editable}
          {@render levelSelect(`What ${r.name} may do`, r.can, r.words, (v) => (r.can = v))}
          <button class="btn quiet" type="button" aria-label={`Remove ${r.name}`} onclick={() => list.splice(i, 1)}>Remove</button>
        {:else}
          <span class="level">{r.words}</span>
        {/if}
      </div>
    {:else}
      <p class="muted small">{empty}</p>
    {/each}
  </div>
{/snippet}

<Modal kind="editor" label={`Who may open ${path}`} {onclose}>
  <form method="dialog" novalidate onsubmit={save} class="perms">
    <div class="bar">
      <h2>Who may open this folder</h2>
      <div class="spacer"></div>
      <button class="btn quiet" type="button" onclick={onclose}>Close</button>
    </div>

    <div class="body">
      <div class="fields">
        <div class="group">
          <p class="path here">{path}</p>
          {#if view}
            <dl class="perm-now">
              <div><dt>Owner <b>{view.owner.name}</b></dt><dd>{view.ownerCan.words}</dd></div>
              <div><dt>Group <b>{view.group.name}</b></dt><dd>{view.groupCan.words}{#if view.mask && view.mask.bits < view.groupCan.bits}, cut to {view.mask.words} by the access list{/if}</dd></div>
              {#each view.entries ?? [] as e (e.kind + e.name)}
                <div><dt>{e.kind === 'group' ? 'Group' : 'User'} <b>{e.name}</b></dt><dd>{e.words}{#if e.cutByMask}, cut to {e.effective.words} by the access list's limit{/if}</dd></div>
              {/each}
              <div><dt>Everyone else</dt><dd>{view.othersCan.words}</dd></div>
            </dl>
            <p class="muted small">
              Mode <code>{view.mode}</code>{#if view.newFilesTakeGroup}; new files take this folder's group{/if}{#if view.setuid}; set-user-ID is set{/if}{#if view.sticky}; only owners may delete or rename{/if}{#if view.filesystem}; on {view.filesystem}{/if}.
              {#if view.shares.length}In share {view.shares.join(', ')}.{/if}
            </p>
            {#if view.defaults}
              <p class="small"><b>New files and folders inside get</b>: owner {view.defaults.ownerCan.words}, group {view.defaults.groupCan.words}, everyone else {view.defaults.othersCan.words}{#each view.defaults.entries ?? [] as e (e.kind + e.name)}, {e.kind === 'group' ? 'group ' : ''}{e.name} {e.words}{/each}.</p>
            {/if}
            {#if !view.acls && view.aclNote}<p class="verdict hint">{view.aclNote}</p>{/if}
            {#if !view.canChange && view.whyNot}<p class="verdict hint">{view.whyNot}</p>{/if}
            {#each view.warnings as w (w)}<p class="verdict caution">{w}</p>{/each}
            {#each view.notes as n (n)}<p class="verdict hint">{n}</p>{/each}
            {#if view.runError}<p class="error">{view.runError}</p>{/if}
          {:else if !error}
            <p class="muted">Reading the folder…</p>
          {/if}
        </div>

        {#if view && editable}
          <fieldset>
            <h3>Change</h3>
            {#if view.choices.usersError}<p class="error">{view.choices.usersError}</p>{/if}
            {#if view.choices.groupsError}<p class="error">{view.choices.groupsError}</p>{/if}
            <div class="pair">
              <label class="field"><span>Owner</span>
                <select bind:value={owner}>
                  {#if !view.choices.users.includes(view.owner.name)}<option value={view.owner.name}>{view.owner.name} (as it is)</option>{/if}
                  {#each view.choices.users as u (u)}<option value={u}>{u}</option>{/each}
                </select>
              </label>
              <label class="field"><span>The owner may</span>
                {@render levelSelect('The owner may', ownerCan, view.ownerCan.words, (v) => (ownerCan = v))}
              </label>
            </div>
            <div class="pair">
              <label class="field"><span>Group</span>
                <select bind:value={group}>
                  {#if !view.choices.groups.includes(view.group.name)}<option value={view.group.name}>{view.group.name} (as it is)</option>{/if}
                  {#each view.choices.groups as g (g)}<option value={g}>{g}</option>{/each}
                </select>
              </label>
              <label class="field"><span>Its members may</span>
                {@render levelSelect('Its members may', groupCan, view.groupCan.words, (v) => (groupCan = v))}
              </label>
            </div>
            <div class="pair">
              <label class="field"><span>Everyone else may</span>
                {@render levelSelect('Everyone else may', othersCan, view.othersCan.words, (v) => (othersCan = v))}
              </label>
              <label class="check tall"><input type="checkbox" aria-label="New files take this folder's group" bind:checked={takeGroup} />
                <span>New files take this folder's group <small>Otherwise they take the group of whoever makes them.</small></span></label>
            </div>

            {#if view.acls}
              <h3>Access list</h3>
              <p class="hint">For a person or group other than the owner and the group.</p>
              {@render entries(rows, 'Access list', 'No one else is listed.')}
              {#if offer(rows).length}
                <div class="perm-add">
                  <select aria-label="Add to the access list" bind:value={adding}>
                    <option value="">Add a person or group…</option>
                    {#each offer(rows) as o (o.value)}<option value={o.value}>{o.label}</option>{/each}
                  </select>
                  <select aria-label="What they may do" bind:value={addingCan}>
                    {#each ['rw', 'r', 'none'] as c (c)}<option value={c}>{canWords[c as Can]}</option>{/each}
                  </select>
                  <button class="btn" type="button" disabled={!adding} onclick={() => { add(rows, adding, addingCan); adding = ''; }}>Add</button>
                </div>
              {/if}

              <details open={defRows.length > 0}>
                <summary>What new files and folders inside get</summary>
                {@render entries(defRows, 'Inherited access list', 'Nothing extra: new files follow the settings of whoever makes them.')}
                {#if offer(defRows).length}
                  <div class="perm-add">
                    <select aria-label="Add to what is inherited" bind:value={defAdding}>
                      <option value="">Add a person or group…</option>
                      {#each offer(defRows) as o (o.value)}<option value={o.value}>{o.label}</option>{/each}
                    </select>
                    <select aria-label="What they get" bind:value={defAddingCan}>
                      {#each ['rw', 'r', 'none'] as c (c)}<option value={c}>{canWords[c as Can]}</option>{/each}
                    </select>
                    <button class="btn" type="button" disabled={!defAdding} onclick={() => { add(defRows, defAdding, defAddingCan); defAdding = ''; }}>Add</button>
                  </div>
                {/if}
              </details>
            {/if}

            <label class="check tall"><input type="checkbox" aria-label="Make the same change to everything inside" bind:checked={recursive} />
              <span>Make the same change to everything inside <small>Up to {view.limit.toLocaleString()} files, folders and links. It cannot be undone as a whole.</small></span></label>
            {#if linksFound}
              <label class="check tall"><input type="checkbox" aria-label="Also change files with another name elsewhere" bind:checked={hardLinks} />
                <span>Also change files with another name elsewhere <small>These files are hard links: changing one changes it under its other names too, which may be outside this folder. Leave this off unless you know where they are, such as a media library that links in its downloads.</small></span></label>
            {/if}
          </fieldset>
        {:else if view && !admin}
          <p class="hint">Only an admin can change these.</p>
        {/if}
      </div>

      <div class="written">
        <h3>What changes</h3>
        {#if run}
          <div class="perm-run" role="status">
            {#if run.outcome === 'running'}
              <p><b>Going on</b>: {run.progress.done.toLocaleString()} of {run.total.toLocaleString()} looked at, {run.progress.changed.toLocaleString()} changed.</p>
            {:else}
              <p><b>Everything inside.</b> {run.message}</p>
            {/if}
            {#if run.outcome === 'running'}
              <progress max="100" value={percent(run)}>{percent(run)}%</progress>
              {#if admin}<button class="btn" type="button" onclick={stop}>Stop</button>{/if}
            {/if}
            {@render names(run.progress)}
          </div>
        {/if}
        {#if done}
          <p class="hint">Changed:</p>
          <ul class="perm-changes">{#each done as c (c)}<li>{c}</li>{/each}</ul>
        {/if}
        {#if previewError}
          <p class="verdict">{previewError}</p>
        {:else if preview}
          <ul class="perm-changes">{#each preview.changes as c (c)}<li>{c}</li>{/each}</ul>
          {#each preview.warnings ?? [] as w (w)}<p class="verdict caution">{w}</p>{/each}
          {#if preview.undo}<p class="verdict">{preview.undo}</p>{/if}
          {#if preview.inside}{@render names(preview.inside)}{/if}
        {:else if !done && !run}
          <p class="hint">{editable ? 'Change something on the left to see here what it does.' : 'Nothing is being changed.'}</p>
        {/if}
      </div>
    </div>

    <p class="error" role="alert">{error}</p>
    <div class="foot">
      <a class="btn quiet" href="#/help/permissions" target="_blank" rel="noopener">Help</a>
      <div class="spacer"></div>
      <button class="btn" type="button" onclick={onclose}>{editable ? 'Cancel' : 'Close'}</button>
      {#if editable}
        <button class="btn primary" type="submit" disabled={empty || saving || running || !preview}>
          {recursive ? 'Change this and everything inside' : 'Change permissions'}</button>
      {/if}
    </div>
  </form>
</Modal>
