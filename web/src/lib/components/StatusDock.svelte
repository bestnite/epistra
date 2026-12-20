<script lang="ts">
  import { onMount } from 'svelte';
  import { api, type StatusResponse, type StatusMailbox, type ArchiveProgress } from '$lib/api';
  import { onLiveEvent } from '$lib/live';
  import { t } from '$lib/i18n/index.svelte';
  import { formatBytes, cn } from '$lib/utils';
  import {
    Pause,
    Play,
    RotateCcw,
    ChevronUp,
    ChevronDown,
    TriangleAlert,
    Check,
    X,
    LoaderCircle
  } from '@lucide/svelte';

  let status = $state<StatusResponse | null>(null);
  let expanded = $state(false);
  let flashDone = $state(false);
  let busyId = $state<string | null>(null);
  let actionError = $state<string | null>(null);
  let mounted = $state(false);
  let disposed = false;
  let wasActive = false;
  let flashTimer: ReturnType<typeof setTimeout> | null = null;
  let refreshTimer: ReturnType<typeof setTimeout> | null = null;
  let unsubscribe: (() => void) | null = null;

  const archives = $derived((status?.mailboxes || []).filter((m) => Boolean(m.archive)));
  const active = $derived(
    archives.filter((m) => {
      const s = m.archive?.status;
      return s === 'enumerating' || s === 'running' || s === 'paused' || s === 'failed';
    })
  );
  const visible = $derived(active.length > 0 || flashDone);

  const totals = $derived.by(() => {
    let total = 0;
    let processed = 0;
    let failed = 0;
    let bytes = 0;
    let unknown = false;
    for (const m of archives) {
      const a = m.archive;
      if (!a) continue;
      total += a.total || 0;
      processed += a.processed || 0;
      failed += a.failed || 0;
      bytes += a.bytes || 0;
      if (a.status === 'enumerating' && !a.enumerationDone && !a.total) unknown = true;
    }
    return { total, processed, failed, bytes, unknown };
  });

  const percent = $derived(
    totals.total > 0 && !totals.unknown ? Math.min(100, Math.round((totals.processed / totals.total) * 100)) : null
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
    const key = `statusDock.error.${code}`;
    try {
      return t(key as never);
    } catch {
      return code;
    }
  }

  function isUnknown(m: StatusMailbox, a: ArchiveProgress): boolean {
    return a.status === 'enumerating' && !a.enumerationDone && !a.total;
  }

  async function refreshStatus(): Promise<void> {
    if (disposed) return;
    try {
      const next = await api.status();
      if (disposed) return;
      status = next;
      const hasActive = (next.mailboxes || []).some((m) => {
        const s = m.archive?.status;
        return s === 'enumerating' || s === 'running' || s === 'paused' || s === 'failed';
      });
      if (hasActive) {
        wasActive = true;
        if (flashTimer) clearTimeout(flashTimer);
        flashTimer = null;
        flashDone = false;
      } else if (wasActive) {
        wasActive = false;
        flashDone = true;
        if (flashTimer) clearTimeout(flashTimer);
        flashTimer = setTimeout(() => {
          flashTimer = null;
          flashDone = false;
          if (archives.length === 0) expanded = false;
        }, 4500);
      }
    } catch {
      // The next SSE hint or polling tick retries; keep the last known bar.
    }
  }

  function scheduleRefresh(delay = 250): void {
    if (disposed || refreshTimer) return;
    refreshTimer = setTimeout(() => {
      refreshTimer = null;
      void refreshStatus();
    }, delay);
  }

  async function act(mailboxId: string, action: 'start' | 'pause' | 'resume'): Promise<void> {
    if (busyId) return;
    busyId = mailboxId;
    actionError = null;
    try {
      if (action === 'start') await api.mailboxes.archiveStart(mailboxId);
      else if (action === 'pause') await api.mailboxes.archivePause(mailboxId);
      else await api.mailboxes.archiveResume(mailboxId);
      await refreshStatus();
    } catch {
      actionError = mailboxId;
    } finally {
      busyId = null;
    }
  }

  onMount(() => {
    mounted = true;
    void refreshStatus();
    unsubscribe = onLiveEvent(() => scheduleRefresh());
    return () => {
      disposed = true;
      if (unsubscribe) unsubscribe();
      if (refreshTimer) clearTimeout(refreshTimer);
      if (flashTimer) clearTimeout(flashTimer);
    };
  });

  // Polling is the fallback when SSE is disconnected; active downloads poll
  // faster, idle sessions slowly.
  $effect(() => {
    if (!mounted) return;
    const interval = visible ? 2000 : 15000;
    const timer = setInterval(() => {
      void refreshStatus();
    }, interval);
    return () => clearInterval(timer);
  });
