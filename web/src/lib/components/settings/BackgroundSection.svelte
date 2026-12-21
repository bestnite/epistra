<script lang="ts">
  import { onDestroy, onMount } from 'svelte';
  import { api, type MailboxView, type SettingsResponse, type StatusResponse } from '$lib/api';
  import { t, localizeError, formatNumber } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { formatBytes, formatDate } from '$lib/utils';
  import { announceSyncStarted, onSyncStarted } from '$lib/sync-bus';
  import { onLiveEvent } from '$lib/live';
  import RegistryFields from '$lib/components/settings/RegistryFields.svelte';
  import SyncProgress from '$lib/components/SyncProgress.svelte';
  import HistoryDownloadDialog from '$lib/components/HistoryDownloadDialog.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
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
  let working = $state<'clear' | 'rebuild' | 'body' | 'archive' | ''>('');
  let archiveBusyId = $state<string | null>(null);
  let historyOpen = $state(false);
  let historyTarget = $state<{ id: string; name: string; since: string } | null>(null);
  let confirmClear = $state(false);
  let confirmRebuild = $state(false);
  let confirmClearBody = $state(false);
  let statusTimer: ReturnType<typeof setTimeout> | null = null;
  let stopSyncEvents: (() => void) | undefined;
  let stopLiveEvents: (() => void) | undefined;
  let liveRefreshTimer: ReturnType<typeof setTimeout> | null = null;

  const scopedMailboxes = $derived((status?.mailboxes || []).filter((m) => !mailboxId || m.id === mailboxId));
  const activeMailboxes = $derived(scopedMailboxes.filter(mailboxActive));
  const rebuilding = $derived(scopedMailboxes.some((m) => m.progress?.phase === 'rebuild'));
  const targetBusy = $derived(activeMailboxes.length > 0);

  function mailboxActive(m: StatusResponse['mailboxes'][number]): boolean {
    if (m.running || m.progress) return true;
    return Boolean(!status?.workersPaused && m.state === 'active' && !m.lastError && (m.initialSync || !m.lastSuccessAt));
  }

  onMount(() => {
    void loadStatus();
    stopSyncEvents = onSyncStarted(() => { void loadStatus(true); });
    stopLiveEvents = onLiveEvent((ev) => {
      if (ev.kind !== 'mailbox-changed') return;
      if (liveRefreshTimer) clearTimeout(liveRefreshTimer);
      liveRefreshTimer = setTimeout(() => {
        liveRefreshTimer = null;
        void loadStatus(true);
      }, 300);
    });
  });

  onDestroy(() => {
    stopSyncEvents?.();
    stopLiveEvents?.();
    if (liveRefreshTimer) clearTimeout(liveRefreshTimer);
    if (statusTimer) {
      clearTimeout(statusTimer);
      statusTimer = null;
    }
  });

  function ensureStatusPolling() {
    const active = Boolean(status?.mailboxes?.some(mailboxActive));
    if (!active) {
      if (statusTimer) {
        clearTimeout(statusTimer);
        statusTimer = null;
      }
      return;
    }
    if (statusTimer) return;
    statusTimer = setTimeout(async () => {
      statusTimer = null;
      await loadStatus(true);
    }, 2000);
  }

  async function loadStatus(silent = false) {
    if (!silent) statusLoading = true;
    statusError = '';
    try {
      status = await api.status();
    } catch (err) {
      statusError = localizeError(err);
    } finally {
      statusLoading = false;
      ensureStatusPolling();
    }
  }

  async function doClear() {
    if (working) return;
    working = 'clear';
    confirmClear = false;
    try {
      const res = await api.maintenance.clearCache(mailboxId || undefined);
      app.toast({ title: t('settings.cache.cleared', { count: res.cleared }), variant: 'success' });
      announceSyncStarted();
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
      announceSyncStarted();
      app.toast({ title: t('settings.cache.rebuildStarted'), variant: 'success' });
      await loadStatus();
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      working = '';
    }
  }

  async function doClearBody() {
    if (working) return;
    working = 'body';
    confirmClearBody = false;
    try {
      const res = await api.maintenance.clearBodyCache(mailboxId || undefined);
      app.toast({ title: t('settings.cache.bodyCleared', { count: res.cleared }), variant: 'success' });
      await loadStatus();
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      working = '';
    }
  }

  function openHistoryDownload(mailbox: StatusResponse['mailboxes'][number]): void {
    historyTarget = { id: mailbox.id, name: mailbox.name || mailbox.email || '', since: mailbox.archive?.since || '' };
    historyOpen = true;
  }

  function archiveErrorText(code?: string): string {
    if (!code) return '';
    return t(`statusDock.error.${code}`);
  }

  async function doArchive(mailbox: string, action: 'pause' | 'resume') {
    if (working) return;
    working = 'archive';
    archiveBusyId = mailbox;
    try {
      if (action === 'pause') await api.mailboxes.archivePause(mailbox);
      else await api.mailboxes.archiveResume(mailbox);
      app.toast({
        title: t(action === 'pause' ? 'settings.archive.paused' : 'settings.archive.resumed'),
        variant: 'success'
      });
      await loadStatus();
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      working = '';
      archiveBusyId = null;
    }
  }

  const targetLabel = $derived(mailboxId ? mailboxes.find((m) => m.id === mailboxId)?.name || mailboxId : t('settings.cache.allMailboxes'));
  const cache = $derived(status?.cache || null);
