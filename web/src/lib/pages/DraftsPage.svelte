<script lang="ts">
  import { onMount } from 'svelte';
  import { api, ApiError, type Draft, type MailboxView, type SettingsResponse } from '$lib/api';
  import { t, localizeError, currentLocale } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { resources } from '$lib/resources.svelte';
  import { router } from '$lib/router.svelte';
  import { clock } from '$lib/clock.svelte';
  import { cn, formatDate, formatMessageDate, uuid } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import ScrollArea from '$lib/components/ui/ScrollArea.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import DropdownMenu, { type MenuItem } from '$lib/components/ui/DropdownMenu.svelte';
  import {
    ArrowLeft, FileText, PencilLine, Search, RefreshCw, LoaderCircle, CircleAlert,
    Paperclip, Copy, Trash2, CheckCheck, Send, X
  } from '@lucide/svelte';

  type BatchResultItem = { id: string; label: string; status: string; detail: string };

  let drafts = $state<Draft[]>([]);
  let mailboxes = $state<MailboxView[]>([]);
  let loading = $state(true);
  let loaded = $state(false);
  let loadError = $state('');
  let refreshing = $state(false);
  let query = $state('');
  let mailboxFilter = $state('');
  let dateFormat = $state('yyyy-MM-dd HH:mm');
  let relativeDates = $state(true);
  let timeZone = $state('');
  let busyId = $state('');
  let deleteTarget = $state<Draft | null>(null);
  let deleteOpen = $state(false);
  let deleteBusy = $state(false);
  let selectMode = $state(false);
  let selectedIds = $state<Set<string>>(new Set());
  let batchBusy = $state(false);
  let batchOp = $state<'' | 'send' | 'discard'>('');
  let batchProgress = $state({ done: 0, total: 0 });
  let batchSendOpen = $state(false);
  let batchDiscardOpen = $state(false);
  let batchResultOpen = $state(false);
  let batchResultKind = $state<'send' | 'discard'>('send');
  let batchResultOk = $state(0);
  let batchResultIssues = $state<BatchResultItem[]>([]);
  let destroyed = false;
  let loadSeq = 0;
  let lastLoaded = 0;
  let loadedRevision = -1;

  const mailboxById = $derived(new Map(mailboxes.map((m) => [m.id, m])));
  const mailboxOptions = $derived([
    { value: '', label: t('drafts.allMailboxes') },
    ...mailboxes.map((m) => ({ value: m.id, label: m.name }))
  ]);
  const visibleDrafts = $derived.by(() => {
    const q = query.trim().toLowerCase();
    return drafts
      .filter((d) => {
        if (mailboxFilter && d.mailboxId !== mailboxFilter) return false;
        if (!q) return true;
        const mailbox = mailboxById.get(d.mailboxId);
        const haystack = [
          d.subject || '',
          d.bodyText || '',
          draftSnippet(d),
          ...(d.to || []).flatMap((a) => [a.name || '', a.email || '']),
          ...(d.cc || []).flatMap((a) => [a.name || '', a.email || '']),
          ...(d.bcc || []).flatMap((a) => [a.name || '', a.email || '']),
          mailbox?.name || '',
          mailbox?.email || '',
          d.mailboxId
        ].join('\n').toLowerCase();
        return haystack.includes(q);
      })
      .sort((a, b) => {
        const diff = new Date(b.updatedAt).getTime() - new Date(a.updatedAt).getTime();
        return diff !== 0 ? diff : b.id.localeCompare(a.id);
      });
  });
  const hasFilters = $derived(Boolean(query.trim() || mailboxFilter));
  const selectedDrafts = $derived(visibleDrafts.filter((d) => selectedIds.has(d.id)));
  const allVisibleSelected = $derived(visibleDrafts.length > 0 && selectedDrafts.length === visibleDrafts.length);
  const someVisibleSelected = $derived(selectedDrafts.length > 0 && selectedDrafts.length < visibleDrafts.length);
  const batchProgressText = $derived.by(() => {
    if (!batchBusy) return '';
    const params = { done: batchProgress.done, total: batchProgress.total };
    return batchOp === 'send'
      ? t('drafts.batchSendingProgress', params)
      : t('drafts.batchDiscardingProgress', params);
  });

  $effect(() => {
    if (batchBusy) return;
    const visible = new Set(visibleDrafts.map((d) => d.id));
    let changed = false;
    const next = new Set<string>();
    for (const id of selectedIds) {
      if (visible.has(id)) next.add(id);
      else changed = true;
    }
    if (changed) selectedIds = next;
  });

  onMount(() => {
    void init();
    const release = resources.subscribe((event) => {
      if (document.hidden || loading || refreshing || batchBusy) return;
      if (event.kind === 'resume' && (loadedRevision !== resources.draftRevision || Date.now() - lastLoaded > 30_000)) void load(false);
    });
    return () => {
      destroyed = true;
      loadSeq += 1;
      release();
    };
  });

  function normalizeDraft(d: Draft): Draft {
    return {
      ...d,
      mode: d.mode === 'plain' ? 'plain' : 'rich',
      to: d.to || [],
      cc: d.cc || [],
      bcc: d.bcc || [],
      inlineUploadIds: d.inlineUploadIds || [],
      attachmentIds: d.attachmentIds || []
    };
  }

  function sortMailboxes(list: MailboxView[]): MailboxView[] {
    return [...list].sort((a, b) => (a.sortOrder || 0) - (b.sortOrder || 0));
  }

  function applySettings(resp: SettingsResponse | null | undefined): void {
    if (!resp) return;
    const get = (key: string, fallback: unknown) => {
      const item = resp.snapshot?.items?.[key];
      if (item && item.value !== undefined) return item.value;
      const def = resp.definitions?.find((d) => d.key === key);
      return def?.value !== undefined ? def.value : fallback;
    };
    dateFormat = String(get('appearance.dateFormat', 'yyyy-MM-dd HH:mm'));
    relativeDates = Boolean(get('appearance.relativeDates', true));
    timeZone = String(get('appearance.timeZone', ''));
  }

  async function init() {
    void load(true);
    const cachedMailboxes = resources.mailboxes;
    const cachedSettings = resources.peekSettings();
    if (cachedMailboxes) mailboxes = sortMailboxes(cachedMailboxes);
    if (cachedSettings) applySettings(cachedSettings);
    try {
      const [list, settings] = await Promise.all([
        resources.getMailboxes().catch(() => [] as MailboxView[]),
        resources.getSettings().catch(() => null)
      ]);
      if (destroyed) return;
      mailboxes = sortMailboxes(list);
      applySettings(settings);
    } catch {
      // Defaults suffice when settings or mailboxes are unavailable.
    }
  }

  async function load(initial: boolean) {
    if (!initial && (loading || refreshing)) return;
    const token = ++loadSeq;
    const epoch = resources.epoch;
    const countRevision = resources.draftRevision;
    if (initial) {
      loading = true;
      loadError = '';
    } else {
      refreshing = true;
    }
    try {
      const res = await api.drafts.list();
      if (token !== loadSeq || destroyed || epoch !== resources.epoch) return;
      if (!Array.isArray(res.drafts)) throw new Error('invalid draft list');
      const editable = res.drafts.map(normalizeDraft).filter((d) => !d.status || d.status === 'draft');
      loadedRevision = countRevision;
      lastLoaded = Date.now();
      drafts = editable;
      loaded = true;
      loadError = '';
      // Only a complete global editable list from the current session may
      // replace the shared draft badge count.
      if (countRevision === resources.draftRevision) resources.setDraftCount(editable.length);
    } catch (err) {
      if (token !== loadSeq || destroyed || epoch !== resources.epoch) return;
      if (initial || !loaded) loadError = localizeError(err);
      else app.toast({ title: t('drafts.loadError', { reason: localizeError(err) }), variant: 'destructive' });
    } finally {
      if (token === loadSeq && !destroyed) {
        loading = false;
        refreshing = false;
      }
    }
  }

  function composeNew() {
    const qs = new URLSearchParams({ returnTo: '/drafts' });
    if (mailboxFilter) qs.set('mailboxId', mailboxFilter);
    router.navigate(`/compose?${qs.toString()}`);
  }

  function openDraft(d: Draft) {
    router.navigate(`/compose?id=${encodeURIComponent(d.id)}&returnTo=%2Fdrafts`);
  }

  function subjectLabel(d: Draft): string {
    return d.subject?.trim() || t('drafts.noSubject');
  }

  function draftSnippet(d: Draft): string {
    const rawText = (d.bodyText || '').trim();
    if (rawText) return rawText.replace(/\s+/g, ' ').trim();
    const rawHtml = (d.bodyHtml || '').trim();
    if (!rawHtml) return '';
    try {
      const doc = new DOMParser().parseFromString(rawHtml, 'text/html');
      doc.querySelectorAll('script, style, noscript').forEach((el) => el.remove());
      return (doc.body.textContent || '').replace(/\s+/g, ' ').trim();
    } catch {
      return rawHtml.replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim();
    }
  }

  function draftRecipients(d: Draft) {
    if ((d.to || []).length) return d.to || [];
    if ((d.cc || []).length) return d.cc || [];
    return d.bcc || [];
  }

  function recipientSummary(d: Draft): string {
    const list = draftRecipients(d);
    if (!list.length) return t('drafts.noRecipients');
    const separator = currentLocale().startsWith('zh') ? '、' : ', ';
    const shown = list.slice(0, 2).map((a) => a.name || a.email);
    return shown.join(separator) + (list.length > 2 ? ` +${list.length - 2}` : '');
  }

  function recipientFull(d: Draft): string {
    return draftRecipients(d)
      .map((a) => (a.name ? `${a.name} <${a.email}>` : a.email))
      .join(', ');
  }

  function mailboxName(d: Draft): string {
    return mailboxById.get(d.mailboxId)?.name || d.mailboxId;
  }

  function mailboxEmail(d: Draft): string {
    return mailboxById.get(d.mailboxId)?.email || '';
  }

  function formatUpdated(d: Draft): string {
    return formatMessageDate(d.updatedAt, relativeDates, dateFormat, timeZone, clock.now, currentLocale());
  }

  function attachmentCount(d: Draft): number {
    return (d.attachmentIds || []).length;
  }

  function clearFilters() {
    query = '';
    mailboxFilter = '';
  }

  async function duplicateDraft(d: Draft) {
    if (busyId) return;
    busyId = d.id;
    try {
      const res = await api.drafts.duplicate(d.id);
      const copy = res?.draft ? normalizeDraft(res.draft) : null;
      if (copy) drafts = [copy, ...drafts.filter((x) => x.id !== copy.id)];
      else await load(false);
      app.toast({ title: t('drafts.duplicateDone'), variant: 'success' });
    } catch (err) {
      app.toast({ title: t('drafts.duplicateFailed', { reason: localizeError(err) }), variant: 'destructive' });
    } finally {
      busyId = '';
    }
  }

  function askDiscard(d: Draft) {
    deleteTarget = d;
    deleteOpen = true;
  }

  async function confirmDiscard() {
    const target = deleteTarget;
    if (!target || deleteBusy) return;
    deleteBusy = true;
    try {
      await api.drafts.remove(target.id);
      drafts = drafts.filter((d) => d.id !== target.id);
      deleteOpen = false;
      deleteTarget = null;
      app.toast({ title: t('drafts.discarded'), variant: 'success' });
    } catch (err) {
      deleteOpen = false;
      app.toast({ title: t('drafts.discardFailed', { reason: localizeError(err) }), variant: 'destructive' });
      void load(false);
    } finally {
      deleteBusy = false;
    }
  }

  function toggleSelectMode() {
    if (batchBusy) return;
    selectMode = !selectMode;
    if (!selectMode) selectedIds = new Set();
  }

  function exitSelectMode() {
    if (batchBusy) return;
    selectMode = false;
    selectedIds = new Set();
  }

  function toggleSelect(id: string, checked: boolean) {
    if (batchBusy) return;
    const next = new Set(selectedIds);
    if (checked) next.add(id);
    else next.delete(id);
    selectedIds = next;
  }

  function toggleAllVisible(checked: boolean) {
    if (batchBusy) return;
    selectedIds = checked ? new Set(visibleDrafts.map((d) => d.id)) : new Set();
  }

  function handleDraftClick(d: Draft) {
    if (batchBusy) return;
    if (selectMode) toggleSelect(d.id, !selectedIds.has(d.id));
    else openDraft(d);
  }

  function askBatchSend() {
    if (batchBusy || selectedDrafts.length === 0) return;
    batchSendOpen = true;
  }

  function askBatchDiscard() {
    if (batchBusy || selectedDrafts.length === 0) return;
    batchDiscardOpen = true;
  }

  function batchSendFailureDetail(err: unknown): string {
    if (err instanceof ApiError) {
      const code = (err.title || '').toLowerCase();
      if (code.includes('in_progress')) return t('compose.sendInProgressBody');
      if (code.includes('already_attempted')) return t('drafts.batchSendAttemptedDetail');
      if (err.status === 409 || code.includes('conflict') || code.includes('version') || code.includes('not_sendable')) {
        return t('compose.sendConflictBody');
      }
    }
    return localizeError(err);
  }

  function batchDiscardFailureDetail(err: unknown): string {
    if (err instanceof ApiError) {
      const code = (err.title || '').toLowerCase();
      if (code.includes('in_progress')) return t('drafts.discardPendingDetail');
    }
    return localizeError(err);
  }

  async function confirmBatchSend() {
    if (batchBusy) return;
    const targets = selectedDrafts.map((d) => ({ id: d.id, version: d.version, label: subjectLabel(d) }));
    batchSendOpen = false;
    if (!targets.length) return;
    batchBusy = true;
    batchOp = 'send';
    batchProgress = { done: 0, total: targets.length };
    const issues: BatchResultItem[] = [];
    const accepted = new Set<string>();
    for (let i = 0; i < targets.length; i += 1) {
      if (destroyed) return;
      const target = targets[i];
      try {
        const res = await api.drafts.send(target.id, target.version, uuid());
        if (destroyed) return;
        const status = res?.attempt?.status || 'unknown';
        if (status === 'accepted') {
          accepted.add(target.id);
        } else {
          const outcome = status === 'partial'
            ? { status: t('compose.sendPartialTitle'), detail: t('compose.sendPartialBody') }
            : status === 'rejected'
              ? { status: t('compose.sendRejectedTitle'), detail: t('compose.sendRejectedBody') }
              : status === 'pending'
                ? { status: t('compose.sendInProgressTitle'), detail: t('compose.sendInProgressBody') }
                : { status: t('compose.sendUnknownTitle'), detail: t('compose.sendUnknownBody') };
          issues.push({ id: target.id, label: target.label, ...outcome });
        }
      } catch (err) {
        if (destroyed) return;
        issues.push({
          id: target.id,
          label: target.label,
          status: t('drafts.batchSendFailedLabel'),
          detail: batchSendFailureDetail(err)
        });
      }
      batchProgress = { done: i + 1, total: targets.length };
    }
    if (destroyed) return;
    if (accepted.size) drafts = drafts.filter((d) => !accepted.has(d.id));
    selectedIds = new Set();
    await load(true);
    if (destroyed) return;
    selectMode = false;
    batchBusy = false;
    batchOp = '';
    batchProgress = { done: 0, total: 0 };
    batchResultKind = 'send';
    batchResultOk = accepted.size;
    batchResultIssues = issues;
    batchResultOpen = true;
  }

  async function confirmBatchDiscard() {
    if (batchBusy) return;
    const targets = selectedDrafts.map((d) => ({ id: d.id, label: subjectLabel(d) }));
    batchDiscardOpen = false;
    if (!targets.length) return;
    batchBusy = true;
    batchOp = 'discard';
    batchProgress = { done: 0, total: targets.length };
    const issues: BatchResultItem[] = [];
    const discarded = new Set<string>();
    for (let i = 0; i < targets.length; i += 1) {
      if (destroyed) return;
      const target = targets[i];
      try {
        await api.drafts.remove(target.id);
        if (destroyed) return;
        discarded.add(target.id);
      } catch (err) {
        if (destroyed) return;
        issues.push({
          id: target.id,
          label: target.label,
          status: t('drafts.batchDiscardFailedLabel'),
          detail: batchDiscardFailureDetail(err)
        });
      }
      batchProgress = { done: i + 1, total: targets.length };
    }
    if (destroyed) return;
    if (discarded.size) drafts = drafts.filter((d) => !discarded.has(d.id));
    selectedIds = new Set();
    await load(true);
    if (destroyed) return;
    selectMode = false;
    batchBusy = false;
    batchOp = '';
    batchProgress = { done: 0, total: 0 };
    batchResultKind = 'discard';
    batchResultOk = discarded.size;
    batchResultIssues = issues;
    batchResultOpen = true;
  }

  function batchResultSummary(): string {
    const failed = batchResultIssues.length;
    if (batchResultKind === 'send') {
      return failed
        ? t('drafts.batchSendWithIssues', { ok: batchResultOk, failed })
        : t('drafts.batchSendAllOk', { ok: batchResultOk });
    }
    return failed
      ? t('drafts.batchDiscardWithIssues', { ok: batchResultOk, failed })
      : t('drafts.batchDiscardAllOk', { ok: batchResultOk });
  }

  function rowItems(d: Draft): MenuItem[] {
    return [
      { label: t('drafts.open'), icon: PencilLine, onSelect: () => openDraft(d) },
      { label: t('drafts.duplicate'), icon: Copy, onSelect: () => void duplicateDraft(d) },
      {
        label: t('drafts.discard'),
        icon: Trash2,
        destructive: true,
        separatorBefore: true,
        disabled: Boolean(busyId),
        onSelect: () => askDiscard(d)
      }
    ];
  }
