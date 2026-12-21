<script lang="ts">
  import { onMount } from 'svelte';
  import { api, type MCPToken, type MCPScope } from '$lib/api';
  import { t, localizeError } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { copyText, formatDate as fmtDate } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import {
    Plug, KeyRound, Plus, Copy, Trash2, RefreshCw, CheckCircle2
  } from '@lucide/svelte';

  const scopeKeys: MCPScope[] = ['read', 'triage', 'compose', 'send'];

  let endpoint = $state('');
  let tokens = $state<MCPToken[]>([]);
  let loading = $state(true);
  let loadError = $state('');

  let name = $state('');
  let scopes = $state<Record<MCPScope, boolean>>({
    read: true,
    triage: false,
    compose: false,
    send: false
  });
  let creating = $state(false);
  let createOpen = $state(false);

  let createdToken = $state('');
  let createdName = $state('');
  let createdCopied = $state(false);

  let revokeTarget = $state<MCPToken | null>(null);
  let revokeOpen = $state(false);
  let revoking = $state(false);

  onMount(() => {
    endpoint = `${window.location.origin}/mcp`;
    void loadTokens();
  });

  async function loadTokens() {
    loading = true;
    loadError = '';
    try {
      const res = await api.mcp.tokens();
      tokens = res.tokens || [];
    } catch (err) {
      loadError = t('settings.mcp.loadFailed', { reason: localizeError(err) });
    } finally {
      loading = false;
    }
  }

  function formatTime(iso?: string): string {
    if (!iso) return '';
    try {
      return fmtDate(iso, 'yyyy-MM-dd HH:mm', '');
    } catch {
      return iso;
    }
  }

  async function copyValue(value: string, markCreated = false) {
    if (!value) return;
    const ok = await copyText(value);
    if (!ok) {
      app.toast({ title: t('common.copyFailed'), variant: 'destructive' });
      return;
    }
    if (markCreated) createdCopied = true;
    app.toast({ title: t('common.copied'), variant: 'success', duration: 1600 });
  }

  async function createToken() {
    if (creating) return;
    const selected = scopeKeys.filter((key) => scopes[key]);
    if (selected.length === 0) {
      app.toast({ title: t('settings.mcp.scopeRequired'), variant: 'warning' });
      return;
    }
    creating = true;
    try {
      const trimmedName = name.trim();
      const res = await api.mcp.createToken({
        ...(trimmedName ? { name: trimmedName } : {}),
        scopes: selected
      });
      createdToken = res.token;
      createdName = res.mcpToken.name;
      createdCopied = false;
      name = '';
      scopes = { read: true, triage: false, compose: false, send: false };
      await loadTokens();
      createOpen = false;
    } catch (err) {
      app.toast({
        title: t('settings.mcp.createFailed', { reason: localizeError(err) }),
        variant: 'destructive'
      });
    } finally {
      creating = false;
    }
  }

  function hideCreatedToken() {
    createdToken = '';
    createdName = '';
    createdCopied = false;
  }

  function askRevoke(token: MCPToken) {
    revokeTarget = token;
    revokeOpen = true;
  }

  async function revokeToken() {
    const target = revokeTarget;
    if (!target || revoking) return;
    revoking = true;
    try {
      await api.mcp.revokeToken(target.id);
      revokeOpen = false;
      revokeTarget = null;
      app.toast({ title: t('settings.mcp.revoked'), variant: 'success' });
      await loadTokens();
    } catch (err) {
      revokeOpen = false;
      revokeTarget = null;
      app.toast({
        title: t('settings.mcp.revokeFailed', { reason: localizeError(err) }),
        variant: 'destructive'
      });
    } finally {
      revoking = false;
    }
  }
</script>