</script>

{#if visible}
  <div
    class="fixed inset-x-0 bottom-0 z-40 border-t border-border bg-background/95 shadow-[0_-2px_12px_rgba(0,0,0,0.08)] backdrop-blur"
    role="region"
    aria-label={t('statusDock.region')}
    aria-live="polite"
  >
    {#if expanded && active.length > 0}
      <div
        id="status-dock-details"
        class="mx-auto max-h-[45dvh] w-full max-w-4xl overflow-y-auto border-b border-border px-3 py-2.5 sm:px-6"
        role="region"
        aria-label={t('statusDock.expand')}
      >
        {#if actionError}
          <p class="mb-2 text-xs text-destructive" role="alert">{t('statusDock.failed')}</p>
        {/if}
        <ul class="space-y-2">
          {#each archives as mailbox (mailbox.id)}
            {@const a = mailbox.archive}
            {#if a}
              <li class="rounded-md border border-border/70 bg-muted/25 px-2.5 py-2 text-xs">
                <div class="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span class="min-w-0 flex-1 truncate font-medium text-foreground">{mailbox.name || mailbox.email}</span>
                  <span class="text-muted-foreground">{t(statusKey(a) as never)}</span>
                  <span class="tabular-nums text-muted-foreground">
                    {#if a.total > 0}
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
                  {/if}
                </div>
                {#if a.failed > 0}
                  <p class="mt-1 text-amber-700 dark:text-amber-400">
                    {t('statusDock.failedItems', { count: a.failed })}
                  </p>
                {/if}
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
    {/if}

    <div class="mx-auto flex w-full max-w-4xl items-center gap-2 px-3 py-2 sm:gap-3 sm:px-6">
      <span class="flex size-7 shrink-0 items-center justify-center text-muted-foreground" aria-hidden="true">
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
      <div class="min-w-0 flex-1">
        <div class="flex items-center justify-between gap-2 text-xs">
          <span class="truncate font-medium text-foreground">{t(phaseKey as never)}</span>
          <span class="shrink-0 tabular-nums text-muted-foreground">
            {#if totals.total > 0 && !totals.unknown}
              {t('statusDock.processed', { processed: totals.processed, total: totals.total })} · {percent}%
            {:else}
              {t('statusDock.processedUnknown', { processed: totals.processed })}
            {/if}
            {#if totals.bytes > 0} · {formatBytes(totals.bytes)}{/if}
            {#if totals.failed > 0} · {t('statusDock.failedCount', { count: totals.failed })}{/if}
          </span>
        </div>
        <div
          class="mt-1.5 h-1.5 w-full overflow-hidden rounded-full bg-muted"
          role="progressbar"
          aria-valuemin="0"
          aria-valuemax="100"
          aria-valuenow={percent ?? undefined}
          aria-valuetext={percent !== null ? `${percent}%` : t('statusDock.enumerating')}
        >
          {#if percent !== null}
            <div class="h-full rounded-full bg-primary transition-[width] duration-300" style={`width:${percent}%`}></div>
          {:else}
            <div class="h-full w-1/3 animate-pulse rounded-full bg-primary/60"></div>
          {/if}
        </div>
      </div>
      {#if active.length > 0}
        <button
          type="button"
          class="inline-flex h-8 shrink-0 items-center gap-1 rounded-md border border-border bg-background px-2 text-xs text-foreground hover:bg-muted"
          aria-expanded={expanded}
          aria-controls="status-dock-details"
          onclick={() => (expanded = !expanded)}
        >
          {#if expanded}
            <ChevronDown class="size-3.5" aria-hidden="true" />
            <span class="hidden sm:inline">{t('statusDock.collapse')}</span>
          {:else}
            <ChevronUp class="size-3.5" aria-hidden="true" />
            <span class="hidden sm:inline">{t('statusDock.expand')}</span>
          {/if}
        </button>
      {:else if flashDone}
        <button
          type="button"
          class="inline-flex size-8 shrink-0 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground"
          aria-label={t('statusDock.dismiss')}
          onclick={() => {
            flashDone = false;
            expanded = false;
            if (flashTimer) clearTimeout(flashTimer);
            flashTimer = null;
          }}
        >
          <X class="size-4" aria-hidden="true" />
        </button>
      {/if}
    </div>
  </div>
{/if}
