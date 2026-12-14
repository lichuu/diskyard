<script lang="ts">
  import { api, apiErr } from '../lib/client';
  import {
    formatShortTimestamp,
    oauthGrantDisplayName,
    oauthGrantStatus,
    type OAuthGrant,
  } from '../lib/accounts';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import { scopeWords } from '../lib/system';
  import MoreMenu from './MoreMenu.svelte';

  let {
    apps = [],
    loading = false,
    onChanged,
  }: {
    apps?: OAuthGrant[];
    loading?: boolean;
    onChanged?: () => void | Promise<void>;
  } = $props();

  let revokingId = $state<string | null>(null);

  async function revokeApp(grant: OAuthGrant) {
    const display = oauthGrantDisplayName(grant);
    const ok = await confirmAction({
      title: `Revoke "${display.title}"?`,
      message: `"${display.title}" (approved by ${grant.approvedBy}) loses access at once.`,
      confirmLabel: 'Revoke',
      danger: true,
    });
    if (!ok) return;

    revokingId = grant.id;
    const res = await api.DELETE('/api/v1/oauth/apps/{id}', {
      params: { path: { id: grant.id } },
    });
    revokingId = null;
    if (res.error) {
      toast.err(apiErr(res.error));
      return;
    }
    toast.ok(`Revoked "${display.title}".`);
    await onChanged?.();
  }

  const PILL = { ok: { cls: 'on', label: 'Active' }, warn: { cls: '', label: 'Idle' }, bad: { cls: 'broken', label: 'Expired' } } as const;
</script>

<div class="stack">
  <h2>Connected apps</h2>
  {#if loading && apps.length === 0}
    <p class="muted flat">Loading…</p>
  {:else if apps.length === 0}
    <div class="card empty">
      <strong>No apps connected</strong>
      <span class="muted">Apps you approve from an AI assistant show up here.</span>
    </div>
  {:else}
    <ul class="cards-grid">
      {#each apps as grant (grant.id)}
        {@const display = oauthGrantDisplayName(grant)}
        {@const pill = PILL[oauthGrantStatus(grant).tone]}
        <li class="card">
          <div class="card-top">
            <span class="card-title">{display.title}</span>
            <span class="badge state {pill.cls}">{pill.label}</span>
          </div>
          <span>{scopeWords(grant.scopes)}</span>
          <span class="muted small">
            Approved by {grant.approvedBy} · {grant.lastUsedAt ? `used ${formatShortTimestamp(grant.lastUsedAt)}` : `connected ${formatShortTimestamp(grant.createdAt)}`}
            {#if display.subtitle}<br /><span class="path">{display.subtitle}</span>{/if}
          </span>
          <div class="card-acts">
            <MoreMenu
              actions={[{ id: 'revoke', label: 'Revoke', hint: 'Stops this app working now', danger: true }]}
              disabled={revokingId === grant.id}
              onPick={() => revokeApp(grant)}
            />
          </div>
        </li>
      {/each}
    </ul>
  {/if}
</div>

<style>
  h2 { margin: 0; font-size: 16px; }
  .flat { margin: 0; }
</style>
