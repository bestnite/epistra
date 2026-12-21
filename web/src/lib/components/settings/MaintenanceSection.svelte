<script lang="ts">
  import { onDestroy, onMount } from 'svelte';
  import { api, type NotificationJobView, type StatusResponse } from '$lib/api';
  import {
    t, localizeError, errorCategory, jobStatusLabel, mailboxStateLabel
  } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { cn, formatBytes, formatDate as fmtDate, formatMailboxLabel } from '$lib/utils';
  import { announceSyncStarted, onSyncStarted } from '$lib/sync-bus';
  import Button from '$lib/components/ui/Button.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import SyncProgress from '$lib/components/SyncProgress.svelte';
  import {
    RefreshCw, Play, Pause, Database, HardDrive, Trash2, RotateCw,
    CheckCircle2, Clock, BellRing, Server, ListChecks, LoaderCircle, History
  } from '@lucide/svelte';

  let {
    mailboxes = [],
    onNavigate
  }: {
    mailboxes?: { id: string; name: string; email: string }[];
    onNavigate?: (section: string) => void;
  } = $props();

  let status = $state<StatusResponse | null>(null);
  let jobs = $state<NotificationJobView[]>([]);
  let loading = $state(true);
  let jobsLoading = $state(true);
  let loadError = $state('');
  let jobsError = $state('');
  let workersBusy = $state(false);
  let pauseOpen = $state(false);
  let cacheTarget = $state('');
  let cacheBusy = $state<'clear' | 'rebuild' | 'body' | ''>('');
  let clearOpen = $state(false);
  let rebuildOpen = $state(false);
  let clearBodyOpen = $state(false);
  let replayTarget = $state<NotificationJobView | null>(null);
  let replayOpen = $state(false);
  let replayingId = $state('');
  let replayError = $state('');
  let autoRefresh = $state(false);
  let timer: ReturnType<typeof setInterval> | null = null;
  let statusTimer: ReturnType<typeof setTimeout> | null = null;
  let stopSyncEvents: (() => void) | undefined;
  let lastRefresh = $state('');

  const workersPaused = $derived(Boolean(status?.workersPaused));
  const failedJobs = $derived(jobs.filter((j) => j.status === 'failed' || j.status === 'canceled'));
  const cache = $derived(status?.cache || null);
  const pendingListener = $derived(status?.pendingListener || null);
  const scopedStatus = $derived((status?.mailboxes || []).filter((m) => !cacheTarget || m.id === cacheTarget));
  const scopedBusy = $derived(scopedStatus.some(mailboxActive));
  const rebuilding = $derived(scopedStatus.some((m) => m.progress?.phase === 'rebuild'));

  function mailboxActive(m: StatusResponse['mailboxes'][number]): boolean {
    if (m.running || m.progress) return true;
    return Boolean(!status?.workersPaused && m.state === 'active' && !m.lastError && (m.initialSync || !m.lastSuccessAt));
  }
  const cacheTargetOptions = $derived([
    { value: '', label: t('settings.cache.allMailboxes') },
    ...(mailboxes.length ? mailboxes : (status?.mailboxes || []).map((m) => ({ id: m.id, name: m.name, email: m.email }))).map((m) => ({ value: m.id, label: formatMailboxLabel(m.name, m.email) }))
  ]);

  onMount(() => {
    void refreshAll();
    timer = setInterval(() => {
      if (autoRefresh && !document.hidden) void refreshAll(true);
    }, 15000);
    stopSyncEvents = onSyncStarted(() => { void refreshAll(true, false); });
  });

  onDestroy(() => {
    if (timer) clearInterval(timer);
    if (statusTimer) clearTimeout(statusTimer);
    stopSyncEvents?.();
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
      await refreshAll(true, false);
    }, 2000);
  }

  async function refreshAll(silent = false, includeJobs = true) {
    if (!silent) loading = true;
    loadError = '';
    try {
      status = await api.status();
      lastRefresh = new Date().toISOString();
      if (includeJobs) {
        if (!silent) await loadJobs();
        else void loadJobs(true);
      }
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
      ensureStatusPolling();
    }
  }

  async function loadJobs(silent = false) {
    if (!silent) jobsLoading = true;
    jobsError = '';
    try {
      const res = await api.notifications.jobs({ limit: 100 });
      jobs = res.jobs || [];
    } catch (err) {
      jobsError = localizeError(err);
    } finally {
      jobsLoading = false;
    }
  }

  async function pauseWorkers() {
    if (workersBusy) return;
    workersBusy = true;
    try {
      await api.maintenance.pauseWorkers();
      pauseOpen = false;
      app.toast({ title: t('settings.maintenance.workersPaused'), variant: 'success' });
      await refreshAll(true);
    } catch (err) {
      pauseOpen = false;
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      workersBusy = false;
    }
  }

  async function resumeWorkers() {
    if (workersBusy) return;
    workersBusy = true;
    try {
      await api.maintenance.resumeWorkers();
      app.toast({ title: t('settings.maintenance.resumed'), variant: 'success' });
      await refreshAll(true);
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      workersBusy = false;
    }
  }

  async function clearCache() {
    if (cacheBusy) return;
    cacheBusy = 'clear';
    clearOpen = false;
    try {
      const res = await api.maintenance.clearCache(cacheTarget || undefined);
      app.toast({ title: t('settings.maintenance.clearCacheDone', { count: res.cleared }), variant: 'success' });
      announceSyncStarted();
      await refreshAll(true, false);
      await loadJobs(true);
    } catch (err) {
      app.toast({ title: t('settings.maintenance.actionFailed', { reason: localizeError(err) }), variant: 'destructive' });
    } finally {
      cacheBusy = '';
    }
  }

  async function rebuildCache() {
    if (cacheBusy) return;
    cacheBusy = 'rebuild';
    rebuildOpen = false;
    try {
      await api.maintenance.rebuildCache(cacheTarget || undefined);
      announceSyncStarted();
      app.toast({ title: t('settings.maintenance.rebuildStarted'), variant: 'success' });
      await refreshAll(true, false);
    } catch (err) {
      app.toast({ title: t('settings.maintenance.actionFailed', { reason: localizeError(err) }), variant: 'destructive' });
    } finally {
      cacheBusy = '';
    }
  }

  async function clearBodyCache() {
    if (cacheBusy) return;
    cacheBusy = 'body';
    clearBodyOpen = false;
    try {
      const res = await api.maintenance.clearBodyCache(cacheTarget || undefined);
      app.toast({ title: t('settings.cache.bodyCleared', { count: res.cleared }), variant: 'success' });
      await refreshAll(true, false);
    } catch (err) {
      app.toast({ title: t('settings.maintenance.actionFailed', { reason: localizeError(err) }), variant: 'destructive' });
    } finally {
      cacheBusy = '';
    }
  }

  async function replayJob() {
    const j = replayTarget;
    if (!j || replayingId) return;
    replayingId = j.id;
    replayError = '';
    try {
      await api.notifications.replayJob(j.id);
      replayOpen = false;
      replayTarget = null;
      app.toast({ title: t('settings.maintenance.replayed'), variant: 'success' });
      await refreshAll(true);
      await loadJobs(true);
    } catch (err) {
      replayOpen = false;
      replayError = t('settings.maintenance.replayFailed', { reason: localizeError(err) });
      app.toast({ title: replayError, variant: 'destructive' });
    } finally {
      replayingId = '';
    }
  }

  function fmt(iso?: string): string {
    if (!iso) return t('settings.maintenance.never');
    try { return fmtDate(iso, 'yyyy-MM-dd HH:mm', ''); } catch { return iso; }
  }

  function jobStatusVariant(s: string): 'success' | 'destructive' | 'warning' | 'outline' | 'secondary' | 'primary' | 'muted' {
    if (s === 'sent') return 'success';
    if (s === 'failed') return 'destructive';
    if (s === 'sending' || s === 'pending') return 'warning';
    if (s === 'canceled') return 'secondary';
    return 'outline';
  }

  function mailboxList() {
    return status?.mailboxes || [];
  }

  function targetLabel(): string {
    if (!cacheTarget) return t('settings.cache.allMailboxes');
    const found = (mailboxes.length ? mailboxes : mailboxList()).find((m) => m.id === cacheTarget);
    return found ? (found.name || found.email || cacheTarget) : cacheTarget;
  }
