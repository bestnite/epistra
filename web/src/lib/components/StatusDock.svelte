<script lang="ts">
  import { onMount } from 'svelte';
  import { api, type ArchiveProgress, type StatusMailbox } from '$lib/api';
  import { statusStore } from '$lib/status.svelte';
  import { t, mailboxStateLabel, errorCategory } from '$lib/i18n/index.svelte';
  import { formatBytes, cn } from '$lib/utils';
  import { announceSyncStarted } from '$lib/sync-bus';
  import SyncProgress from '$lib/components/SyncProgress.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import {
    BROWSER_NOTIFY_STATE_EVENT,
    notificationPermission,
    pushActiveHere,
    pushSupportedHere,
    type NotificationPermissionState
  } from '$lib/browser-notifications';
  import {
    Bell,
    BellOff,
    BellRing,
    Pause,
    Play,
    RotateCcw,
    TriangleAlert,
    Check,
    X,
    LoaderCircle,
    RefreshCw
  } from '@lucide/svelte';

  const summary = $derived(statusStore.summary);
  const status = $derived(statusStore.current);
  const loaded = $derived(Boolean(summary || status));
  const loadFailed = $derived(!loaded && Boolean(statusStore.summaryError || statusStore.lastError));
  let archiveDetailsOpen = $state(false);
  let flashDone = $state(false);
  let recentArchiveIds = $state<string[]>([]);
  let busyId = $state<string | null>(null);
  let actionError = $state<string | null>(null);
  let refreshing = $state(false);
  let disposed = false;
  let wasActive = false;
  let activeIds: string[] = [];
  let flashTimer: ReturnType<typeof setTimeout> | null = null;
  let notifyPermission = $state<NotificationPermissionState>('unsupported');
  let notifyPush = $state(false);
  let notifySupported = $state(false);
  let syncDetailsOpen = $state(false);
  let releaseDetailRetain: (() => void) | null = null;

  const mailboxes = $derived(summary?.mailboxes ?? status?.mailboxes ?? []);
  const archives = $derived(mailboxes.filter((m) => Boolean(m.archive)));
  function archiveIsActive(m: StatusMailbox): boolean {
    const s = m.archive?.status;
    return s === 'enumerating' || s === 'running' || s === 'paused' || s === 'failed';
  }
  const active = $derived(archives.filter(archiveIsActive));
  const displayArchives = $derived(
    archives.filter((m) => archiveIsActive(m) || recentArchiveIds.includes(m.id))
  );
  const detailArchives = $derived(
    (archiveDetailsOpen && status?.mailboxes ? status.mailboxes : mailboxes).filter(
      (m) => Boolean(m.archive) && (archiveIsActive(m) || recentArchiveIds.includes(m.id))
    )
  );
  const showArchive = $derived(active.length > 0 || flashDone);
  const notifyStatus = $derived<'enabled' | 'off' | 'denied' | 'unsupported'>(
    notifyPush
      ? 'enabled'
      : !notifySupported
        ? 'unsupported'
        : notifyPermission === 'denied'
          ? 'denied'
          : 'off'
  );
  const notifyLabel = $derived.by(() => {
    if (notifyStatus === 'enabled') return t('statusDock.browserNotify.enabled');
    if (notifyStatus === 'denied') return t('statusDock.browserNotify.denied');
    if (notifyStatus === 'unsupported') return t('statusDock.browserNotify.unsupported');
    return t('statusDock.browserNotify.off');
  });
  const notifyHint = $derived.by(() => {
    if (notifyStatus === 'enabled') return t('statusDock.browserNotify.enabledHint');
    if (notifyStatus === 'denied') return t('statusDock.browserNotify.deniedHint');
    if (notifyStatus === 'unsupported') return t('statusDock.browserNotify.unsupportedHint');
    return t('statusDock.browserNotify.enableHint');
  });

  const workersPaused = $derived(Boolean(summary?.workersPaused ?? status?.workersPaused));
  const needsReauth = $derived(
    mailboxes.filter((m) => m.state === 'needs_reauth' || m.realtime?.state === 'reauth_required')
  );
  const errorMailboxes = $derived(
    mailboxes.filter((m) => m.state === 'error' || (m.state === 'active' && Boolean(m.lastError)))
  );
  const problemMailboxes = $derived(
    mailboxes.filter(
      (m) => m.state !== 'active' || Boolean(m.lastError) || m.realtime?.state === 'reauth_required'
    )
  );
  const gapMailboxes = $derived(mailboxes.filter((m) => m.possibleGap));
  const pendingInitial = $derived(
    mailboxes.filter((m) => m.state === 'active' && !m.lastError && (m.initialSync || !m.lastSuccessAt))
  );
  const showProblemLink = $derived(loaded && (needsReauth.length > 0 || errorMailboxes.length > 0));
  const syncBusy = $derived(loaded && mailboxes.some((m) => Boolean(m.running) || Boolean(m.progress)));
  const syncDot = $derived(
    needsReauth.length > 0 || errorMailboxes.length > 0
      ? 'error'
      : problemMailboxes.length > 0 || gapMailboxes.length > 0 || workersPaused
        ? 'warn'
        : ''
  );
  const syncLabel = $derived.by(() => {
    if (!loaded) return loadFailed ? t('common.error') : t('common.loading');
    if (workersPaused) return t('sidebar.workersPaused');
    if (needsReauth.length > 0) {
      if (needsReauth.length === 1) {
        const only = needsReauth[0];
        return `${only.name || only.email}: ${t('sidebar.mailboxNeedsReauth')}`;
      }
      return `${t('sidebar.mailboxNeedsReauth')} · ${needsReauth.length}`;
    }
    if (errorMailboxes.length > 0) return t('sidebar.mailboxError');
    if (refreshing || syncBusy) return t('sidebar.refreshing');
    if (problemMailboxes.length > 0 || gapMailboxes.length > 0) return t('sidebar.syncStatus');
    return mailboxStateLabel('active');
  });
  const syncTitle = $derived.by(() => {
    const lines = [
      ...needsReauth.map((m) => `${m.name || m.email}: ${mailboxStateLabel('needs_reauth')}`),
      ...problemMailboxes
        .filter((m) => !needsReauth.some((r) => r.id === m.id))
        .map((m) => {
          const state = m.state !== 'active' ? mailboxStateLabel(m.state) : t('sidebar.mailboxError');
          const detail = m.lastError ? ` · ${errorCategory(m.lastError)}` : '';
          return `${m.name || m.email}: ${state}${detail}`;
        }),
      ...gapMailboxes.map((m) => `${m.name || m.email}: ${t('sidebar.possibleGap', { note: m.gapNote || '' })}`)
    ];
    return lines.join('\n') || undefined;
  });

  const syncStates = $derived(mailboxes.filter((m) => Boolean(m.progress)));
  const syncTotal = $derived(syncStates.reduce((sum, m) => sum + (m.progress?.total || 0), 0));
  const syncProcessed = $derived(
    syncStates.reduce((sum, m) => {
      const p = m.progress;
      if (!p) return sum;
      return sum + Math.min(p.processed || 0, p.total || p.processed || 0);
    }, 0)
  );
  const syncUnknown = $derived(syncStates.some((m) => !m.progress?.total));
  const syncPercent = $derived(
    syncTotal > 0 && !syncUnknown
      ? Math.max(0, Math.min(100, Math.floor((syncProcessed / syncTotal) * 100)))
      : null
  );
  const syncDisplayLabel = $derived.by(() => {
    const p = syncStates[0]?.progress;
    if (!p) return t('sync.waiting');
    if (p.phase === 'baseline') {
      if (syncTotal > 0 && !syncUnknown) {
        return t('sync.baselineTotal', { processed: syncProcessed, total: syncTotal });
      }
      return t('sync.baseline', { processed: syncProcessed });
    }
    if (p.phase === 'incremental') {
      return syncProcessed > 0
        ? t('sync.incrementalProcessed', { processed: syncProcessed })
        : t('sync.incremental');
    }
    if (p.phase === 'rebuild') {
      if (syncTotal > 0 && !syncUnknown) {
        return t('sync.rebuildTotal', { processed: syncProcessed, total: syncTotal });
      }
      return t('sync.rebuild', { processed: syncProcessed });
    }
    return t('sync.preparing');
  });
  const showSync = $derived(!showArchive && (syncBusy || refreshing));
  const syncEntries = $derived(
    mailboxes.filter(
      (m) => Boolean(m.progress) || Boolean(m.running) || pendingInitial.some((p) => p.id === m.id)
    )
  );

  const totals = $derived.by(() => {
    let total = 0;
    let processed = 0;
    let failed = 0;
    let bytes = 0;
    let unknown = false;
    for (const m of displayArchives) {
      const a = m.archive;
      if (!a) continue;
      total += a.total || 0;
      processed += a.processed || 0;
      failed += a.failed || 0;
      bytes += a.bytes || 0;
      if (!a.enumerationDone) unknown = true;
    }
    return { total, processed, failed, bytes, unknown };
  });

  const enumerationIncomplete = $derived(
    displayArchives.some((m) => m.archive && !m.archive.enumerationDone)
  );
  const percent = $derived(
    !enumerationIncomplete && totals.total > 0 && !totals.unknown
      ? Math.min(100, Math.round((totals.processed / totals.total) * 100))
      : null
  );
  const allPaused = $derived(active.length > 0 && active.every((m) => m.archive?.status === 'paused'));
  const anyFailed = $derived(active.some((m) => m.archive?.status === 'failed'));
  const enumerating = $derived(
    active.some((m) => m.archive?.status === 'enumerating' && !m.archive?.enumerationDone)
  );
  const phaseKey = $derived.by(() => {
    if (!active.length) return 'statusDock.done';
    if (anyFailed) return 'statusDock.failed';
    if (allPaused) return 'statusDock.paused';
    if (enumerating) return 'statusDock.enumerating';
    return 'statusDock.running';
  });

  function statusKey(archive: ArchiveProgress): string {
    switch (archive.status) {
      case 'enumerating':
        return archive.enumerationDone ? 'statusDock.running' : 'statusDock.enumerating';
      case 'running':
        return 'statusDock.running';
      case 'paused':
        return 'statusDock.paused';
      case 'failed':
        return 'statusDock.failed';
      case 'done':
        return 'statusDock.done';
      default:
        return 'statusDock.running';
    }
  }

  function errorText(code?: string): string {
    if (!code) return '';
    return t(`statusDock.error.${code}`);
  }

  function refreshNotifyState(): void {
    notifyPermission = notificationPermission();
    notifyPush = pushActiveHere();
    notifySupported = pushSupportedHere();
  }

  function showBlockedNotifyToast(): void {
    app.toast({
      title: t('statusDock.browserNotify.denied'),
      description: t('settings.notifications.browserPermissionDenied'),
      variant: 'warning',
      duration: 8000,
      action: {
        label: t('statusDock.browserNotify.openSettings'),
        onClick: () => router.navigate('/settings/notifications')
      }
    });
  }

  function openNotificationSettings(): void {
    if (notifyStatus === 'denied') {
      showBlockedNotifyToast();
      return;
    }
    router.navigate('/settings/notifications');
  }

  function applyStatus(next: StatusMailbox[]): void {
    const nextActiveIds = next
      .filter((m) => Boolean(m.archive) && archiveIsActive(m))
      .map((m) => m.id);
    if (nextActiveIds.length > 0) {
      wasActive = true;
      activeIds = nextActiveIds;
      recentArchiveIds = [];
      if (flashTimer) clearTimeout(flashTimer);
      flashTimer = null;
      flashDone = false;
    } else if (wasActive) {
      wasActive = false;
      flashDone = true;
      recentArchiveIds = activeIds;
      activeIds = [];
      if (flashTimer) clearTimeout(flashTimer);
      flashTimer = setTimeout(() => {
        flashTimer = null;
        flashDone = false;
        recentArchiveIds = [];
        setArchiveDetails(false);
      }, 4500);
    } else {
      activeIds = [];
    }
  }

  function setArchiveDetails(open: boolean): void {
    if (archiveDetailsOpen === open) return;
    archiveDetailsOpen = open;
    if (open) {
      if (!releaseDetailRetain) releaseDetailRetain = statusStore.retain({ full: true });
      void refreshFullStatus();
    } else if (releaseDetailRetain) {
      releaseDetailRetain();
      releaseDetailRetain = null;
    }
  }

  async function refreshSummaryStatus(fresh = false): Promise<void> {
    if (disposed) return;
    try {
      await statusStore.refreshSummary(fresh);
    } catch {
      // The summary error state and the next poll retry; keep the last snapshot.
    }
  }

  async function refreshFullStatus(fresh = false): Promise<void> {
    if (disposed) return;
    try {
      await statusStore.refresh({ fresh });
    } catch {
      // The next SSE hint or polling tick retries; keep the last known state.
    }
  }

  async function refreshMailboxes(): Promise<void> {
    if (refreshing || syncBusy) return;
    refreshing = true;
    try {
      const ids = mailboxes.filter((m) => m.state === 'active').map((m) => m.id);
      if (ids.length > 0) {
        await Promise.allSettled(ids.map((id) => api.mailboxes.refresh(id)));
        announceSyncStarted();
      } else await refreshSummaryStatus();
    } catch {
      // Manual refresh failures surface in the per-mailbox state and logs.
    } finally {
      refreshing = false;
    }
  }

  async function act(mailboxId: string, action: 'start' | 'pause' | 'resume' | 'dismiss'): Promise<void> {
    if (busyId) return;
    busyId = mailboxId;
    actionError = null;
    try {
      if (action === 'start') {
        const since = mailboxes.find((m) => m.id === mailboxId)?.archive?.since;
        await api.mailboxes.archiveStart(mailboxId, since ? { mode: 'since', since } : { mode: 'all' });
      }
      else if (action === 'pause') await api.mailboxes.archivePause(mailboxId);
      else if (action === 'resume') await api.mailboxes.archiveResume(mailboxId);
      else await api.mailboxes.archiveDismiss(mailboxId);
      await refreshSummaryStatus(true);
      if (archiveDetailsOpen) await refreshFullStatus(true);
    } catch {
      actionError = mailboxId;
    } finally {
      busyId = null;
    }
  }

  onMount(() => {
    const releaseStatus = statusStore.retain();
    refreshNotifyState();
    window.addEventListener(BROWSER_NOTIFY_STATE_EVENT, refreshNotifyState);
    window.addEventListener('focus', refreshNotifyState);
    window.addEventListener('storage', refreshNotifyState);
    document.addEventListener('visibilitychange', refreshNotifyState);
    return () => {
      disposed = true;
      if (releaseDetailRetain) {
        releaseDetailRetain();
        releaseDetailRetain = null;
      }
      releaseStatus();
      if (flashTimer) clearTimeout(flashTimer);
      window.removeEventListener(BROWSER_NOTIFY_STATE_EVENT, refreshNotifyState);
      window.removeEventListener('focus', refreshNotifyState);
      window.removeEventListener('storage', refreshNotifyState);
      document.removeEventListener('visibilitychange', refreshNotifyState);
    };
  });

  $effect(() => {
    const next = statusStore.summary;
    if (!next || disposed) return;
    refreshNotifyState();
    applyStatus(next.mailboxes || []);
  });