</script>

<div class="flex flex-col gap-4">
  <!-- Sync interval affected mailboxes preview -->
  <section class="panel">
    <h2 class="flex items-center gap-1.5 text-sm font-semibold">
      {t('settings.affectedMailboxes')}
      <HintTip text={t('settings.background.intervalPreviewHint')} ariaLabel={t('common.helpLabel', { label: t('settings.affectedMailboxes') })} />
    </h2>
    {#if mailboxes.length === 0}
      <p class="mt-3 text-xs text-muted-foreground">{t('settings.affectedNone')}</p>
    {:else}
      <div class="mt-3 flex flex-wrap gap-1.5">
        {#each mailboxes as m (m.id)}
          <span class="inline-flex max-w-full items-center gap-1 rounded-full border border-border bg-muted/40 px-2.5 py-1 text-xs">
            <Globe class="size-3 shrink-0 text-muted-foreground" aria-hidden="true" />
            <span class="truncate">{m.name}</span>
          </span>
        {/each}
      </div>
    {/if}
  </section>

  <section>
    <h2 class="mb-2 text-sm font-semibold">{t('settings.background.title')}</h2>
    <RegistryFields
      keys={['sync.intervalMinutes', 'sync.scanOverlapMinutes', 'sync.reconcileIntervalMinutes', 'sync.prefetchNewBodies', 'cache.retentionDays']}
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
        <h2 class="flex items-center gap-1.5 text-sm font-semibold">
          <Database class="size-4" aria-hidden="true" /> {t('settings.cache.statsTitle')}
          <HintTip text={t('settings.cache.retentionNote')} ariaLabel={t('common.helpLabel', { label: t('settings.cache.statsTitle') })} />
        </h2>
      </div>
      <Button variant="ghost" size="sm" onclick={() => loadStatus()}><RefreshCw class="size-3.5" aria-hidden="true" /> {t('common.refresh')}</Button>
    </div>
    {#if statusError}
      <Banner variant="destructive" className="mt-3">
        {#snippet icon()}<TriangleAlert class="size-4" aria-hidden="true" />{/snippet}
        {#snippet actions()}<Button variant="outline" size="sm" onclick={() => loadStatus()}>{t('common.retry')}</Button>{/snippet}
        <span class="flex-1">{statusError}</span>
      </Banner>
    {:else if statusLoading && !cache}
      <div class="mt-3 grid grid-cols-2 gap-2 sm:grid-cols-3">
        {#each Array(6) as _, i (i)}<Skeleton className="h-16 w-full" />{/each}
      </div>
    {:else if cache}
      <dl class="mt-3 grid grid-cols-2 gap-2 text-xs sm:grid-cols-3">
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.cache.messages')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatNumber(cache.messages)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.cache.messageBytes')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatBytes(cache.messageBytes)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.cache.messageBodies')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatNumber(cache.messageBodies)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.cache.messageBodyBytes')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatBytes(cache.messageBodyBytes)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.cache.messageImages')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatNumber(cache.messageImages || 0)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.cache.messageImageBytes')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatBytes(cache.messageImageBytes || 0)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.cache.drafts')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatNumber(cache.drafts)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.cache.uploads')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{formatNumber(cache.uploads)} · {formatBytes(cache.uploadBytes)}</dd></div>
      </dl>
    {/if}

    {#if activeMailboxes.length > 0}
      <div class="mt-3 flex flex-col gap-2 border-t border-border pt-3">
        {#each activeMailboxes as m (m.id)}
          <SyncProgress mailbox={m} showName={!mailboxId} />
        {/each}
      </div>
    {/if}

    <div class="mt-3 flex flex-wrap items-center gap-2 border-t border-border pt-3">
      <div class="ml-auto flex flex-wrap gap-2">
        <Button variant="outline" size="sm" loading={working === 'clear'} disabled={Boolean(working) || targetBusy} onclick={() => { confirmClear = true; }}>
          <Trash2 class="size-3.5" aria-hidden="true" /> {t('settings.cache.clearButton')}
        </Button>
        <Button variant="outline" size="sm" loading={working === 'rebuild' || rebuilding} disabled={Boolean(working) || targetBusy} onclick={() => { confirmRebuild = true; }}>
          <HardDrive class="size-3.5" aria-hidden="true" /> {t('settings.cache.rebuildButton')}
        </Button>
        <Button variant="outline" size="sm" loading={working === 'body'} disabled={Boolean(working) || targetBusy} onclick={() => { confirmClearBody = true; }}>
          <Trash2 class="size-3.5" aria-hidden="true" /> {t('settings.cache.clearBodyButton')}
        </Button>
      </div>
    </div>
  </section>

  {#if scopedMailboxes.length > 0}
    <section class="panel">
      <h2 class="text-sm font-semibold">{t('settings.archive.title')}</h2>
      <p class="mt-1 text-xs text-muted-foreground">{t('settings.archive.description')}</p>
      <ul class="mt-3 space-y-2">
        {#each scopedMailboxes as m (m.id)}
          {@const archive = m.archive}
          {@const partial = Boolean(archive && !archive.enumerationDone)}
          {@const scanning = archive?.status === 'enumerating' && !archive.enumerationDone}
          <li class="rounded-md border border-border bg-muted/20 px-3 py-2 text-xs">
            <div class="flex flex-wrap items-center gap-2">
              <span class="min-w-0 flex-1 truncate font-medium">{m.name || m.email}</span>
              {#if archive}
                <span class="tabular-nums text-muted-foreground">
                  {#if partial}
                    {t('statusDock.enumeratingCounts', { processed: archive.processed, total: archive.total })}
                  {:else}
                    {t('settings.archive.counts', { processed: archive.processed, total: archive.total })}
                  {/if}
                  · {formatBytes(archive.bytes)}
                  {#if archive.since}
                    · {t('settings.archive.since', { date: formatDate(archive.since, 'yyyy-MM-dd', '') })}
                  {/if}
                </span>
              {:else}
                <span class="text-muted-foreground">{t('settings.archive.notStarted')}</span>
              {/if}
              {#if archive?.status === 'running' || archive?.status === 'enumerating'}
                <Button variant="outline" size="sm" loading={archiveBusyId === m.id} disabled={Boolean(working)} onclick={() => doArchive(m.id, 'pause')}>
                  {t('statusDock.pause')}
                </Button>
              {:else if archive?.status === 'paused'}
                <Button variant="outline" size="sm" loading={archiveBusyId === m.id} disabled={Boolean(working)} onclick={() => doArchive(m.id, 'resume')}>
                  {t('statusDock.resume')}
                </Button>
              {:else}
                <Button variant="outline" size="sm" disabled={Boolean(working) || m.state !== 'active'} onclick={() => openHistoryDownload(m)}>
                  {archive?.status === 'done' || archive?.status === 'failed' ? t('statusDock.retry') : t('settings.archive.start')}
                </Button>
              {/if}
            </div>
            {#if archive}
              <div class="mt-1.5 h-1 w-full overflow-hidden rounded-full bg-muted" role="progressbar" aria-valuemin="0" aria-valuemax="100" aria-valuenow={!partial && archive.total > 0 ? Math.round((archive.processed / archive.total) * 100) : undefined}>
                {#if partial}
                  <div class:animate-pulse={scanning} class="h-full w-1/3 rounded-full bg-primary/60"></div>
                {:else}
                  <div class="h-full rounded-full bg-primary" style={`width:${archive.total > 0 ? Math.min(100, Math.round((archive.processed / archive.total) * 100)) : 0}%`}></div>
                {/if}
              </div>
              {#if archive.status === 'failed' && !archive.enumerationDone && archive.lastError}
                <p class="mt-1 text-xs text-destructive">
                  {t('settings.archive.interrupted', { reason: archiveErrorText(archive.lastError) })}
                </p>
              {/if}
              {#if archive.failed > 0}
                <p class="mt-1 text-amber-700 dark:text-amber-400">{t('statusDock.failedItems', { count: archive.failed })}</p>
              {/if}
            {/if}
          </li>
        {/each}
      </ul>
    </section>
  {/if}
</div>

<HistoryDownloadDialog
  bind:open={historyOpen}
  mailboxId={historyTarget?.id || ''}
  mailboxName={historyTarget?.name || ''}
  initialSince={historyTarget?.since || ''}
  onDone={loadStatus}
/>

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
<AlertDialog
  bind:open={confirmClearBody}
  title={t('settings.cache.clearBodyConfirmTitle')}
  description={t('settings.cache.clearBodyConfirmBody', { target: targetLabel })}
  confirmLabel={t('settings.cache.clearBodyButton')}
  destructive
  pending={working === 'body'}
  onConfirm={doClearBody}
/>
