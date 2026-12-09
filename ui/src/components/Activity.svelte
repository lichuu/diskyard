<script lang="ts">
  import { onMount } from 'svelte';
  import { api } from '../lib/api';
  import { fail, onLive } from '../lib/store.svelte';
  import { ago, when, actorName } from '../lib/format';
  import type { AuditEntry } from '../lib/types';

  let entries = $state<AuditEntry[] | null>(null);

  async function load() {
    try {
      entries = (await api<{ entries: AuditEntry[] }>('GET', 'audit?limit=200')).entries;
    } catch (err) {
      fail(err);
    }
  }
  onMount(() => {
    load();
    return onLive('state', load);
  });

  // What happened, as a sentence after the actor's name.
  function what(e: AuditEntry): string {
    const t = e.target;
    switch (e.action) {
      case 'share.create': return `added share ${t}`;
      case 'share.update': return `changed share ${t}`;
      case 'share.delete': return `deleted share ${t}`;
      case 'apply': return 'wrote the files again';
      case 'user.add': return `added user ${t}`;
      case 'user.password': return `changed the password for ${t}`;
      case 'user.delete': return `deleted user ${t}`;
      case 'login': return 'signed in';
      case 'login.failed': return 'failed to sign in';
      case 'logout': return 'signed out';
      case 'reset': return 'put the sample data back';
      case 'folder.perms': return `changed the permissions of ${t}`;
      case 'folder.perms.inside': return `changed everything inside ${t}`;
      case 'folder.perms.stop': return t ? `stopped the change to everything inside ${t}` : 'stopped a change to everything inside a folder';
      default: return `${e.action} ${t}`.trim();
    }
  }

  const why: Record<string, string> = {
    invalid: 'refused: not valid',
    stale: 'refused: the shares had changed',
    in_use: 'refused: still in use',
    not_found: 'refused: not found',
    busy: 'refused: another change was running',
    forbidden: 'refused: not allowed',
    unauthorized: 'refused: wrong password',
    rate_limited: 'refused: too many attempts',
    internal: 'failed on the server',
    stopped: 'stopped part way',
    partial: 'some could not be changed',
    running: 'refused: another change was going on',
  };
  const vias: Record<string, string> = { web: 'Web', cli: 'Command line', mcp: 'MCP', 'demo-reset': 'Demo' };
</script>

<div class="heading">
  <div>
    <h1>Activity</h1>
    <p>Every change and sign-in, newest first.</p>
  </div>
</div>

{#if entries === null}
  <p class="muted">Reading the log…</p>
{:else if entries.length === 0}
  <p class="muted">Nothing has happened yet.</p>
{:else}
  <ol class="deck activity">
    {#each entries as e, i (i)}
      {@const by = actorName(e.actor)}
      <li class={e.outcome === 'ok' ? '' : 'refused'}>
        <span class="what"><strong title={by.full || undefined}>{by.name}</strong> {what(e)}{#if e.outcome !== 'ok'}<span class="why">{why[e.outcome] ?? e.outcome}</span>{/if}{#if e.detail}<span class="detail">{e.detail}</span>{/if}</span>
        <span class="note">{vias[e.via] ?? e.via}</span>
        <time class="note" datetime={e.time} title={when(e.time)}>{ago(e.time)}</time>
      </li>
    {/each}
  </ol>
{/if}