<div class="flex flex-col gap-4">
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <Plug class="size-4" aria-hidden="true" /> {t('settings.mcp.endpointTitle')}
        <HintTip text={t('settings.mcp.endpointIntro')} ariaLabel={t('common.helpLabel', { label: t('settings.mcp.endpointTitle') })} />
      </h2>
    </div>
    <p class="mt-2 text-xs text-muted-foreground">{t('settings.mcp.endpointIntro')}</p>
    <div class="mt-3 flex flex-wrap items-center gap-2 rounded-md border border-border bg-muted/20 px-3 py-2">
      <code class="min-w-0 flex-1 break-all font-mono text-xs">{endpoint || '/mcp'}</code>
      <Button variant="outline" size="sm" disabled={!endpoint} onclick={() => copyValue(endpoint)}>
        <Copy class="size-3.5" aria-hidden="true" /> {t('common.copy')}
      </Button>
    </div>
    <p class="mt-2 text-xs text-muted-foreground">{t('settings.mcp.reachableHint')}</p>
  </section>

  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <KeyRound class="size-4" aria-hidden="true" /> {t('settings.mcp.tokensTitle')}
        <HintTip text={t('settings.mcp.tokensIntro')} ariaLabel={t('common.helpLabel', { label: t('settings.mcp.tokensTitle') })} />
      </h2>
      <div class="flex flex-wrap items-center gap-1.5">
        <Button variant="ghost" size="sm" loading={loading} onclick={loadTokens}>
          <RefreshCw class="size-3.5" aria-hidden="true" /> {t('common.refresh')}
        </Button>
        <Button variant="primary" size="sm" onclick={() => { createOpen = true; }}>
          <Plus class="size-3.5" aria-hidden="true" /> {t('settings.mcp.createButton')}
        </Button>
      </div>
    </div>
    <p class="mt-2 text-xs text-muted-foreground">{t('settings.mcp.tokensIntro')}</p>

    {#if createdToken}
      <div class="mt-3 rounded-lg border border-warning-border bg-warning-bg p-3">
        <div class="flex flex-wrap items-start justify-between gap-2">
          <div class="min-w-0 flex-1">
            <h3 class="text-xs font-semibold">{t('settings.mcp.createdTitle')}</h3>
            <p class="mt-0.5 text-xs text-muted-foreground">{t('settings.mcp.createdBody')}</p>
          </div>
          <Button variant="ghost" size="sm" onclick={hideCreatedToken}>{t('settings.mcp.hideToken')}</Button>
        </div>
        <div class="mt-2 flex flex-wrap items-center gap-2 rounded-md border border-border bg-background px-3 py-2">
          <code class="min-w-0 flex-1 select-all break-all font-mono text-xs">{createdToken}</code>
          <Button variant="outline" size="sm" onclick={() => copyValue(createdToken, true)}>
            {#if createdCopied}<CheckCircle2 class="size-3.5" aria-hidden="true" />{:else}<Copy class="size-3.5" aria-hidden="true" />{/if}
            {createdCopied ? t('common.copied') : t('settings.mcp.copyToken')}
          </Button>
        </div>
        {#if createdName}
          <p class="mt-1.5 text-xs text-muted-foreground">{t('settings.mcp.createdFor', { name: createdName })}</p>
        {/if}
      </div>
    {/if}

    {#if loadError}
      <Banner variant="destructive" className="mt-4">
        {#snippet actions()}<Button variant="outline" size="sm" onclick={loadTokens}>{t('common.retry')}</Button>{/snippet}
        <span class="flex-1">{loadError}</span>
      </Banner>
    {:else if loading && tokens.length === 0}
      <div class="mt-4 flex flex-col gap-2">
        <Skeleton className="h-14 w-full" />
        <Skeleton className="h-14 w-full" />
      </div>
    {:else if tokens.length === 0}
      <p class="mt-4 text-xs text-muted-foreground">{t('settings.mcp.noTokens')}</p>
    {:else}
      <ul class="mt-4 flex flex-col gap-2">
        {#each tokens as token (token.id)}
          <li class="flex flex-wrap items-start gap-3 rounded-lg border border-border bg-muted/10 p-3">
            <div class="min-w-0 flex-1">
              <div class="flex flex-wrap items-center gap-1.5">
                <span class="text-xs font-medium">{token.name}</span>
                <code class="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">{token.tokenPrefix}…</code>
                {#each token.scopes as scope (scope)}
                  <Badge variant={scope === 'send' ? 'warning' : scope === 'read' ? 'success' : 'outline'}>{scope}</Badge>
                {/each}
              </div>
              <p class="mt-1 flex flex-wrap gap-x-3 gap-y-0.5 text-xs text-muted-foreground">
                <span>{t('settings.mcp.createdAt', { time: formatTime(token.createdAt) || '—' })}</span>
                <span>
                  {token.lastUsedAt
                    ? t('settings.mcp.lastUsed', { time: formatTime(token.lastUsedAt) })
                    : t('settings.mcp.neverUsed')}
                </span>
              </p>
            </div>
            <Button variant="ghost" size="sm" onclick={() => askRevoke(token)}>
              <Trash2 class="size-3.5" aria-hidden="true" /> {t('settings.mcp.revoke')}
            </Button>
          </li>
        {/each}
      </ul>
    {/if}
  </section>
</div>

<Dialog bind:open={createOpen} title={t('settings.mcp.createTitle')} description={t('settings.mcp.defaultHint')} size="md" closeOnOutsideClick={false}>
  <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void createToken(); }}>
    <label class="flex flex-col gap-1">
      <span class="label-text">{t('settings.mcp.nameLabel')}</span>
      <Input
        bind:value={name}
        placeholder={t('settings.mcp.namePlaceholder')}
        aria-label={t('settings.mcp.nameLabel')}
        maxlength={100}
      />
    </label>
    <fieldset class="flex flex-col gap-1.5">
      <legend class="label-text">{t('settings.mcp.scopesLabel')}</legend>
      <div class="grid gap-1.5 sm:grid-cols-2">
        {#each scopeKeys as key (key)}
          <label class="flex items-start gap-2 rounded-md border border-border px-2.5 py-2 text-xs">
            <Checkbox
              checked={scopes[key]}
              onCheckedChange={(checked) => { scopes[key] = checked; }}
              ariaLabel={t(`settings.mcp.scope.${key}.label`)}
            />
            <span class="min-w-0">
              <span class="block font-medium">{t(`settings.mcp.scope.${key}.label`)}</span>
              <span class="mt-0.5 block text-muted-foreground">{t(`settings.mcp.scope.${key}`)}</span>
            </span>
          </label>
        {/each}
      </div>
    </fieldset>
    <div class="flex flex-wrap justify-end gap-2 border-t border-border pt-3">
      <Button variant="ghost" type="button" disabled={creating} onclick={() => { createOpen = false; }}>{t('common.cancel')}</Button>
      <Button variant="primary" type="submit" loading={creating}>
        {creating ? t('settings.mcp.creating') : t('settings.mcp.createButton')}
      </Button>
    </div>
  </form>
</Dialog>

<AlertDialog
  bind:open={revokeOpen}
  title={t('settings.mcp.revokeTitle')}
  description={t('settings.mcp.revokeBody', { name: revokeTarget?.name || '' })}
  confirmLabel={t('settings.mcp.revoke')}
  cancelLabel={t('common.cancel')}
  destructive
  pending={revoking}
  onConfirm={revokeToken}
  onCancel={() => { revokeTarget = null; }}
/>
