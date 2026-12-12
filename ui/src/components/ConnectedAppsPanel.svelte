<script lang="ts">
  import { api, apiErr } from '../lib/client';
  import {
    formatShortTimestamp,
    oauthGrantDisplayName,
    oauthGrantStatus,
    type OAuthGrant,
  } from '../lib/accounts';
  import { confirmAction, toast } from '../lib/ui.svelte';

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
      title: `Disconnect "${display.title}"?`,
      message: `Access and refresh tokens for "${display.title}" (approved by ${grant.approvedBy}) will stop working immediately.`,
      confirmLabel: 'Disconnect App',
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
    toast.ok(`Disconnected "${display.title}".`);
    await onChanged?.();
  }
</script>

<div class="card stack">
  <div class="between">
    <div>
      <h2 style="margin: 0 0 2px;">Connected OAuth Apps ({apps.length})</h2>
      <p class="muted" style="margin: 0; font-size: 12.5px;">
        Assistants and MCP clients authorized via OAuth. Tokens are never displayed.
      </p>
    </div>
    {#if loading}<span class="muted" style="font-size: 12px;">Loading…</span>{/if}
  </div>

  {#if !loading && apps.length === 0}
    <p class="muted" style="margin: 0;">No assistants or apps are currently connected through OAuth.</p>
  {:else}
    <div class="table-wrap">
      <table class="cards">
        <thead>
          <tr>
            <th>App</th>
            <th>Approved By</th>
            <th>Scopes</th>
            <th>Status</th>
            <th>Last Used</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          {#each apps as grant (grant.id)}
            {@const display = oauthGrantDisplayName(grant)}
            {@const status = oauthGrantStatus(grant)}
            {@const scopes = grant.scopes ?? []}
            <tr>
              <td>
                <strong>{display.title}</strong>
                {#if display.subtitle}
                  <div class="muted" style="font-size: 12px;"><code>{display.subtitle}</code></div>
                {/if}
              </td>
              <td data-label="Approved by">{grant.approvedBy}</td>
              <td data-label="Scopes" class="long">
                {#if scopes.length === 0}
                  <span class="muted">—</span>
                {:else}
                  <span class="row" style="gap: 4px;">
                    {#each scopes as scope}
                      <span class="badge">{scope}</span>
                    {/each}
                  </span>
                {/if}
              </td>
              <td data-label="Status">
                <span class="badge {status.tone}">{status.label}</span>
              </td>
              <td data-label="Last used" class="muted" style="font-size: 12px;">
                {grant.lastUsedAt ? formatShortTimestamp(grant.lastUsedAt) : `Connected ${formatShortTimestamp(grant.createdAt)}`}
              </td>
              <td class="actions">
                <button
                  type="button"
                  class="btn danger sm"
                  disabled={revokingId === grant.id}
                  onclick={() => revokeApp(grant)}
                >
                  {revokingId === grant.id ? 'Disconnecting…' : 'Revoke'}
                </button>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {/if}
</div>
