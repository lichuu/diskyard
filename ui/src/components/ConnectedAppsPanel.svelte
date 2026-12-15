<script lang="ts">
  import { api, apiErr } from '../lib/client';
  import {
    formatShortTimestamp,
    oauthGrantDisplayName,
    oauthGrantStatus,
    type OAuthGrant,
  } from '../lib/accounts';
  import { agoWords, lowerFirst } from '../lib/people';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import { scopeWords } from '../lib/system';
  import StorageMenu from './StorageMenu.svelte';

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

  function usedWords(grant: OAuthGrant): string {
    const at = grant.lastUsedAt || grant.createdAt;
    const words = agoWords(at) || formatShortTimestamp(at);
    return grant.lastUsedAt ? `Used ${words}` : `Connected ${words}`;
  }
</script>

<section class="stack" aria-labelledby="apps-h">
  <h2 id="apps-h">Connected apps</h2>
  {#if loading && apps.length === 0}
    <p class="muted flat">Loading…</p>
  {:else if apps.length === 0}
    <p class="muted small flat">None. Apps you approve from an AI assistant show up here.</p>
  {:else}
    <ul class="rows apps" aria-label="Connected apps">
      {#each apps as grant (grant.id)}
        {@const display = oauthGrantDisplayName(grant)}
        {@const expired = oauthGrantStatus(grant).tone === 'bad'}
        <li class="row" data-app={display.title}>
          <div class="row-line">
            <span aria-hidden="true"></span>
            <span class="row-title" title={display.subtitle || display.title}>{display.title}</span>
            <span class="row-cell wide">{scopeWords(grant.scopes)}</span>
            <span class="row-cell wide muted" title={grant.approvedBy}>Approved by {grant.approvedBy}</span>
            <span class="row-cell wide muted">{usedWords(grant)}</span>
            <!-- Phones: the same facts joined under the name. -->
            <span class="row-cell joined">{scopeWords(grant.scopes)}<span class="muted">, approved by {grant.approvedBy}, {lowerFirst(usedWords(grant))}</span></span>
            <span class="row-end">
              {#if expired}<span class="badge bad">Expired</span>{/if}
              <StorageMenu
                label="Actions for {display.title}"
                items={[{ id: 'revoke', label: 'Revoke', danger: true }]}
                disabled={revokingId === grant.id}
                onPick={() => setTimeout(() => void revokeApp(grant), 0)}
              />
            </span>
          </div>
        </li>
      {/each}
    </ul>
  {/if}
</section>

<style>
  h2 { margin: 0; font-size: 16px; }
  .flat { margin: 0; }
  .apps { --row-cols: 20px minmax(0, 1fr) minmax(0, 1.1fr) minmax(0, 1.7fr) minmax(0, 1fr) 104px; }
  .joined { display: none; }
  .row-end > .badge { white-space: nowrap; }
  @media (max-width: 640px) {
    .apps .row-title { white-space: normal; overflow-wrap: anywhere; }
    .wide { display: none; }
    .joined { display: block; white-space: normal; overflow-wrap: anywhere; line-height: 1.4; }
  }
</style>