</script>

<svelte:head><title>{t('drafts.title')} · {t('common.appName')}</title></svelte:head>

<div class="flex h-full w-full flex-col overflow-hidden bg-background text-foreground">
  <header class="shrink-0 border-b border-border bg-background">
    <div class="mx-auto flex w-full max-w-4xl flex-wrap items-center gap-2 px-2.5 py-2 md:px-4">
      <Button variant="ghost" size="sm" className="-ml-1" disabled={batchBusy} onclick={() => router.navigate(router.mainHref())} ariaLabel={t('drafts.backToMail')}>
        <ArrowLeft class="size-4" aria-hidden="true" />
        <span class="hidden sm:inline">{t('drafts.backToMail')}</span>
      </Button>
      <div class="min-w-0">
        <h1 class="truncate text-base font-semibold leading-tight tracking-tight">{t('drafts.title')}</h1>
        <p class="truncate text-xs text-muted-foreground">{t('drafts.count', { count: drafts.length })}</p>
      </div>
      <div class="ml-auto flex items-center gap-1.5">
        <IconButton
          label={selectMode ? t('drafts.exitSelectMode') : t('drafts.selectMode')}
          active={selectMode}
          disabled={batchBusy || (!selectMode && visibleDrafts.length === 0)}
          onclick={toggleSelectMode}
        >
          <CheckCheck class="size-4" aria-hidden="true" />
        </IconButton>
        <IconButton
          label={refreshing ? t('sidebar.refreshing') : t('drafts.refresh')}
          disabled={loading || refreshing || batchBusy}
          onclick={() => void load(false)}
        >
          {#if refreshing}<LoaderCircle class="size-4 animate-spin" aria-hidden="true" />{:else}<RefreshCw class="size-4" aria-hidden="true" />{/if}
        </IconButton>
        <Button variant="primary" size="sm" disabled={batchBusy} onclick={composeNew}>
          <PencilLine class="size-3.5" aria-hidden="true" />
          {t('drafts.compose')}
        </Button>
      </div>
    </div>
  </header>

  <ScrollArea className="min-h-0 flex-1" viewportClass="scroll-area">
    <div class="mx-auto flex w-full max-w-4xl flex-col gap-3 px-2.5 py-3 md:px-4 md:py-4">
      <div class="flex flex-col gap-2 sm:flex-row sm:items-center">
        <div class="search-box min-w-0 flex-1">
          <Search aria-hidden="true" />
          <input
            type="search"
            bind:value={query}
            placeholder={t('drafts.searchPlaceholder')}
            aria-label={t('drafts.searchLabel')}
            disabled={batchBusy}
          />
        </div>
        <Select
          className="w-full sm:w-52"
          value={mailboxFilter}
          options={mailboxOptions}
          disabled={batchBusy}
          ariaLabel={t('drafts.mailboxFilter')}
          onValueChange={(v) => { mailboxFilter = v; }}
        />
      </div>

      {#if selectMode}
        <div class="flex flex-wrap items-center gap-2 rounded-[var(--radius)] border border-border bg-muted/50 px-2.5 py-2 text-xs" role="toolbar" aria-label={t('drafts.batchToolbar')}>
          {#if batchBusy}
            <span class="inline-flex items-center gap-1.5 font-medium text-foreground" role="status">
              <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
              {batchProgressText}
            </span>
          {:else}
            <div class="flex items-center gap-2 font-medium text-foreground">
              <Checkbox
                checked={allVisibleSelected}
                indeterminate={someVisibleSelected}
                disabled={visibleDrafts.length === 0}
                ariaLabel={t('drafts.selectAllVisible')}
                onCheckedChange={(v) => toggleAllVisible(Boolean(v))}
              />
              <span>{t('drafts.selectedCount', { count: selectedDrafts.length })}</span>
            </div>
          {/if}
          <span class="flex-1"></span>
          <Button variant="outline" size="sm" disabled={batchBusy || selectedDrafts.length === 0} loading={batchBusy && batchOp === 'send'} onclick={askBatchSend}>
            {#if !(batchBusy && batchOp === 'send')}<Send class="size-3.5" aria-hidden="true" />{/if}
            {t('drafts.batchSend')}
          </Button>
          <Button variant="outline" size="sm" disabled={batchBusy || selectedDrafts.length === 0} loading={batchBusy && batchOp === 'discard'} onclick={askBatchDiscard}>
            {#if !(batchBusy && batchOp === 'discard')}<Trash2 class="size-3.5" aria-hidden="true" />{/if}
            {t('drafts.batchDiscard')}
          </Button>
          <IconButton label={t('drafts.exitSelectMode')} size="sm" disabled={batchBusy} onclick={exitSelectMode}>
            <X class="size-3.5" aria-hidden="true" />
          </IconButton>
        </div>
      {/if}

      {#if loadError && drafts.length > 0}
        <Banner variant="destructive" className="w-full">
          {#snippet actions()}
            <Button variant="outline" size="sm" onclick={() => void load(true)}>{t('common.retry')}</Button>
          {/snippet}
          <span>{t('drafts.loadError', { reason: loadError })}</span>
        </Banner>
      {/if}

      {#if loading && drafts.length === 0}
        <div class="flex flex-col gap-2" role="status" aria-label={t('drafts.loading')}>
          <p class="flex items-center gap-1.5 text-xs text-muted-foreground">
            <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('drafts.loading')}
          </p>
          {#each Array(4) as _, i (i)}
            <div class="panel flex flex-col gap-2 p-3 sm:p-4">
              <div class="flex items-center gap-3">
                <Skeleton className="size-9 shrink-0 rounded-full" />
                <div class="flex min-w-0 flex-1 flex-col gap-1.5">
                  <Skeleton className="h-4 w-1/2" />
                  <Skeleton className="h-3 w-1/3" />
                </div>
              </div>
              <Skeleton className="h-3 w-11/12" />
              <Skeleton className="h-3 w-2/3" />
            </div>
          {/each}
        </div>
      {:else if loadError && !loaded}
        <div class="panel flex flex-col items-start gap-3">
          <p class="flex items-start gap-2 text-sm text-destructive" role="alert">
            <CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
            <span>{t('drafts.loadError', { reason: loadError })}</span>
          </p>
          <Button variant="outline" size="sm" loading={loading} onclick={() => void load(true)}>{t('common.retry')}</Button>
        </div>
      {:else if drafts.length === 0}
        <div class="empty-state">
          <span class="empty-icon"><FileText class="size-5" aria-hidden="true" /></span>
          <p class="empty-title">{t('drafts.emptyTitle')}</p>
          <p class="empty-sub">{t('drafts.emptyBody')}</p>
          <Button variant="primary" size="sm" className="mt-3" onclick={composeNew}>
            <PencilLine class="size-3.5" aria-hidden="true" />
            {t('drafts.compose')}
          </Button>
        </div>
      {:else if visibleDrafts.length === 0}
        <div class="empty-state">
          <span class="empty-icon"><Search class="size-5" aria-hidden="true" /></span>
          <p class="empty-title">{t('drafts.noMatchTitle')}</p>
          <p class="empty-sub">{t('drafts.noMatchBody')}</p>
          {#if hasFilters}
            <Button variant="outline" size="sm" className="mt-3" onclick={clearFilters}>{t('drafts.clearFilters')}</Button>
          {/if}
        </div>
      {:else}
        <ul class="flex flex-col gap-2">
          {#each visibleDrafts as d (d.id)}
            {@const subject = subjectLabel(d)}
            {@const snippet = draftSnippet(d)}
            {@const attachments = attachmentCount(d)}
            <li class={cn('panel flex items-start gap-2 p-2.5 sm:gap-3 sm:p-4', selectMode && selectedIds.has(d.id) && 'border-foreground/35 bg-muted/40')}>
              {#if selectMode}
                <div class="flex shrink-0 items-center self-start pt-2">
                  <Checkbox
                    checked={selectedIds.has(d.id)}
                    disabled={batchBusy}
                    ariaLabel={t('drafts.selectDraft', { subject })}
                    onCheckedChange={(v) => toggleSelect(d.id, Boolean(v))}
                  />
                </div>
              {/if}
              <button
                type="button"
                class="flex min-w-0 flex-1 items-start gap-2.5 rounded-[var(--radius-sm)] text-left focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring disabled:cursor-default sm:gap-3"
                disabled={batchBusy}
                onclick={() => handleDraftClick(d)}
              >
                <span class="mt-0.5 inline-flex size-9 shrink-0 items-center justify-center rounded-full bg-muted text-muted-foreground" aria-hidden="true">
                  <FileText class="size-4" />
                </span>
                <span class="flex min-w-0 flex-1 flex-col">
                  <span class="flex flex-wrap items-center gap-1.5">
                    <span class="min-w-0 max-w-full truncate text-sm font-semibold">{subject}</span>
                    <Badge variant="outline">{d.mode === 'plain' ? t('compose.modePlain') : t('compose.modeRich')}</Badge>
                    {#if d.unsubscribeDraft}<Badge variant="outline">{t('drafts.unsubscribe')}</Badge>{/if}
                  </span>
                  <span class="mt-1 truncate text-xs text-muted-foreground" title={recipientFull(d)}>
                    {t('drafts.recipients', { recipients: recipientSummary(d) })}
                  </span>
                  {#if snippet}
                    <span class="mt-1.5 line-clamp-2 break-words text-sm leading-snug text-muted-foreground">{snippet}</span>
                  {/if}
                  <span class="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
                    <span class="min-w-0 max-w-[14rem] truncate" title={mailboxEmail(d)}>{mailboxName(d)}</span>
                    <span title={formatDate(d.updatedAt, dateFormat, timeZone)}>{t('drafts.updatedAt', { time: formatUpdated(d) })}</span>
                    {#if attachments > 0}
                      <span class="inline-flex items-center gap-1">
                        <Paperclip class="size-3.5" aria-hidden="true" />
                        {t('drafts.attachments', { count: attachments })}
                      </span>
                    {/if}
                  </span>
                </span>
              </button>
              {#if !selectMode}
                <div class="flex shrink-0 items-center">
                  <DropdownMenu items={rowItems(d)} triggerLabel={t('drafts.moreActions', { subject })} />
                </div>
              {/if}
            </li>
          {/each}
        </ul>
      {/if}
    </div>
  </ScrollArea>
</div>

<AlertDialog
  bind:open={deleteOpen}
  title={t('drafts.discardConfirmTitle')}
  description={deleteTarget ? t('drafts.discardConfirmBody', { subject: subjectLabel(deleteTarget) }) : t('drafts.discardConfirmTitle')}
  confirmLabel={t('drafts.discard')}
  destructive
  pending={deleteBusy}
  onConfirm={() => void confirmDiscard()}
  onCancel={() => { deleteTarget = null; }}
/>

<AlertDialog
  bind:open={batchSendOpen}
  title={t('drafts.batchSendTitle', { count: selectedDrafts.length })}
  description={t('drafts.batchSendBody', { count: selectedDrafts.length })}
  confirmLabel={t('drafts.batchSendConfirm', { count: selectedDrafts.length })}
  onConfirm={() => void confirmBatchSend()}
/>

<AlertDialog
  bind:open={batchDiscardOpen}
  title={t('drafts.batchDiscardTitle', { count: selectedDrafts.length })}
  description={t('drafts.batchDiscardBody', { count: selectedDrafts.length })}
  confirmLabel={t('drafts.batchDiscardConfirm', { count: selectedDrafts.length })}
  destructive
  onConfirm={() => void confirmBatchDiscard()}
/>

<Dialog
  bind:open={batchResultOpen}
  title={batchResultKind === 'send' ? t('drafts.batchSendResultTitle') : t('drafts.batchDiscardResultTitle')}
  size="md"
>
  <div class="flex flex-col gap-3">
    <Banner variant={batchResultIssues.length ? 'warning' : 'success'} role="status">
      <span>{batchResultSummary()}</span>
    </Banner>
    {#if batchResultIssues.length}
      <ul class="flex max-h-64 flex-col gap-1.5 overflow-y-auto">
        {#each batchResultIssues as issue (issue.id)}
          <li class="rounded-md border border-border bg-muted/30 px-2.5 py-2 text-xs">
            <p class="font-medium text-foreground">{issue.label}</p>
            <p class="mt-0.5 break-words text-muted-foreground"><span class="font-medium text-foreground">{issue.status}</span> · {issue.detail}</p>
          </li>
        {/each}
      </ul>
    {/if}
    <div class="flex justify-end">
      <Button variant="secondary" onclick={() => { batchResultOpen = false; }}>{t('common.close')}</Button>
    </div>
  </div>
</Dialog>
