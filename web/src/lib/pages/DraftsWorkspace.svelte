<script lang="ts">
  import { onMount } from 'svelte';
  import { api, ApiError, type Address, type Draft, type MailboxView } from '$lib/api';
  import { t, localizeError, currentLocale } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { resources } from '$lib/resources.svelte';
  import { router } from '$lib/router.svelte';
  import { clock } from '$lib/clock.svelte';
  import { cn, formatDate, formatMailboxLabel, formatMessageDate, uuid } from '$lib/utils';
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
  import PaneSplitter from '$lib/components/PaneSplitter.svelte';
  import {
    ArrowLeft, CheckCheck, CircleAlert, Copy, FileText, ListChecks, LoaderCircle, Menu,
    Paperclip, Pencil, RefreshCw, Search, Send, Trash2, X
  } from '@lucide/svelte';

  type BatchResultItem = { id: string; label: string; status: string; detail: string };
  type DraftQueryPatch = { draft?: string | null; q?: string | null; mailbox?: string | null };

  let {
    mailboxes,
    singlePane,
    dateFormat,
    relativeDates,
    timeZone,
    listWidth,
    maxListWidth,
    showmenu = false,
    onmenu,
    onresize,
    onreset
  }: {
    mailboxes: MailboxView[];
    singlePane: boolean;
    dateFormat: string;
    relativeDates: boolean;
    timeZone: string;
    listWidth: number;
    maxListWidth: number;
    showmenu?: boolean;
    onmenu?: () => void;
    onresize: (next: number) => void;
    onreset: () => void;
  } = $props();

  let drafts = $state<Draft[]>([]);
  let loading = $state(true);
  let loaded = $state(false);
  let loadError = $state('');
  let refreshing = $state(false);
  let listMode = $state<'summary' | 'full'>('summary');
  let fullSearchAttempt = $state('');
  let detail = $state<Draft | null>(null);
  let detailError = $state('');
  let detailToken = 0;
  let query = $state(router.route.query.get('draftQ') || '');
  let mailboxFilter = $state(router.route.query.get('draftMailbox') || '');
  let committedQuery = router.route.query.get('draftQ') || '';
  let committedMailbox = router.route.query.get('draftMailbox') || '';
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
  let pendingDraftsRefresh = false;
  let pendingResumeRefresh = false;
  let composing = false;
  let previewViewport = $state<HTMLDivElement | null>(null);

  const selectedDraftId = $derived(router.route.query.get('draft') || '');
  const mailboxById = $derived(new Map(mailboxes.map((m) => [m.id, m])));
  const mailboxOptions = $derived([
    { value: '', label: t('drafts.allMailboxes') },
    ...mailboxes.map((m) => ({ value: m.id, label: m.name || m.email || m.id }))
  ]);
  const needsFullList = $derived(Boolean(query.trim()) && listMode !== 'full' && loaded);
  const searchLoading = $derived(needsFullList && (loading || refreshing || fullSearchAttempt !== query.trim()));
  const searchFailed = $derived(needsFullList && !searchLoading && Boolean(loadError));
  const visibleDrafts = $derived.by(() => {
    const needle = query.trim().toLowerCase();
    // A failed full-text request cannot be replaced by filtering short previews.
    if (searchFailed) return [];
    return drafts
      .filter((d) => {
        if (mailboxFilter && d.mailboxId !== mailboxFilter) return false;
        if (!needle || searchLoading) return true;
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
        return haystack.includes(needle);
      })
      .sort((a, b) => {
        const diff = new Date(b.updatedAt).getTime() - new Date(a.updatedAt).getTime();
        return diff !== 0 ? diff : b.id.localeCompare(a.id);
      });
  });
  const selectedRow = $derived(drafts.find((d) => d.id === selectedDraftId) || null);
  const selectedFullDraft = $derived(listMode === 'full' ? selectedRow :
    detail && selectedRow && detail.id === selectedRow.id && detail.version === selectedRow.version ? detail : null);
  const selectedDraft = $derived(selectedFullDraft ?? selectedRow);
  const hasFilters = $derived(Boolean(query.trim() || mailboxFilter));
  const selectedDrafts = $derived(visibleDrafts.filter((d) => selectedIds.has(d.id)));
  const allVisibleSelected = $derived(visibleDrafts.length > 0 && selectedDrafts.length === visibleDrafts.length);
  const listBusy = $derived(loading || refreshing || searchLoading);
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

  // Keep the local search box in sync with browser history entries while
  // never fighting the input while the user is typing.
  $effect(() => {
    const urlQuery = router.route.query.get('draftQ') || '';
    const urlMailbox = router.route.query.get('draftMailbox') || '';
    if (urlQuery !== committedQuery) {
      committedQuery = urlQuery;
      query = urlQuery;
    }
    if (urlMailbox !== committedMailbox) {
      committedMailbox = urlMailbox;
      mailboxFilter = urlMailbox;
    }
  });

  // Drop a preview selection that is no longer part of the loaded or filtered list.
  $effect(() => {
    if (!loaded || loading || searchFailed || !selectedDraftId) return;
    if (!visibleDrafts.some((d) => d.id === selectedDraftId)) goToDrafts({ draft: null }, true);
  });

  $effect(() => {
    const id = selectedDraftId;
    if (id && previewViewport) previewViewport.scrollTop = 0;
  });

  // The summary list carries only a bounded preview. Load the full draft when
  // one row is selected so the preview pane always shows complete content.
  $effect(() => {
    const row = selectedRow;
    if (row && !selectedFullDraft && !searchLoading && !destroyed) void loadDraftDetail(row);
    return () => { detailToken += 1; };
  });

  // Local full-text filtering needs complete bodies. Load the full list
  // lazily on the first search term and keep using it while search is active.
  $effect(() => {
    const needle = query.trim();
    if (!needle) {
      if (fullSearchAttempt) {
        fullSearchAttempt = '';
        if (loaded && listMode === 'summary') loadError = '';
      }
      return;
    }
    if (!loaded || destroyed || batchBusy || busyId || deleteBusy || loading || refreshing || listMode === 'full') return;
    if (fullSearchAttempt === needle) return;
    void load(false);
  });

  onMount(() => {
    void load(true);
    const release = resources.subscribe((event) => {
      if (event.kind === 'reset') {
        pendingDraftsRefresh = false;
        pendingResumeRefresh = false;
        return;
      }
      if (event.kind === 'drafts' && event.op !== 'sent') {
        pendingDraftsRefresh = true;
        flushPendingRefresh();
        return;
      }
      if (event.kind === 'resume' && resumeRefreshDue()) {
        pendingResumeRefresh = true;
        flushPendingRefresh();
      }
    });
    return () => {
      destroyed = true;
      pendingDraftsRefresh = false;
      pendingResumeRefresh = false;
      loadSeq += 1;
      detailToken += 1;
      release();
    };
  });

  function resumeRefreshDue(): boolean {
    return loadedRevision !== resources.draftRevision || Date.now() - lastLoaded > 30_000;
  }

  // Deferred list refresh: events arriving while the view is hidden or busy
  // are recorded and flushed once the in-flight work settles.
  function flushPendingRefresh() {
    if (destroyed || (!pendingDraftsRefresh && !pendingResumeRefresh)) return;
    if (document.hidden || loading || refreshing || searchLoading || batchBusy || busyId || deleteBusy) return;
    if (pendingDraftsRefresh || (pendingResumeRefresh && resumeRefreshDue())) {
      pendingDraftsRefresh = false;
      pendingResumeRefresh = false;
      void load(false);
      return;
    }
    pendingResumeRefresh = false;
  }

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

  async function load(initial: boolean) {
    if (!initial && (loading || refreshing)) return;
    const summary = !query.trim();
    fullSearchAttempt = query.trim();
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
      const res = summary ? await api.drafts.list(undefined, true) : await api.drafts.list();
      if (token !== loadSeq || destroyed || epoch !== resources.epoch) return;
      if (!Array.isArray(res.drafts)) throw new Error('invalid draft list');
      const editable = res.drafts.map(normalizeDraft).filter((d) => !d.status || d.status === 'draft');
      loadedRevision = countRevision;
      lastLoaded = Date.now();
      drafts = editable;
      listMode = summary ? 'summary' : 'full';
      loaded = true;
      loadError = '';
      // Only a complete global editable list from the current session may
      // replace the shared draft badge count.
      if (countRevision === resources.draftRevision) resources.setDraftCount(editable.length);
    } catch (err) {
      if (token !== loadSeq || destroyed || epoch !== resources.epoch) return;
      if (initial || !loaded || needsFullList) loadError = localizeError(err);
      else app.toast({ title: t('drafts.loadError', { reason: localizeError(err) }), variant: 'destructive' });
    } finally {
      if (token === loadSeq && !destroyed) {
        loading = false;
        refreshing = false;
        flushPendingRefresh();
      }
    }
  }

  async function loadDraftDetail(row: Draft) {
    const token = ++detailToken;
    const epoch = resources.epoch;
    detailError = '';
    try {
      const res = await api.drafts.get(row.id);
      if (token !== detailToken || destroyed || epoch !== resources.epoch) return;
      if (selectedRow?.id !== row.id || selectedRow.version !== row.version || listMode === 'full') return;
      if (!res?.draft || res.draft.id !== row.id) throw new Error('invalid draft detail');
      if (res.draft.version < row.version || (res.draft.status && res.draft.status !== 'draft')) {
        detailError = t('compose.conflictTitle');
        return;
      }
      const latest = normalizeDraft(res.draft);
      detail = latest;
      if (latest.version > row.version) drafts = drafts.map((d) => d.id === row.id ? latest : d);
    } catch (err) {
      if (token === detailToken && !destroyed && epoch === resources.epoch) detailError = localizeError(err);
    }
  }

  function buildDraftsHref(patch: DraftQueryPatch = {}): string {
    const draft = 'draft' in patch ? patch.draft : selectedDraftId;
    const q = 'q' in patch ? patch.q : query;
    const mailbox = 'mailbox' in patch ? patch.mailbox : mailboxFilter;
    const qs = new URLSearchParams();
    if (draft) qs.set('draft', draft);
    if (q) qs.set('draftQ', q);
    if (mailbox) qs.set('draftMailbox', mailbox);
    const queryString = qs.toString();
    return queryString ? `/drafts?${queryString}` : '/drafts';
  }

  function goToDrafts(patch: DraftQueryPatch = {}, replace = true) {
    committedQuery = query;
    committedMailbox = mailboxFilter;
    router.navigate(buildDraftsHref(patch), { replace });
  }

  function commitQuery() {
    if (query === committedQuery) return;
    goToDrafts({}, true);
  }

  function handleSearchInput(value: string) {
    query = value;
    if (composing) return;
    commitQuery();
  }

  function clearFilters() {
    query = '';
    mailboxFilter = '';
    goToDrafts({ q: null, mailbox: null }, true);
  }

  function selectDraft(id: string) {
    if (id === selectedDraftId) return;
    goToDrafts({ draft: id }, false);
  }

  function clearSelection() {
    if (!selectedDraftId) return;
    goToDrafts({ draft: null }, true);
  }

  function composeNew() {
    const returnTo = buildDraftsHref({ draft: null });
    const qs = new URLSearchParams({ returnTo });
    if (mailboxFilter) qs.set('mailboxId', mailboxFilter);
    router.navigate(`/compose?${qs.toString()}`);
  }

  function openDraft(d: Draft) {
    const returnTo = buildDraftsHref({ draft: d.id });
    router.navigate(`/compose?id=${encodeURIComponent(d.id)}&returnTo=${encodeURIComponent(returnTo)}`);
  }

  function subjectLabel(d: Draft): string {
    return d.subject?.trim() || t('drafts.noSubject');
  }

  function draftSnippet(d: Draft): string {
    const rawText = (d.bodyText || '').trim();
    if (rawText) return rawText.replace(/\s+/g, ' ').trim();
    const rawHtml = (d.bodyHtml || '').trim();
    if (rawHtml) {
      try {
        const doc = new DOMParser().parseFromString(rawHtml, 'text/html');
        doc.querySelectorAll('script, style, noscript').forEach((el) => el.remove());
        return (doc.body.textContent || '').replace(/\s+/g, ' ').trim();
      } catch {
        return rawHtml.replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim();
      }
    }
    return (d.preview || '').trim();
  }

  function draftBody(d: Draft): string {
    const rawText = (d.bodyText || '').trim();
    if (rawText) return rawText;
    const rawHtml = (d.bodyHtml || '').trim();
    if (rawHtml) {
      try {
        const doc = new DOMParser().parseFromString(rawHtml, 'text/html');
        doc.querySelectorAll('script, style, noscript').forEach((el) => el.remove());
        doc.querySelectorAll('br').forEach((el) => el.replaceWith('\n'));
        doc.querySelectorAll('p, div, li, tr, h1, h2, h3, h4, h5, h6').forEach((el) => el.append('\n'));
        return (doc.body.textContent || '').replace(/[ \t]+\n/g, '\n').replace(/\n{3,}/g, '\n\n').trim();
      } catch {
        return rawHtml
          .replace(/<br\s*\/?>/gi, '\n')
          .replace(/<\/(?:p|div|li|tr|h[1-6])>/gi, '\n')
          .replace(/<[^>]+>/g, ' ')
          .replace(/\n{3,}/g, '\n\n')
          .trim();
      }
    }
    return (d.preview || '').trim();
  }

  function draftRecipients(d: Draft): Address[] {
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

  function addressText(a: Address): string {
    return a.name ? `${a.name} <${a.email}>` : a.email;
  }

  function addressListText(list: Address[] | undefined): string {
    return (list || []).map(addressText).join(', ');
  }

  function mailboxName(d: Draft): string {
    const mailbox = mailboxById.get(d.mailboxId);
    return mailbox?.name || mailbox?.email || d.mailboxId;
  }

  function mailboxEmail(d: Draft): string {
    return mailboxById.get(d.mailboxId)?.email || '';
  }

  function senderLine(d: Draft): string {
    const mailbox = mailboxById.get(d.mailboxId);
    const name = (d.fromName || mailbox?.name || '').trim();
    const email = (d.fromEmail || mailbox?.email || '').trim();
    return formatMailboxLabel(name, email) || d.mailboxId;
  }

  function formatUpdated(d: Draft): string {
    return formatMessageDate(d.updatedAt, relativeDates, dateFormat, timeZone, clock.now, currentLocale());
  }

  function attachmentCount(d: Draft): number {
    return (d.attachmentIds || []).length;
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
      flushPendingRefresh();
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
      if (selectedDraftId === target.id) goToDrafts({ draft: null }, true);
      app.toast({ title: t('drafts.discarded'), variant: 'success' });
    } catch (err) {
      deleteOpen = false;
      app.toast({ title: t('drafts.discardFailed', { reason: localizeError(err) }), variant: 'destructive' });
      void load(false);
    } finally {
      deleteBusy = false;
      flushPendingRefresh();
    }
  }

  function toggleSelectMode() {
    if (batchBusy || searchLoading) return;
    selectMode = !selectMode;
    if (!selectMode) selectedIds = new Set();
  }

  function exitSelectMode() {
    if (batchBusy) return;
    selectMode = false;
    selectedIds = new Set();
  }

  function toggleSelect(id: string, checked: boolean) {
    if (batchBusy || searchLoading) return;
    const next = new Set(selectedIds);
    if (checked) next.add(id);
    else next.delete(id);
    selectedIds = next;
  }

  function toggleAllVisible(checked: boolean) {
    if (batchBusy || searchLoading) return;
    selectedIds = checked ? new Set(visibleDrafts.map((d) => d.id)) : new Set();
  }

  function handleDraftClick(d: Draft) {
    if (batchBusy) return;
    if (selectMode) {
      if (searchLoading) return;
      toggleSelect(d.id, !selectedIds.has(d.id));
    }
    else selectDraft(d.id);
  }

  function askBatchSend() {
    if (batchBusy || searchLoading || selectedDrafts.length === 0) return;
    batchSendOpen = true;
  }

  function askBatchDiscard() {
    if (batchBusy || searchLoading || selectedDrafts.length === 0) return;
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
    if (batchBusy || searchLoading) return;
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
    const selectionRemoved = Boolean(selectedDraftId) && accepted.has(selectedDraftId);
    if (selectionRemoved) goToDrafts({ draft: null }, true);
    await load(true);
    if (destroyed) return;
    selectMode = false;
    batchBusy = false;
    flushPendingRefresh();
    batchOp = '';
    batchProgress = { done: 0, total: 0 };
    batchResultKind = 'send';
    batchResultOk = accepted.size;
    batchResultIssues = issues;
    batchResultOpen = true;
  }

  async function confirmBatchDiscard() {
    if (batchBusy || searchLoading) return;
    const targets = selectedDrafts.map((d) => ({ id: d.id, label: subjectLabel(d) }));
    batchDiscardOpen = false;
    if (!targets.length) return;
    batchBusy = true;
    batchOp = 'discard';
    batchProgress = { done: 0, total: targets.length };
    const issues: BatchResultItem[] = [];
    const discarded = new Set<string>();
    const outcomes: (BatchResultItem | null)[] = new Array(targets.length).fill(null);
    let next = 0;
    const worker = async () => {
      while (true) {
        if (destroyed) return;
        const index = next;
        next += 1;
        if (index >= targets.length) return;
        const target = targets[index];
        try {
          await api.drafts.remove(target.id);
          if (destroyed) return;
          discarded.add(target.id);
        } catch (err) {
          if (destroyed) return;
          outcomes[index] = {
            id: target.id,
            label: target.label,
            status: t('drafts.batchDiscardFailedLabel'),
            detail: batchDiscardFailureDetail(err)
          };
        }
        if (destroyed) return;
        batchProgress = { done: batchProgress.done + 1, total: targets.length };
      }
    };
    await Promise.all(Array.from({ length: Math.min(4, targets.length) }, () => worker()));
    if (destroyed) return;
    for (const issue of outcomes) if (issue) issues.push(issue);
    if (discarded.size) drafts = drafts.filter((d) => !discarded.has(d.id));
    selectedIds = new Set();
    const selectionRemoved = Boolean(selectedDraftId) && discarded.has(selectedDraftId);
    if (selectionRemoved) goToDrafts({ draft: null }, true);
    await load(true);
    if (destroyed) return;
    selectMode = false;
    batchBusy = false;
    flushPendingRefresh();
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
      { label: t('drafts.open'), icon: Pencil, onSelect: () => openDraft(d) },
      {
        label: t('drafts.duplicate'),
        icon: Copy,
        disabled: Boolean(busyId) || searchLoading,
        onSelect: () => void duplicateDraft(d)
      },
      {
        label: t('drafts.discard'),
        icon: Trash2,
        destructive: true,
        separatorBefore: true,
        disabled: Boolean(busyId) || searchLoading,
        onSelect: () => askDiscard(d)
      }
    ];
  }
