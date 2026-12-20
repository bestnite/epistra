<script lang="ts">
  import { onMount } from 'svelte';
  import { api, type MailboxView, type SettingsResponse, type StatusResponse } from '$lib/api';
  import { t, localizeError, formatNumber } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { formatBytes, formatDate } from '$lib/utils';
  import RegistryFields from '$lib/components/settings/RegistryFields.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import { Database, Trash2, RefreshCw, TriangleAlert, Globe, HardDrive } from '@lucide/svelte';

  let {
    response,
    mailboxId = '',
    mailboxes = [],
    onSaved,
    dirty = $bindable(false)
  }: {
    response: SettingsResponse;
    mailboxId?: string;
    mailboxes?: MailboxView[];
    onSaved: (resp: SettingsResponse) => void;
    dirty?: boolean;
  } = $props();

  let status = $state<StatusResponse | null>(null);
  let statusLoading = $state(true);
  let statusError = $state('');
  let working = $state<'clear' | 'rebuild' | ''>('');
  let confirmClear = $state(false);
  let confirmRebuild = $state(false);

  onMount(() => { void loadStatus(); });

  async function loadStatus() {
    statusLoading = true;
    statusError = '';
    try {
      status = await api.status();
    } catch (err) {
      statusError = localizeError(err);
    } finally {
      statusLoading = false;
    }
  }

  async function doClear() {
    if (working) return;
    working = 'clear';
    confirmClear = false;
    try {
      const res = await api.maintenance.clearCache(mailboxId || undefined);
      app.toast({ title: t('settings.cache.cleared', { count: res.cleared }), variant: 'success' });
      await loadStatus();
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      working = '';
    }
  }

  async function doRebuild() {
    if (working) return;
    working = 'rebuild';
    confirmRebuild = false;
    try {
      await api.maintenance.rebuildCache(mailboxId || undefined);
      app.toast({ title: t('settings.cache.rebuildStarted'), variant: 'success' });
      await loadStatus();
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      working = '';
    }
  }

  const targetLabel = $derived(mailboxId ? mailboxes.find((m) => m.id === mailboxId)?.name || mailboxId : t('settings.cache.allMailboxes'));
  const cache = $derived(status?.cache || null);
</script>

<div class="flex flex-col gap-4">
  <!-- Sync interval affected mailboxes preview -->
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <div>
        <h2 class="text-sm font-semibold">{t('settings.affectedMailboxes')}</h2>
        <p class="mt-0.5 text-[11px] text-muted-foreground">{t('settings.background.intervalPreviewHint')}</p>
      </div>
      <Badge variant="outline">{t('settings.affectedMailboxesHint', { count: mailboxes.length })}</Badge>
    </div>
    {#if mailboxes.length === 0}
      <p class="mt-2 text-xs text-muted-foreground">{t('settings.affectedNone')}</p>
    {:else}
      <div class="mt-2 flex flex-wrap gap-1.5">
        {#each mailboxes as m (m.id)}
          <span class="inline-flex max-w-full items-center gap-1 rounded-full border border-border bg-muted/40 px-2 py-0.5 text-[11px]">
            <Globe class="size-3 shrink-0 text-muted-foreground" aria-hidden="true" />
            <span class="truncate">{m.name}</span>
            {#if m.id === mailboxId}<span class="text-muted-foreground">· {t('settings.mailboxScope', { mailbox: m.name })}</span>{/if}
          </span>
        {/each}
      </div>
    {/if}
  </section>

  <section>
    <h2 class="mb-2 text-sm font-semibold">{t('settings.background.title')}</h2>
    <RegistryFields
      keys={['sync.intervalMinutes', 'sync.scanOverlapMinutes', 'sync.reconcileIntervalMinutes', 'cache.retentionDays']}
      {response}
      {mailboxId}
      {mailboxes}
      bind:dirty
      {onSaved}
    />
  </section>

  <!-- Cache stats -->
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <div>
        <h2 class="flex items-center gap-1.5 text-sm font-semibold"><Database class="size-4" aria-hidden="true" /> {t('settings.cache.statsTitle')}</h2>
        <p class="mt-0.5 text-[11px] text-muted-foreground">{t('settings.cache.retentionNote')}</p>
      </div>
      <Button variant="ghost" size="sm" onclick={loadStatus}><RefreshCw class="size-3.5" aria-hidden="true" /> {t('common.refresh')}</Button>
    </div>
    {#if statusError}
      <div class="banner banner-destructive mt-3" role="alert"><TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span class="flex-1">{statusError}</span><Button variant="outline" size="sm" onclick={loadStatus}>{t('common.retry')}</Button></div>
    {:else if statusLoading && !cache}
      <div class="mt-3 grid grid-cols-2 gap-2 sm:grid-cols-4">
        {#each Array(4) as _, i (i)}<Skeleton className="h-16 w-full" />{/each}
      </div>
    {:else if cache}
      <dl class="mt-3 grid grid-cols-2 gap-2 text-xs sm:grid-cols-4">
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-[11px] text-muted-foreground">{t('settings.cache.messages')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatNumber(cache.messages)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-[11px] text-muted-foreground">{t('settings.cache.messageBytes')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatBytes(cache.messageBytes)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-[11px] text-muted-foreground">{t('settings.cache.drafts')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatNumber(cache.drafts)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-[11px] text-muted-foreground">{t('settings.cache.uploads')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatNumber(cache.uploads)} · {formatBytes(cache.uploadBytes)}</dd></div>
      </dl>
      <p class="mt-2 text-[11px] text-muted-foreground">{t('settings.cache.working', { target: targetLabel, pending: cache.pendingJobs || 0, failed: cache.failedJobs || 0 })}</p>
    {/if}

    <div class="mt-3 flex flex-wrap items-center gap-2 border-t border-border pt-3">
      <span class="text-[11px] text-muted-foreground">{t('settings.cache.clearHint', { target: targetLabel })}</span>
      <div class="ml-auto flex flex-wrap gap-2">
        <Button variant="outline" size="sm" loading={working === 'clear'} disabled={Boolean(working)} onclick={() => { confirmClear = true; }}>
          <Trash2 class="size-3.5" aria-hidden="true" /> {t('settings.cache.clearButton')}
        </Button>
        <Button variant="outline" size="sm" loading={working === 'rebuild'} disabled={Boolean(working)} onclick={() => { confirmRebuild = true; }}>
          <HardDrive class="size-3.5" aria-hidden="true" /> {t('settings.cache.rebuildButton')}
        </Button>
      </div>
    </div>
  </section>
</div>

<AlertDialog
  bind:open={confirmClear}
  title={t('settings.cache.clearConfirmTitle')}
  description={t('settings.cache.clearConfirmBody', { target: targetLabel })}
  confirmLabel={t('settings.cache.clearButton')}
  destructive
  pending={working === 'clear'}
  onConfirm={doClear}
/>
<AlertDialog
  bind:open={confirmRebuild}
  title={t('settings.cache.rebuildConfirmTitle')}
  description={t('settings.cache.rebuildConfirmBody', { target: targetLabel })}
  confirmLabel={t('settings.cache.rebuildButton')}
  destructive
  pending={working === 'rebuild'}
  onConfirm={doRebuild}
/>