</script>

<div class="flex flex-col gap-4">
  {#if loadError}
    <Banner variant="destructive">
      {#snippet actions()}<Button variant="outline" size="sm" onclick={() => refreshAll()}>{t('common.retry')}</Button>{/snippet}
      <span class="flex-1">{loadError}</span>
    </Banner>
  {/if}

  {#if pendingListener}
    <Banner variant="warning">
      {#snippet icon()}<Clock class="size-4" aria-hidden="true" />{/snippet}
      {#snippet actions()}{#if onNavigate}<Button variant="outline" size="sm" onclick={() => onNavigate('server')}>{t('settings.maintenance.openSettings')}</Button>{/if}{/snippet}
      <div class="flex flex-1 flex-col gap-0.5 text-xs">
        <span class="font-semibold">{t('settings.maintenance.pendingListenerTitle')}</span>
        <span>{t('settings.maintenance.pendingListenerBody', { host: pendingListener.host, port: pendingListener.port, time: fmt(pendingListener.deadline) })}</span>
      </div>
    </Banner>
  {/if}

  <!-- Status summary -->
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <div>
        <h2 class="flex items-center gap-1.5 text-sm font-semibold"><Server class="size-4" aria-hidden="true" /> {t('settings.maintenance.statusTitle')}</h2>
        {#if lastRefresh}<p class="mt-0.5 text-xs text-muted-foreground">{t('settings.maintenance.autoRefresh')} {fmt(lastRefresh)}</p>{/if}
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <label class="flex items-center gap-1.5 text-xs text-muted-foreground"><Checkbox checked={autoRefresh} onCheckedChange={(v) => { autoRefresh = v; }} ariaLabel={t('settings.maintenance.autoRefresh')} /><span>{t('settings.maintenance.autoRefresh')}</span></label>
        <Button variant="ghost" size="sm" loading={loading} onclick={() => refreshAll()}><RefreshCw class="size-3.5" aria-hidden="true" /> {t('settings.maintenance.refresh')}</Button>
      </div>
    </div>

    {#if loading && !status}
      <div class="mt-3 grid gap-2 sm:grid-cols-3">{#each Array(3) as _, i (i)}<Skeleton className="h-16 w-full" />{/each}</div>
    {:else if status}
      <dl class="mt-3 grid gap-2 text-xs sm:grid-cols-2 lg:grid-cols-4">
        <div class="rounded-md border border-border bg-muted/25 p-2.5">
          <dt class="text-xs text-muted-foreground">{t('settings.maintenance.version')}</dt>
          <dd class="mt-0.5 font-mono text-sm font-semibold">{status.version || '—'}</dd>
        </div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5">
          <dt class="text-xs text-muted-foreground">{t('settings.maintenance.databaseLabel')}</dt>
          <dd class="mt-0.5 flex flex-wrap items-center gap-1.5 font-semibold">
            <Badge variant={status.database?.healthy ? 'success' : 'destructive'}>{t(status.database?.healthy ? 'settings.maintenance.databaseHealthy' : 'settings.maintenance.databaseUnhealthy', { engine: status.database?.engine || '—' })}</Badge>
          </dd>
          {#if status.database?.message}<dd class="mt-1 break-words text-xs text-muted-foreground">{status.database.message}</dd>{/if}
        </div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5">
          <dt class="text-xs text-muted-foreground">{t('settings.maintenance.workers')}</dt>
          <dd class="mt-0.5 flex items-center gap-1.5 font-semibold">
            <Badge variant={workersPaused ? 'warning' : 'success'}>{workersPaused ? t('settings.maintenance.workersPaused') : t('settings.maintenance.workersRunning')}</Badge>
          </dd>
        </div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5">
          <dt class="text-xs text-muted-foreground">{t('settings.maintenance.setupComplete')}</dt>
          <dd class="mt-0.5 flex items-center gap-1.5 font-semibold">
            <Badge variant={status.setupComplete ? 'success' : 'warning'}>{status.setupComplete ? t('common.yes') : t('common.no')}</Badge>
            {#if status.startedAt}<span class="text-xs font-normal text-muted-foreground">{fmt(status.startedAt)}</span>{/if}
          </dd>
        </div>
      </dl>
      <div class="mt-3 flex flex-wrap items-center gap-2 border-t border-border pt-3">
        {#if workersPaused}<p class="mr-auto text-xs text-warning-fg">{t('sidebar.workersPausedNote')}</p>{/if}
        {#if workersPaused}
          <Button variant="primary" size="sm" loading={workersBusy} onclick={resumeWorkers}><Play class="size-3.5" aria-hidden="true" /> {t('settings.maintenance.resumeWorkers')}</Button>
        {:else}
          <Button variant="outline" size="sm" disabled={workersBusy} onclick={() => { pauseOpen = true; }}><Pause class="size-3.5" aria-hidden="true" /> {t('settings.maintenance.pauseWorkers')}</Button>
        {/if}
      </div>
    {/if}
  </section>

  <!-- Sync table -->
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <ListChecks class="size-4" aria-hidden="true" /> {t('settings.maintenance.syncTitle')}
        <HintTip text={t('sidebar.recentListNote')} ariaLabel={t('common.helpLabel', { label: t('settings.maintenance.syncTitle') })} />
      </h2>
    </div>
    {#if !status || mailboxList().length === 0}
      <p class="mt-3 rounded-md border border-dashed border-border p-4 text-center text-xs text-muted-foreground">{t('settings.maintenance.noMailboxes')}</p>
    {:else}
      <div class="mt-3 overflow-x-auto rounded-lg border border-border">
        <table class="w-full min-w-[44rem] border-collapse text-left text-xs">
          <thead class="bg-muted/35 text-xs uppercase tracking-wide text-muted-foreground">
            <tr>
              <th class="px-2.5 py-2 font-semibold">{t('settings.maintenance.mailbox')}</th>
              <th class="px-2.5 py-2 font-semibold">{t('settings.maintenance.state')}</th>
              <th class="px-2.5 py-2 font-semibold">{t('settings.maintenance.lastSuccess')}</th>
              <th class="px-2.5 py-2 font-semibold">{t('settings.maintenance.nextRun')}</th>
              <th class="px-2.5 py-2 font-semibold">{t('settings.maintenance.lastError')}</th>
              <th class="px-2.5 py-2 font-semibold">{t('settings.maintenance.gap')}</th>
            </tr>
          </thead>
          <tbody>
            {#each mailboxList() as m (m.id)}
              <tr class="border-t border-border align-top">
                <td class="px-2.5 py-2"><p class="font-medium">{m.name}</p><p class="text-xs text-muted-foreground">{m.email} · {m.provider}</p></td>
                <td class="px-2.5 py-2">
                  <Badge variant={m.state === 'active' ? 'success' : m.state === 'error' ? 'destructive' : 'warning'}>{mailboxStateLabel(m.state)}</Badge>
                  {#if mailboxActive(m)}<div class="mt-1.5 min-w-[10rem]"><SyncProgress mailbox={m} /></div>{/if}
                </td>
                <td class="px-2.5 py-2 tabular-nums text-muted-foreground">{fmt(m.lastSuccessAt)}</td>
                <td class="px-2.5 py-2 tabular-nums text-muted-foreground">{fmt(m.nextRunAt)}</td>
                <td class="px-2.5 py-2 text-muted-foreground">{#if m.lastError}<span class="text-destructive">{errorCategory(m.lastError)}</span>{:else}—{/if}</td>
                <td class="px-2.5 py-2">{#if m.possibleGap}<Badge variant="warning">{t('settings.maintenance.gapYesLabel')}</Badge>{#if m.gapNote}<p class="mt-1 text-xs text-warning-fg">{m.gapNote}</p>{/if}{:else}<span class="text-muted-foreground">{t('settings.maintenance.gapNo')}</span>{/if}</td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    {/if}
  </section>

  <!-- Cache -->
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <HardDrive class="size-4" aria-hidden="true" /> {t('settings.maintenance.cacheTitle')}
        <HintTip text={t('settings.cache.retentionNote')} ariaLabel={t('common.helpLabel', { label: t('settings.maintenance.cacheTitle') })} />
      </h2>
    </div>
    {#if cache}
      <dl class="mt-3 grid grid-cols-2 gap-2 text-xs sm:grid-cols-3 lg:grid-cols-6">
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.maintenance.cacheMessagesLabel')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{cache.messages}</dd><dd class="text-xs text-muted-foreground">{formatBytes(cache.messageBytes)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.cache.messageBodies')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{cache.messageBodies}</dd><dd class="text-xs text-muted-foreground">{formatBytes(cache.messageBodyBytes)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.maintenance.cacheDraftsLabel')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{cache.drafts}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.maintenance.cacheUploadsLabel')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{cache.uploads}</dd><dd class="text-xs text-muted-foreground">{formatBytes(cache.uploadBytes)}</dd></div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.maintenance.cacheJobsLabel')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{cache.pendingJobs}</dd>{#if cache.failedJobs}<dd class="text-xs text-destructive">{t('settings.maintenance.cacheJobsFailed', { failed: cache.failedJobs })}</dd>{/if}</div>
        <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.maintenance.cacheUnresolvedLabel')}</dt><dd class="mt-0.5 text-base font-semibold tabular-nums">{cache.unresolvedAttempts ?? 0}</dd></div>
      </dl>
    {:else}
      <p class="mt-3 text-xs text-muted-foreground">{t('common.loading')}</p>
    {/if}
    <div class="mt-3 flex flex-wrap items-end gap-2 border-t border-border pt-3">
      <label class="flex min-w-[12rem] flex-1 flex-col gap-1 sm:max-w-xs">
        <span class="label-text">{t('settings.maintenance.mailbox')}</span>
        <Select value={cacheTarget} options={cacheTargetOptions} ariaLabel={t('settings.maintenance.mailbox')} onValueChange={(v) => { cacheTarget = v; }} />
      </label>
      <div class="flex flex-wrap gap-2">
        <Button variant="outline" size="sm" loading={cacheBusy === 'clear'} disabled={Boolean(cacheBusy) || scopedBusy} onclick={() => { clearOpen = true; }}><Trash2 class="size-3.5" aria-hidden="true" /> {t('settings.maintenance.clearCache')}</Button>
        <Button variant="outline" size="sm" loading={cacheBusy === 'rebuild' || rebuilding} disabled={Boolean(cacheBusy) || scopedBusy} onclick={() => { rebuildOpen = true; }}><RotateCw class="size-3.5" aria-hidden="true" /> {t('settings.maintenance.rebuildCache')}</Button>
        <Button variant="outline" size="sm" loading={cacheBusy === 'body'} disabled={Boolean(cacheBusy) || scopedBusy} onclick={() => { clearBodyOpen = true; }}><Trash2 class="size-3.5" aria-hidden="true" /> {t('settings.cache.clearBodyButton')}</Button>
      </div>
    </div>
  </section>

  <!-- Failed jobs -->
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <BellRing class="size-4" aria-hidden="true" /> {t('settings.maintenance.failedJobsTitle')}
        <HintTip text={`${t('settings.maintenance.jobsTitle')} · ${t('settings.maintenance.replayNote')}`} ariaLabel={t('common.helpLabel', { label: t('settings.maintenance.failedJobsTitle') })} />
      </h2>
      <Button variant="ghost" size="sm" loading={jobsLoading} onclick={() => loadJobs()}><RefreshCw class="size-3.5" aria-hidden="true" /> {t('common.refresh')}</Button>
    </div>
    {#if jobsError}
      <Banner variant="destructive" className="mt-3">
        {#snippet actions()}<Button variant="outline" size="sm" onclick={() => loadJobs()}>{t('common.retry')}</Button>{/snippet}
        <span class="flex-1">{jobsError}</span>
      </Banner>
    {:else if jobsLoading && jobs.length === 0}
      <div class="mt-3 flex items-center gap-2 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('common.loading')}</div>
    {:else if failedJobs.length === 0}
      <div class="mt-3 flex items-center gap-2 rounded-lg border border-dashed border-border p-4 text-xs text-muted-foreground"><CheckCircle2 class="size-4 text-success-fg" aria-hidden="true" /> {t('settings.maintenance.noFailedJobs')}</div>
    {:else}
      <ul class="mt-3 flex flex-col gap-2">
        {#each failedJobs as j (j.id)}
          <li class="rounded-lg border border-border bg-muted/15 p-3 text-xs">
            <div class="flex flex-wrap items-start gap-2">
              <div class="min-w-0 flex-1">
                <div class="flex flex-wrap items-center gap-1.5">
                  <Badge variant={jobStatusVariant(j.status)}>{jobStatusLabel(j.status)}</Badge>
                  <span class="font-semibold">{j.destinationName || j.destinationId}</span>
                  {#if j.mailboxName || j.mailboxId}<span class="text-muted-foreground">· {j.mailboxName || j.mailboxId}</span>{/if}
                </div>
                <p class="mt-1 flex flex-wrap gap-x-3 gap-y-0.5 text-xs text-muted-foreground">
                  <span>{t('settings.maintenance.jobAttempts', { attempts: j.attempts, max: j.maxAttempts })}</span>
                  {#if j.nextAttemptAt}<span>{t('settings.maintenance.jobNextAttempt', { time: fmt(j.nextAttemptAt) })}</span>{/if}
                  {#if j.createdAt}<span>{t('settings.maintenance.lastAttempt')}: {fmt(j.createdAt)}</span>{/if}
                  {#if j.lastHttpStatus}<span>HTTP {j.lastHttpStatus}</span>{/if}
                </p>
                {#if j.lastError}<p class="mt-1 break-words rounded border border-destructive/30 bg-destructive/5 px-2 py-1 text-xs text-destructive">{t('settings.maintenance.jobError', { error: j.lastError })}</p>{/if}
              </div>
              <Button variant="outline" size="sm" loading={replayingId === j.id} disabled={Boolean(replayingId)} onclick={() => { replayTarget = j; replayOpen = true; }}>
                <Play class="size-3.5" aria-hidden="true" /> {replayingId === j.id ? t('settings.maintenance.replaying') : t('settings.maintenance.replayJob')}
              </Button>
            </div>
          </li>
        {/each}
      </ul>
    {/if}
  </section>
</div>

<AlertDialog
  bind:open={pauseOpen}
  title={t('settings.maintenance.pauseWorkersConfirmTitle')}
  description={t('settings.maintenance.pauseWorkersConfirmBody')}
  confirmLabel={t('settings.maintenance.pauseWorkers')}
  pending={workersBusy}
  destructive
  onConfirm={pauseWorkers}
/>
<AlertDialog
  bind:open={clearOpen}
  title={t('settings.cache.clearConfirmTitle')}
  description={t('settings.cache.clearConfirmBody', { target: targetLabel() })}
  confirmLabel={t('settings.maintenance.clearCache')}
  pending={cacheBusy === 'clear'}
  destructive
  onConfirm={clearCache}
/>
<AlertDialog
  bind:open={rebuildOpen}
  title={t('settings.cache.rebuildConfirmTitle')}
  description={t('settings.cache.rebuildConfirmBody', { target: targetLabel() })}
  confirmLabel={t('settings.maintenance.rebuildCache')}
  pending={cacheBusy === 'rebuild'}
  destructive
  onConfirm={rebuildCache}
/>
<AlertDialog
  bind:open={clearBodyOpen}
  title={t('settings.cache.clearBodyConfirmTitle')}
  description={t('settings.cache.clearBodyConfirmBody', { target: targetLabel() })}
  confirmLabel={t('settings.cache.clearBodyButton')}
  pending={cacheBusy === 'body'}
  destructive
  onConfirm={clearBodyCache}
/>
<AlertDialog
  bind:open={replayOpen}
  title={t('settings.maintenance.replayConfirmTitle')}
  description={t('settings.maintenance.replayConfirmBody', { destination: replayTarget?.destinationName || replayTarget?.destinationId || '' })}
  confirmLabel={t('settings.maintenance.replayJob')}
  pending={Boolean(replayingId)}
  onConfirm={replayJob}
  onCancel={() => { replayTarget = null; }}
/>