</script>

<section class="list-pane drafts-list-pane" aria-label={t('drafts.title')}>
    <header class="pane-head list-head">
      {#if showmenu}
        <IconButton label={t('app.menu')} onclick={() => onmenu?.()}>
          <Menu class="size-4" aria-hidden="true" />
        </IconButton>
      {/if}
      <h1 class="pane-title">{t('drafts.title')}</h1>
      <span class="count-label">{t('drafts.count', { count: drafts.length })}</span>
      <span class="head-spacer"></span>
      <div class="select-toggle">
        <IconButton
          label={selectMode ? t('drafts.exitSelectMode') : t('drafts.selectMode')}
          active={selectMode}
          disabled={batchBusy || searchLoading || (!selectMode && visibleDrafts.length === 0)}
          onclick={toggleSelectMode}
        >
          <CheckCheck class="size-4" aria-hidden="true" />
        </IconButton>
        {#if selectedDrafts.length > 0}
          <span class="select-count" aria-hidden="true">{selectedDrafts.length}</span>
        {/if}
      </div>
      <IconButton
        label={refreshing || searchLoading ? t('sidebar.refreshing') : t('drafts.refresh')}
        disabled={listBusy || batchBusy}
        onclick={() => void load(false)}
      >
        {#if refreshing || searchLoading}
          <LoaderCircle class="size-4 animate-spin" aria-hidden="true" />
        {:else}
          <RefreshCw class="size-4" aria-hidden="true" />
        {/if}
      </IconButton>
      <IconButton label={t('drafts.compose')} disabled={batchBusy || searchLoading} onclick={composeNew}>
        <Pencil class="size-4" aria-hidden="true" />
      </IconButton>
    </header>

    <div class="list-tools drafts-tools">
      <div class="search-box">
        <Search aria-hidden="true" />
        <input
          type="search"
          value={query}
          placeholder={t('drafts.searchPlaceholder')}
          aria-label={t('drafts.searchLabel')}
          disabled={batchBusy}
          oninput={(event) => handleSearchInput(event.currentTarget.value)}
          oncompositionstart={() => { composing = true; }}
          oncompositionend={() => { composing = false; commitQuery(); }}
          onchange={commitQuery}
          onblur={commitQuery}
          onkeydown={(event) => {
            if (event.key === 'Enter') {
              commitQuery();
              event.currentTarget.blur();
            }
          }}
        />
      </div>
      <Select
        className="drafts-mailbox-select"
        value={mailboxFilter}
        options={mailboxOptions}
        disabled={batchBusy}
        ariaLabel={t('drafts.mailboxFilter')}
        onValueChange={(value) => {
          mailboxFilter = value;
          goToDrafts({}, false);
        }}
      />
    </div>

    {#if selectMode}
      <div
        class="batch-bar drafts-batch-bar"
        role="toolbar"
        aria-label={t('drafts.selectedCount', { count: selectedDrafts.length })}
      >
        {#if batchBusy}
          <div class="batch-progress" role="status">
            <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
            {batchProgressText}
          </div>
        {:else}
          <div class="batch-actions">
            <IconButton
              label={t('drafts.selectAllVisible')}
              size="sm"
              active={allVisibleSelected}
              disabled={visibleDrafts.length === 0 || searchLoading}
              onclick={() => toggleAllVisible(!allVisibleSelected)}
            >
              <ListChecks class="size-3.5" aria-hidden="true" />
            </IconButton>
            <IconButton
              label={t('drafts.batchSend')}
              size="sm"
              disabled={selectedDrafts.length === 0 || searchLoading}
              onclick={askBatchSend}
            >
              <Send class="size-3.5" aria-hidden="true" />
            </IconButton>
            <IconButton
              label={t('drafts.batchDiscard')}
              size="sm"
              disabled={selectedDrafts.length === 0 || searchLoading}
              onclick={askBatchDiscard}
            >
              <Trash2 class="size-3.5" aria-hidden="true" />
            </IconButton>
            <IconButton label={t('drafts.exitSelectMode')} size="sm" onclick={exitSelectMode}>
              <X class="size-3.5" aria-hidden="true" />
            </IconButton>
          </div>
        {/if}
      </div>
    {/if}

    {#if loadError && drafts.length > 0 && !needsFullList}
      <Banner variant="destructive" className="mx-3 mb-2">
        {#snippet actions()}
          <Button variant="outline" size="sm" onclick={() => void load(true)}>{t('common.retry')}</Button>
        {/snippet}
        <span>{t('drafts.loadError', { reason: loadError })}</span>
      </Banner>
    {/if}

    <ScrollArea className="min-h-0 flex-1" viewportClass="scroll-area">
      <div class="drafts-list-body">
        {#if loading && drafts.length === 0}
          <div class="flex flex-col gap-2" role="status" aria-label={t('drafts.loading')}>
            <p class="flex items-center gap-1.5 text-xs text-muted-foreground">
              <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('drafts.loading')}
            </p>
            {#each Array(4) as _, i (i)}
              <div class="panel flex flex-col gap-2 p-3">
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
        {:else if loadError && (!loaded || searchFailed)}
          <div class="panel flex flex-col items-start gap-3">
            <p class="flex items-start gap-2 text-sm text-destructive" role="alert">
              <CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
              <span>{t('drafts.loadError', { reason: loadError })}</span>
            </p>
            <Button variant="outline" size="sm" loading={loading} onclick={() => void load(true)}>
              {t('common.retry')}
            </Button>
          </div>
        {:else if drafts.length === 0}
          <div class="empty-state">
            <span class="empty-icon"><FileText class="size-5" aria-hidden="true" /></span>
            <p class="empty-title">{t('drafts.emptyTitle')}</p>
            <p class="empty-sub">{t('drafts.emptyBody')}</p>
            <Button variant="primary" size="sm" className="mt-3" onclick={composeNew}>
              <Pencil class="size-3.5" aria-hidden="true" />
              {t('drafts.compose')}
            </Button>
          </div>
        {:else if visibleDrafts.length === 0}
          <div class="empty-state">
            <span class="empty-icon"><Search class="size-5" aria-hidden="true" /></span>
            <p class="empty-title">{t('drafts.noMatchTitle')}</p>
            <p class="empty-sub">{t('drafts.noMatchBody')}</p>
            {#if hasFilters}
              <Button variant="outline" size="sm" className="mt-3" onclick={clearFilters}>
                {t('drafts.clearFilters')}
              </Button>
            {/if}
          </div>
        {:else}
          <ul class="drafts-list">
            {#each visibleDrafts as d (d.id)}
              {@const subject = subjectLabel(d)}
              {@const snippet = draftSnippet(d)}
              {@const attachments = attachmentCount(d)}
              {@const active = selectMode ? selectedIds.has(d.id) : selectedDraftId === d.id}
              <li class={cn('draft-card', active && 'selected')}>
                {#if selectMode}
                  <div class="draft-card-check">
                    <Checkbox
                      checked={selectedIds.has(d.id)}
                      disabled={batchBusy || searchLoading}
                      ariaLabel={t('drafts.selectDraft', { subject })}
                      onCheckedChange={(value) => toggleSelect(d.id, Boolean(value))}
                    />
                  </div>
                {/if}
                <button
                  type="button"
                  class="draft-card-main"
                  disabled={batchBusy}
                  aria-pressed={selectMode ? selectedIds.has(d.id) : selectedDraftId === d.id}
                  onclick={() => handleDraftClick(d)}
                >
                  <span class="draft-card-icon" aria-hidden="true">
                    <FileText class="size-4" />
                  </span>
                  <span class="min-w-0 flex-1">
                    <span class="flex flex-wrap items-center gap-1.5">
                      <span class="min-w-0 max-w-full truncate text-sm font-semibold">{subject}</span>
                      <Badge variant="outline">{d.mode === 'plain' ? t('compose.modePlain') : t('compose.modeRich')}</Badge>
                      {#if d.unsubscribeDraft}<Badge variant="outline">{t('drafts.unsubscribe')}</Badge>{/if}
                    </span>
                    <span class="mt-1 block truncate text-xs text-muted-foreground" title={addressListText(draftRecipients(d))}>
                      {t('drafts.recipients', { recipients: recipientSummary(d) })}
                    </span>
                    {#if snippet}
                      <span class="mt-1.5 line-clamp-2 break-words text-sm leading-snug text-muted-foreground">{snippet}</span>
                    {/if}
                    <span class="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
                      <span class="min-w-0 max-w-[12rem] truncate" title={mailboxEmail(d)}>{mailboxName(d)}</span>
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
</section>

{#if !singlePane}
  <PaneSplitter
    value={listWidth}
    min={300}
    max={maxListWidth}
    label={t('layout.resizeList')}
    onsize={onresize}
    onreset={onreset}
  />
{/if}

<section class="reader-pane drafts-preview-pane" data-drafts-preview aria-label={t('drafts.previewTitle')}>
  <header class="pane-head list-head">
    {#if singlePane && selectedDraft}
      <IconButton label={t('drafts.backToList')} disabled={batchBusy} onclick={clearSelection}>
        <ArrowLeft class="size-4" aria-hidden="true" />
      </IconButton>
    {/if}
    <h2 class="pane-title">{t('drafts.previewTitle')}</h2>
    <span class="head-spacer"></span>
    {#if selectedDraft}
      <Button
        variant="primary"
        size="sm"
        disabled={batchBusy || searchLoading || busyId === selectedDraft.id || deleteBusy}
        onclick={() => openDraft(selectedDraft)}
      >
        <Pencil class="size-3.5" aria-hidden="true" />
        {t('drafts.edit')}
      </Button>
      <IconButton
        label={t('drafts.duplicate')}
        disabled={batchBusy || searchLoading || Boolean(busyId)}
        onclick={() => void duplicateDraft(selectedDraft)}
      >
        <Copy class="size-4" aria-hidden="true" />
      </IconButton>
      <IconButton
        label={t('drafts.discard')}
        disabled={batchBusy || searchLoading || deleteBusy}
        onclick={() => askDiscard(selectedDraft)}
      >
        <Trash2 class="size-4" aria-hidden="true" />
      </IconButton>
    {/if}
  </header>

  {#if selectedDraft}
    {@const bodyText = draftBody(selectedDraft)}
    <ScrollArea className="min-h-0 flex-1" viewportClass="scroll-area" bind:viewport={previewViewport}>
      <article class="drafts-preview-article">
        <div class="flex flex-wrap items-center gap-1.5">
          <Badge variant="outline">{selectedDraft.mode === 'plain' ? t('compose.modePlain') : t('compose.modeRich')}</Badge>
          {#if selectedDraft.unsubscribeDraft}<Badge variant="outline">{t('drafts.unsubscribe')}</Badge>{/if}
        </div>
        <h2 class="mt-2 break-words text-lg font-semibold leading-snug tracking-tight">
          {subjectLabel(selectedDraft)}
        </h2>
        <dl class="drafts-preview-fields">
          <div>
            <dt>{t('drafts.fromLabel')}</dt>
            <dd>{senderLine(selectedDraft)}</dd>
          </div>
          <div>
            <dt>{t('compose.to')}</dt>
            <dd>{addressListText(selectedDraft.to) || t('drafts.noRecipients')}</dd>
          </div>
          {#if (selectedDraft.cc || []).length}
            <div>
              <dt>{t('compose.cc')}</dt>
              <dd>{addressListText(selectedDraft.cc)}</dd>
            </div>
          {/if}
          {#if (selectedDraft.bcc || []).length}
            <div>
              <dt>{t('compose.bcc')}</dt>
              <dd>{addressListText(selectedDraft.bcc)}</dd>
            </div>
          {/if}
          <div>
            <dt>{t('drafts.updatedLabel')}</dt>
            <dd>
              <time datetime={selectedDraft.updatedAt} title={formatDate(selectedDraft.updatedAt, dateFormat, timeZone)}>
                {formatUpdated(selectedDraft)}
              </time>
            </dd>
          </div>
          <div>
            <dt>{t('drafts.attachmentsLabel')}</dt>
            <dd class="inline-flex items-center gap-1.5">
              <Paperclip class="size-3.5" aria-hidden="true" />
              {t('drafts.attachments', { count: attachmentCount(selectedDraft) })}
            </dd>
          </div>
        </dl>
        <div class="mt-6 border-t border-border pt-4">
          <h3 class="text-xs font-medium uppercase tracking-wide text-muted-foreground">{t('drafts.bodyLabel')}</h3>
          {#if !selectedFullDraft && detailError}
            <Banner variant="destructive">
              {#snippet actions()}
                <Button variant="outline" size="sm" onclick={() => void loadDraftDetail(selectedDraft)}>{t('common.retry')}</Button>
              {/snippet}
              <span>{t('drafts.loadError', { reason: detailError })}</span>
            </Banner>
          {:else if !selectedFullDraft}
            <p role="status" class="mt-2 text-sm text-muted-foreground">{t('drafts.loading')}</p>
          {/if}
          {#if bodyText}
            <div class="draft-preview-body mt-2">{bodyText}</div>
          {:else if selectedFullDraft}
            <p class="mt-2 text-sm text-muted-foreground">{t('drafts.noBody')}</p>
          {/if}
        </div>
      </article>
    </ScrollArea>
  {:else if loading && !loaded && selectedDraftId}
    <div class="flex flex-1 items-center justify-center gap-2 text-xs text-muted-foreground" role="status">
      <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
      {t('drafts.loading')}
    </div>
  {:else}
    <div class="empty-state flex-1">
      <span class="empty-icon"><FileText class="size-5" aria-hidden="true" /></span>
      <p class="empty-title">{t('drafts.previewEmptyTitle')}</p>
      <p class="empty-sub">{t('drafts.previewEmptyBody')}</p>
    </div>
  {/if}
</section>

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
            <p class="mt-0.5 break-words text-muted-foreground">
              <span class="font-medium text-foreground">{issue.status}</span> · {issue.detail}
            </p>
          </li>
        {/each}
      </ul>
    {/if}
    <div class="flex justify-end">
      <Button variant="secondary" onclick={() => { batchResultOpen = false; }}>{t('common.close')}</Button>
    </div>
  </div>
</Dialog>