</script>

<footer
  class="relative z-30 flex h-8 w-full min-w-0 shrink-0 items-center gap-2 border-t border-border bg-background/95 px-2.5 text-xs text-muted-foreground backdrop-blur sm:gap-3 sm:px-3"
  role="region"
  aria-label={t('statusDock.region')}
>
  <div class="flex min-w-0 shrink-0 items-center gap-1.5 sm:gap-2">
    {#if showProblemLink}
      <button
        type="button"
        class="-mx-1 inline-flex min-w-0 items-center gap-1.5 rounded px-1 py-0.5 text-left transition-colors hover:bg-muted"
        aria-label={syncLabel}
        title={syncTitle}
        onclick={() => router.navigate('/settings/connections')}
      >
        <span class={cn('status-dot', syncDot)} aria-hidden="true"></span>
        <span class="max-w-[9rem] truncate text-foreground/90 sm:max-w-none">{syncLabel}</span>
      </button>
    {:else}
      <span class={cn('status-dot', syncDot)} role="img" aria-label={syncLabel} title={syncTitle}></span>
      <span class="max-w-[9rem] truncate text-foreground/90 sm:max-w-none" title={syncTitle}>{syncLabel}</span>
    {/if}
    <button
      type="button"
      class="inline-flex size-6 shrink-0 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-muted hover:text-foreground disabled:cursor-default disabled:opacity-50 disabled:hover:bg-transparent disabled:hover:text-muted-foreground"
      aria-label={refreshing || syncBusy ? t('sidebar.refreshing') : t('sidebar.refresh')}
      title={refreshing || syncBusy ? t('sidebar.refreshing') : t('sidebar.refresh')}
      disabled={refreshing || syncBusy}
      onclick={refreshMailboxes}
    >
      {#if refreshing || syncBusy}
        <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
      {:else}
        <RefreshCw class="size-3.5" aria-hidden="true" />
      {/if}
    </button>
  </div>

  <span class="min-w-0 flex-1" aria-hidden="true"></span>

  {#if showArchive}
    <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
    <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
    <div
      class="relative flex min-w-0 items-center gap-1.5 rounded outline-none focus-visible:ring-2 focus-visible:ring-primary/40 sm:gap-2.5"
      role="group"
      aria-live="polite"
      aria-describedby={archiveDetailsOpen && detailArchives.length > 0 ? 'status-dock-archive-details' : undefined}
      tabindex="0"
      onmouseenter={() => setArchiveDetails(true)}
      onmouseleave={() => setArchiveDetails(false)}
      onfocusin={() => setArchiveDetails(true)}
      onfocusout={(event) => {
        if (!event.currentTarget.contains(event.relatedTarget as Node | null)) setArchiveDetails(false);
      }}
      onkeydown={(event) => {
        if (event.key === 'Escape') setArchiveDetails(false);
      }}
    >
      <span class="flex shrink-0 items-center text-muted-foreground" aria-hidden="true">
        {#if flashDone && active.length === 0}
          <Check class="size-4 text-emerald-600" />
        {:else if anyFailed}
          <TriangleAlert class="size-4 text-amber-600" />
        {:else if allPaused}
          <Pause class="size-4" />
        {:else}
          <LoaderCircle class="size-4 animate-spin" />
        {/if}
      </span>
      <span class="hidden truncate text-foreground/90 sm:inline">{t(phaseKey)}</span>
      <span class="hidden shrink-0 tabular-nums sm:inline">
        {#if enumerationIncomplete}
          {t('statusDock.enumeratingCounts', { processed: totals.processed, total: totals.total })}
        {:else if totals.total > 0 && !totals.unknown}
          {t('statusDock.processed', { processed: totals.processed, total: totals.total })} · {percent}%
        {:else}
          {t('statusDock.processedUnknown', { processed: totals.processed })}
        {/if}
      </span>
      <span class="shrink-0 tabular-nums sm:hidden">
        {#if percent !== null}
          {percent}%
        {:else if enumerationIncomplete && totals.total > 0}
          {totals.processed}/{totals.total}
        {:else}
          {totals.processed}
        {/if}
      </span>
      <div
        class="hidden h-1 w-16 shrink-0 overflow-hidden rounded-full bg-muted sm:block md:w-24"
        role="progressbar"
        aria-valuemin="0"
        aria-valuemax="100"
        aria-valuenow={percent ?? undefined}
        aria-valuetext={enumerationIncomplete ? t('statusDock.enumerating') : percent !== null ? `${percent}%` : t('statusDock.enumerating')}
      >
        {#if percent !== null}
          <div class="h-full rounded-full bg-primary transition-[width] duration-300" style={`width:${percent}%`}></div>
        {:else}
          <div class="h-full w-1/3 animate-pulse rounded-full bg-primary/60"></div>
        {/if}
      </div>
      {#if totals.bytes > 0}
        <span class="hidden shrink-0 tabular-nums text-muted-foreground lg:inline">{formatBytes(totals.bytes)}</span>
      {/if}
      {#if totals.failed > 0}
        <span class="hidden shrink-0 text-amber-700 dark:text-amber-400 md:inline">
          {t('statusDock.failedCount', { count: totals.failed })}
        </span>
      {/if}
      {#if flashDone}
        <button
          type="button"
          class="inline-flex size-6 shrink-0 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
          aria-label={t('statusDock.dismiss')}
          title={t('statusDock.dismiss')}
          onclick={() => {
            flashDone = false;
            recentArchiveIds = [];
            setArchiveDetails(false);
            if (flashTimer) clearTimeout(flashTimer);
            flashTimer = null;
          }}
        >
          <X class="size-3.5" aria-hidden="true" />
        </button>
      {/if}
      {#if archiveDetailsOpen && detailArchives.length > 0}
        <div
          id="status-dock-archive-details"
          class="status-detail-enter fixed inset-x-2 bottom-8 z-50 pb-2 sm:absolute sm:inset-x-auto sm:bottom-full sm:right-0 sm:w-[28rem]"
          role="region"
          aria-label={t('statusDock.archiveTitle')}
        >
          <div class="max-h-[50dvh] overflow-y-auto rounded-md border border-border bg-background p-2.5 text-xs shadow-[0_-8px_24px_rgba(0,0,0,0.16)]">
            {#if actionError}
              <p class="mb-2 text-xs text-destructive" role="alert">{t('statusDock.failed')}</p>
            {/if}
            <ul class="space-y-2">
              {#each detailArchives as mailbox (mailbox.id)}
                {@const a = mailbox.archive}
                {#if a}
                  <li class="rounded-md border border-border/70 bg-muted/25 px-2.5 py-2 text-xs">
                    <div class="flex flex-wrap items-center gap-x-2 gap-y-1">
                      <span class="min-w-0 flex-1 truncate font-medium text-foreground">{mailbox.name || mailbox.email}</span>
                      <span class="text-muted-foreground">{t(statusKey(a))}</span>
                      <span class="tabular-nums text-muted-foreground">
                        {#if !a.enumerationDone}
                          {t('statusDock.enumeratingCounts', { processed: a.processed, total: a.total })}
                        {:else if a.total > 0}
                          {t('statusDock.processed', { processed: a.processed, total: a.total })}
                        {:else}
                          {t('statusDock.processedUnknown', { processed: a.processed })}
                        {/if}
                        · {formatBytes(a.bytes)}
                      </span>
                      {#if a.status === 'running' || a.status === 'enumerating'}
                        <button
                          type="button"
                          class="inline-flex h-7 items-center gap-1 rounded border border-border bg-background px-2 text-xs hover:bg-muted disabled:opacity-50"
                          disabled={busyId === mailbox.id}
                          onclick={() => act(mailbox.id, 'pause')}
                          aria-label={`${t('statusDock.pause')} ${mailbox.name || mailbox.email}`}
                        >
                          <Pause class="size-3" aria-hidden="true" /> {t('statusDock.pause')}
                        </button>
                      {:else if a.status === 'paused'}
                        <button
                          type="button"
                          class="inline-flex h-7 items-center gap-1 rounded border border-border bg-background px-2 text-xs hover:bg-muted disabled:opacity-50"
                          disabled={busyId === mailbox.id}
                          onclick={() => act(mailbox.id, 'resume')}
                          aria-label={`${t('statusDock.resume')} ${mailbox.name || mailbox.email}`}
                        >
                          <Play class="size-3" aria-hidden="true" /> {t('statusDock.resume')}
                        </button>
                      {:else if a.status === 'failed'}
                        <button
                          type="button"
                          class="inline-flex h-7 items-center gap-1 rounded border border-border bg-background px-2 text-xs hover:bg-muted disabled:opacity-50"
                          disabled={busyId === mailbox.id}
                          onclick={() => act(mailbox.id, 'start')}
                          aria-label={`${t('statusDock.retry')} ${mailbox.name || mailbox.email}`}
                        >
                          <RotateCcw class="size-3" aria-hidden="true" /> {t('statusDock.retry')}
                        </button>
                        {#if a.enumerationDone}
                          <button
                            type="button"
                            class="inline-flex h-7 items-center gap-1 rounded border border-border bg-background px-2 text-xs hover:bg-muted disabled:opacity-50"
                            disabled={busyId === mailbox.id}
                            onclick={() => act(mailbox.id, 'dismiss')}
                            aria-label={`${t('statusDock.dismissFailures')} ${mailbox.name || mailbox.email}`}
                          >
                            <X class="size-3" aria-hidden="true" /> {t('statusDock.dismissFailures')}
                          </button>
                        {/if}
                      {/if}
                    </div>
                    {#if a.lastError}
                      <p class="mt-1 text-muted-foreground">{errorText(a.lastError)}</p>
                    {/if}
                    {#if a.folders && a.folders.length > 0}
                      <ul class="mt-1.5 grid gap-1 sm:grid-cols-2">
                        {#each a.folders as folder (folder.folderId || folder.name)}
                          <li class="flex items-center justify-between gap-2 rounded bg-background/70 px-2 py-1">
                            <span class="min-w-0 truncate">{folder.name || folder.folderId}</span>
                            <span class="shrink-0 tabular-nums text-muted-foreground">
                              {folder.processed}/{folder.total}
                              {#if folder.failed > 0} · {t('statusDock.failedCount', { count: folder.failed })}{/if}
                            </span>
                          </li>
                        {/each}
                      </ul>
                    {/if}
                    {#if a.failed > 0}
                      <p class="mt-1 text-amber-700 dark:text-amber-400">
                        {t('statusDock.failedItems', { count: a.failed })}
                      </p>
                    {/if}
                    {#if a.failures && a.failures.length > 0}
                      <ul class="mt-1.5 space-y-0.5">
                        {#each a.failures as failure, index (failure.messageId || index)}
                          <li class="flex gap-2 text-muted-foreground">
                            <span class="shrink-0">{errorText(failure.error)}</span>
                            <span class="min-w-0 truncate">{failure.folderId || ''} · {failure.messageId}</span>
                          </li>
                        {/each}
                      </ul>
                    {/if}
                  </li>
                {/if}
              {/each}
            </ul>
          </div>
        </div>
      {/if}
    </div>
  {:else if showSync}
    <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
    <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
    <div
      class="relative flex min-w-0 items-center gap-1.5 rounded outline-none focus-visible:ring-2 focus-visible:ring-primary/40 sm:gap-2.5"
      role="group"
      aria-live="polite"
      aria-label={syncDisplayLabel}
      aria-describedby={syncDetailsOpen && syncEntries.length > 0 ? 'status-dock-sync-details' : undefined}
      tabindex="0"
      onmouseenter={() => (syncDetailsOpen = true)}
      onmouseleave={() => (syncDetailsOpen = false)}
      onfocusin={() => (syncDetailsOpen = true)}
      onfocusout={(event) => {
        if (!event.currentTarget.contains(event.relatedTarget as Node | null)) syncDetailsOpen = false;
      }}
      onkeydown={(event) => {
        if (event.key === 'Escape') syncDetailsOpen = false;
      }}
    >
      <LoaderCircle class="size-4 shrink-0 animate-spin text-muted-foreground" aria-hidden="true" />
      <span class="hidden truncate text-foreground/90 sm:inline">{syncDisplayLabel}</span>
      <span class="shrink-0 tabular-nums sm:hidden">
        {#if syncPercent !== null}{syncPercent}%{:else if syncProcessed > 0}{syncProcessed}{/if}
      </span>
      <div
        class="hidden h-1 w-16 shrink-0 overflow-hidden rounded-full bg-muted sm:block md:w-24"
        role="progressbar"
        aria-valuemin="0"
        aria-valuemax="100"
        aria-valuenow={syncPercent ?? undefined}
        aria-valuetext={syncDisplayLabel}
      >
        {#if syncPercent !== null}
          <div class="h-full rounded-full bg-primary transition-[width] duration-300" style={`width:${syncPercent}%`}></div>
        {:else}
          <div class="h-full w-1/3 animate-pulse rounded-full bg-primary/60"></div>
        {/if}
      </div>
      {#if syncPercent !== null}
        <span class="hidden shrink-0 tabular-nums text-muted-foreground sm:inline">{syncPercent}%</span>
      {/if}
      {#if syncDetailsOpen && syncEntries.length > 0}
        <div
          id="status-dock-sync-details"
          class="fixed inset-x-2 bottom-8 z-50 pb-2 sm:absolute sm:inset-x-auto sm:bottom-full sm:right-0 sm:w-80"
          role="region"
          aria-label={t('statusDock.region')}
        >
          <div class="max-h-[45dvh] overflow-y-auto rounded-md border border-border bg-background p-2.5 text-xs shadow-[0_-8px_24px_rgba(0,0,0,0.16)]">
            <ul class="space-y-2">
              {#each syncEntries as mailbox (mailbox.id)}
                <li class="min-w-0">
                  <SyncProgress {mailbox} showName />
                </li>
              {/each}
            </ul>
          </div>
        </div>
      {/if}
    </div>
  {:else if workersPaused}
    <span class="flex shrink-0 items-center gap-1 text-warning-fg">
      <Pause class="size-3.5" aria-hidden="true" />
      <span class="hidden sm:inline">{t('sidebar.workersPaused')}</span>
    </span>
  {/if}

  {#if notifyStatus === 'enabled'}
    <span
      class="inline-flex h-6 shrink-0 items-center gap-1 px-1.5 text-emerald-600 dark:text-emerald-400"
      title={notifyHint}
      aria-label={`${notifyLabel} · ${notifyHint}`}
    >
      <BellRing class="size-3.5" aria-hidden="true" />
      <span class="hidden sm:inline">{notifyLabel}</span>
    </span>
  {:else if notifyStatus === 'unsupported'}
    <span
      class="inline-flex h-6 shrink-0 items-center gap-1 px-1.5 text-muted-foreground/70"
      title={notifyHint}
      aria-label={`${notifyLabel} · ${notifyHint}`}
    >
      <BellOff class="size-3.5" aria-hidden="true" />
      <span class="hidden sm:inline">{notifyLabel}</span>
    </span>
  {:else}
    <button
      type="button"
      class={cn(
        'inline-flex h-6 shrink-0 items-center gap-1 rounded px-1.5 text-xs transition-colors hover:bg-muted disabled:cursor-default',
        notifyStatus === 'denied'
          ? 'text-amber-700 dark:text-amber-400'
          : 'text-muted-foreground hover:text-foreground'
      )}
      aria-label={`${notifyLabel} · ${notifyHint}`}
      title={`${notifyLabel} · ${notifyHint}`}
      onclick={openNotificationSettings}
    >
      {#if notifyStatus === 'denied'}
        <BellOff class="size-3.5" aria-hidden="true" />
      {:else}
        <Bell class="size-3.5" aria-hidden="true" />
      {/if}
      <span class="hidden sm:inline">{notifyLabel}</span>
    </button>
  {/if}
</footer>
