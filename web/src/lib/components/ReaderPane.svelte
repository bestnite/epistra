<script lang="ts">
  import { onDestroy, tick, untrack } from 'svelte';
  import DOMPurify from 'dompurify';
  import {
    api, ApiError,
    type Folder, type MessageDetail, type ProviderSearchGroup, type UnsubscribeAttempt,
    type UnsubscribeOption, type RulePreview, type Rule, type ReceiptResult, type MessageViewer, type RemoteImage,
    type ReaderSettings as Effective
  } from '$lib/api';
  import {
    DEFAULT_READER_SETTINGS,
    readDetail,
    getCachedDetail,
    putCachedDetail,
    invalidateCachedMessage,
    readerCacheGeneration,
    isReaderCacheGenerationValid,
    fetchReaderSettings,
    readerSettingsFromDetail,
    isCacheableDetail
  } from '$lib/reader-cache';
  import { resources, type ResourceEvent } from '$lib/resources.svelte';
  import { mutationErrorReason, mutationQueue, type MutationFailure } from '$lib/mutations.svelte';
  import { t, localizeError, hasKey, currentLocale, enumLabel } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { senderSearchHref } from '$lib/mail-search';
  import { cn, copyText, downloadBlob, extractDomain, safeOpenExternal, isHttpUrl, formatBytes, formatDate, formatMessageDate, formatSenderLine } from '$lib/utils';
  import { clock } from '$lib/clock.svelte';
  import { summaryStore } from '$lib/summary.svelte';
  import { putComposePreload } from '$lib/compose-preload';
  import SummaryCard from '$lib/components/SummaryCard.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import DropdownMenu, { type MenuItem } from '$lib/components/ui/DropdownMenu.svelte';
  import Tabs from '$lib/components/ui/Tabs.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import ScrollArea from '$lib/components/ui/ScrollArea.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import FormField from '$lib/components/FormField.svelte';
  import {
    ArrowLeft, Reply, ReplyAll, Forward, MailOpen, Mail, Star, Archive, FolderInput,
    Trash2, MoreHorizontal, ImageOff, ShieldAlert, ShieldCheck, ShieldX, ExternalLink, Copy, Download,
    Search, BellOff, Tag, Code2, FileText, LoaderCircle, CircleAlert, CheckCircle2, Info,
    Paperclip, X, Link2, Eye, ChevronDown, Receipt, History, Undo2, Sparkles
  } from '@lucide/svelte';

  let {
    messageId,
    showBack = false,
    onback,
    onchanged,
    onoptimistic,
    onclose,
    searchScopeMailboxId
  }: {
    messageId: string | null;
    showBack?: boolean;
    onback?: () => void;
    onchanged?: (ev: { id: string; op: string; folderId?: string }) => void;
    onoptimistic?: (id: string, op: string) => { commit(): void; rollback(): void } | null;
    onclose?: () => void;
    searchScopeMailboxId?: string;
  } = $props();

  type Mode = 'html' | 'simplified' | 'text';

  const defaultEffective: Effective = { ...DEFAULT_READER_SETTINGS };

  const propsUid = $props.id();
  const remoteNoticeRegionId = `${propsUid}-remote-notice`;

  let detail = $state<MessageDetail | null>(null);
  let loading = $state(false);
  let loadError = $state('');
  let eff = $state<Effective>({ ...defaultEffective });
  let contentMode = $state<Mode>('html');
  let actionBusy = $state('');
  let draftBusy = $state('');
  // Manual "mark unread" suppresses the automatic mark-read for the rest of
  // this open session; an enqueue or provider failure blocks retry loops.
  let autoReadSuppressedId: string | null = null;
  let autoReadBlockedId: string | null = null;
  let remoteNoticeOpen = $state(false);
  let seq = 0;
  let activeId: string | null = null;
  let markTimer: ReturnType<typeof setTimeout> | null = null;
  const autoReadInFlight = new Map<string, Promise<void>>();

  // Frame state
  let frame = $state<HTMLIFrameElement | null>(null);
  let contentViewport = $state<HTMLDivElement | null>(null);
  let frameHeight = $state(240);
  let frameBlobUrls: string[] = [];
  let bodyObserver: ResizeObserver | null = null;
  let resizeFrameHandle: number | null = null;
  let frameImageGen = 0;
  let frameImageAbort: AbortController | null = null;
  const IMAGE_FETCH_CONCURRENCY = 6;
  let hoveredLink = $state<import('$lib/api').ViewerLink | null>(null);
  let hoverTimer: ReturnType<typeof setTimeout> | null = null;

  // Dialogs
  let headersOpen = $state(false);
  let linkDialog = $state<{ open: boolean; link: import('$lib/api').ViewerLink | null; reasons: string[] }>({ open: false, link: null, reasons: [] });
  let trashConfirm = $state(false);
  let moveOpen = $state(false);
  let moveFolders = $state<Folder[]>([]);
  let moveLoading = $state(false);
  let moveError = $state('');
  let moveBusy = $state('');

  // Remote rule dialog
  let ruleDlg = $state({
    open: false,
    decision: 'allow' as 'allow' | 'block',
    type: 'resource_origin' as 'resource_origin' | 'sender' | 'sender_domain',
    value: '',
    scope: 'mailbox' as 'global' | 'mailbox',
    confirmBroad: false,
    busy: false,
    error: ''
  });

  // Unsubscribe dialog
  let unsubOpen = $state(false);
  let unsubOptions = $state<UnsubscribeOption[]>([]);
  let unsubAttempts = $state<UnsubscribeAttempt[]>([]);
  let unsubAttemptsLoading = $state(false);
  let unsubPrepared = $state<
    | { kind: 'confirm'; actionId: string; targetHost: string; listId?: string; expiresAt?: string }
    | { kind: 'open'; url: string; host: string }
    | null
  >(null);
  let unsubBusy = $state('');
  let unsubConfirming = $state(false);
  let unsubError = $state('');
  let junkBusy = $state(false);

  // Related dialog
  let relatedOpen = $state(false);
  let relatedMode = $state<'sender' | 'list'>('sender');
  let relatedWiden = $state(false);
  let relatedLoading = $state(false);
  let relatedError = $state('');
  let relatedGroups = $state<ProviderSearchGroup[]>([]);
  let relatedSelected = $state<Record<string, boolean>>({});
  let relatedArchiving = $state(false);
  let relatedResult = $state<{ ok: number; failed: { id: string; label: string; reason: string }[] } | null>(null);

  // Mute dialog
  let muteOpen = $state(false);
  let muteLoading = $state(false);
  let muteError = $state('');
  let mutePreview = $state<RulePreview | null>(null);
  let muteRuleCount = $state(0);
  let muteSaving = $state(false);
  let muteSavedRule = $state<Rule | null>(null);
  let muteUndoing = $state(false);

  // Receipt dialog
  let receiptOpen = $state(false);
  let receiptBusy = $state(false);
  let receiptError = $state('');
  let receiptResult = $state<ReceiptResult | null>(null);

  // ---------------- Derived helpers ----------------
  const junkBlocked = $derived(Boolean(detail && (detail.message.junk || detail.message.phishing || detail.viewer.remoteContentDisabledReason)));
  const caps = $derived(detail?.viewer.capabilities ?? {
    provider: '', labels: false, move: false, archive: false, trash: false, junk: false, flags: false,
    search: false, bodySearch: false, oneClickUnsubscribe: false, readReceipts: false, rawDownload: false, maxSendBytes: 0
  });
  const fromAddress = $derived(detail?.message.fromAddress || '');
  const fromDomain = $derived(extractDomain(fromAddress));
  const listId = $derived(detail?.viewer.shortcuts.unsubscribe.listId || detail?.message.listId || '');
  const messageIdHeader = $derived.by(() => {
    if (!detail) return '';
    const h = detail.viewer.headers.find((x) => x.name.toLowerCase() === 'message-id');
    return h?.value || '';
  });
  const canDownloadEml = $derived(Boolean(detail && (detail.viewer.canDownloadEml ?? caps.rawDownload)));
  const dataUrl = $derived(detail?.viewer.shortcuts.unsubscribe);
  const unsubVisible = $derived(Boolean(
    detail && eff.showUnsub && !junkBlocked && dataUrl?.visible && (dataUrl.options?.length ?? 0) > 0
  ));
  const codeAvailable = $derived(Boolean(
    detail && eff.showCode && eff.codeDetect && detail.viewer.shortcuts.copyCode.available && detail.viewer.shortcuts.copyCode.code
  ));
  const receipt = $derived(detail?.viewer.shortcuts.receipt);
  const receiptButtonVisible = $derived(Boolean(
    receipt && receipt.requested && eff.receiptPolicy === 'ask' && !junkBlocked && !receipt.alreadySent && caps.readReceipts
  ));
  const summaryEntry = $derived(detail ? summaryStore.entries[detail.message.id] : undefined);
  const summaryActionVisible = $derived(Boolean(
    detail && eff.showSummaryAction && summaryEntry?.state !== 'ready'
  ));
  const summaryBusy = $derived(Boolean(summaryEntry && (summaryEntry.state === 'running' || summaryEntry.starting)));
  const senderActionsVisible = $derived(Boolean(detail && eff.showSender && !junkBlocked));
  const replyToDiffers = $derived(Boolean(
    detail && detail.message.replyTo && detail.message.replyTo.toLowerCase() !== detail.message.fromAddress.toLowerCase()
  ));
  const displayDate = $derived(detail ? formatMessageDate(detail.message.receivedAt, eff.relativeDates, eff.dateFormat, eff.timeZone, clock.now, currentLocale()) : '');
  const displayDateTitle = $derived(detail ? formatDate(detail.message.receivedAt, eff.dateFormat, eff.timeZone) : '');
  const displayFrom = $derived.by(() => {
    if (!detail) return '';
    return formatSenderLine(detail.message.fromName, detail.message.fromAddress);
  });
  const mailboxLabel = $derived.by(() => {
    if (!detail) return '';
    const m = detail.message;
    return m.mailboxName || m.mailboxEmail || '';
  });
  const searchScopeId = $derived(searchScopeMailboxId === undefined ? (detail?.message.mailboxId || '') : searchScopeMailboxId);
  const senderSearchUrl = $derived(fromAddress ? senderSearchHref(fromAddress, { mailboxId: searchScopeId || undefined }) : null);
  const recipientLine = $derived.by(() => {
    if (!detail) return '—';
    const formatAddress = (a: { name?: string; email: string }) => {
      const name = a.name?.trim();
      if (name && name.toLowerCase() !== a.email.trim().toLowerCase()) return `${name} <${a.email}>`;
      return a.email;
    };
    const to = detail.message.to || [];
    const cc = detail.message.cc || [];
    const toText = to.map(formatAddress).join(', ');
    const ccText = cc.map(formatAddress).join(', ');
    const mailboxEmail = (detail.message.mailboxEmail || '').trim();
    const recipientEmails = [...to, ...cc].map((a) => (a.email || '').trim().toLowerCase());
    const showVia = Boolean(mailboxEmail) && !recipientEmails.includes(mailboxEmail.toLowerCase());
    const parts: string[] = [];
    if (toText) parts.push(`${t('reader.to')}: ${toText}`);
    if (ccText) parts.push(`${t('reader.cc')}: ${ccText}`);
    if (showVia) parts.push(t('reader.receivedVia', { address: mailboxEmail }));
    return parts.length ? parts.join(' · ') : '—';
  });
  const modeItems = $derived.by(() => {
    const modes = detail?.viewer.modes?.length ? detail.viewer.modes : ['html', 'simplified', 'text'];
    const names: Record<string, string> = { html: t('reader.modeHtml'), simplified: t('reader.modeSimplified'), text: t('reader.modeText') };
    const seen = new Set<string>();
    const out: { value: string; label: string }[] = [];
    for (const raw of modes) {
      const m = normalizeMode(raw);
      if (seen.has(m)) continue;
      seen.add(m);
      out.push({ value: m, label: names[m] || m });
    }
    return out;
  });

  const remoteBlockedSites = $derived(detail?.viewer.remote.sites ?? []);
  const remoteHasBlocked = $derived(Boolean(detail?.viewer.remote.blocked && (remoteBlockedSites.length > 0 || detail.viewer.remote.images.some((i) => i.blocked))));
  const eligibleSites = $derived(remoteBlockedSites.filter((s) => s.eligible && !s.oneTimeGranted));

  const relatedMessages = $derived.by(() => {
    const seen = new Set<string>();
    const out: { msg: import('$lib/api').MessageRow; unsupported: string[]; partial: boolean }[] = [];
    for (const g of relatedGroups) {
      if (g.status !== 'ok') continue;
      for (const m of g.messages) {
        if (m.id === detail?.message.id || seen.has(m.id)) continue;
        seen.add(m.id);
        out.push({ msg: m, unsupported: g.unsupported || [], partial: Boolean(g.partial) });
      }
    }
    return out;
  });
  const selectedRelatedCount = $derived(relatedMessages.filter((m) => relatedSelected[m.msg.id]).length);

  function normalizeMode(raw: string | undefined): Mode {
    if (raw === 'simplified') return 'simplified';
    if (raw === 'text' || raw === 'plain') return 'text';
    return 'html';
  }

  function normalizeViewer(v: MessageViewer): MessageViewer {
    const rawModes = v.modes?.length ? v.modes : ['html', 'simplified', 'text'];
    const modes: string[] = [];
    for (const m of rawModes) {
      const n = normalizeMode(m);
      if (!modes.includes(n)) modes.push(n);
    }
    return {
      ...v,
      selectedMode: normalizeMode(v.selectedMode),
      modes,
      html: v.html || '',
      simplifiedHtml: v.simplifiedHtml || '',
      plainText: v.plainText || '',
      remote: {
        blocked: Boolean(v.remote?.blocked),
        defaultPolicy: v.remote?.defaultPolicy || 'block',
        sites: v.remote?.sites || [],
        images: v.remote?.images || [],
        eligibility: v.remote?.eligibility,
        authEvidence: v.remote?.authEvidence
      },
      links: v.links || [],
      attachments: v.attachments || [],
      headers: v.headers || [],
      shortcuts: {
        unsubscribe: {
          visible: Boolean(v.shortcuts?.unsubscribe?.visible),
          options: v.shortcuts?.unsubscribe?.options || [],
          blockedReason: v.shortcuts?.unsubscribe?.blockedReason,
          listId: v.shortcuts?.unsubscribe?.listId,
          sender: v.shortcuts?.unsubscribe?.sender,
          warning: v.shortcuts?.unsubscribe?.warning,
          oneClickReason: v.shortcuts?.unsubscribe?.oneClickReason,
          bodyHintLinkIds: v.shortcuts?.unsubscribe?.bodyHintLinkIds,
          bodyHint: v.shortcuts?.unsubscribe?.bodyHint || Boolean(v.shortcuts?.unsubscribe?.bodyHintLinkIds?.length)
        },
        copyCode: {
          available: Boolean(v.shortcuts?.copyCode?.available),
          code: v.shortcuts?.copyCode?.code,
          source: v.shortcuts?.copyCode?.source
        },
        receipt: {
          requested: Boolean(v.shortcuts?.receipt?.requested),
          target: v.shortcuts?.receipt?.target,
          policy: v.shortcuts?.receipt?.policy || 'never',
          alreadySent: Boolean(v.shortcuts?.receipt?.alreadySent),
          suppressedReason: v.shortcuts?.receipt?.suppressedReason,
          canSend: Boolean(v.shortcuts?.receipt?.canSend)
        }
      },
      capabilities: {
        provider: v.capabilities?.provider || 'imap',
        labels: Boolean(v.capabilities?.labels),
        move: Boolean(v.capabilities?.move),
        archive: Boolean(v.capabilities?.archive),
        trash: Boolean(v.capabilities?.trash),
        junk: Boolean(v.capabilities?.junk),
        flags: Boolean(v.capabilities?.flags),
        search: Boolean(v.capabilities?.search),
        bodySearch: Boolean(v.capabilities?.bodySearch),
        oneClickUnsubscribe: Boolean(v.capabilities?.oneClickUnsubscribe),
        oneClickReason: v.capabilities?.oneClickReason,
        readReceipts: Boolean(v.capabilities?.readReceipts),
        rawDownload: Boolean(v.capabilities?.rawDownload),
        maxSendBytes: v.capabilities?.maxSendBytes || 0
      }
    };
  }

  function normalizeDetail(d: MessageDetail): MessageDetail {
    return {
      ...d,
      message: {
        ...d.message,
        folderIds: d.message.folderIds || [],
        mailboxName: d.message.mailboxName || '',
        mailboxEmail: d.message.mailboxEmail || ''
      },
      viewer: normalizeViewer(d.viewer)
    };
  }

  function clearMarkTimer() {
    if (markTimer) {
      clearTimeout(markTimer);
      markTimer = null;
    }
  }

  // ---------------- Reader cache and temporary grants ----------------
  interface GrantState {
    epoch: number;
    pending: number;
    maybe: boolean;
    revokeRequested: boolean;
    revoking: Promise<void> | null;
  }

  const grantStates = new Map<string, GrantState>();
  let destroyed = false;
  const CALIBRATE_DELAY_MS = 800;
  const CALIBRATE_RETRY_BASE_MS = 250;
  const CALIBRATE_MAX_RETRIES = 4;
  let calibrateTimer: ReturnType<typeof setTimeout> | null = null;
  let calibrateRetries = 0;
  let calibrateDeferred = false;
  let activeRefresh: Promise<void> | null = null;
  let activeRefreshId: string | null = null;
  let activeRefreshMarker: symbol | null = null;
  let activeRefreshAgain = false;
  let activeRefreshShowError = false;
  let refreshDeferred = false;
  let refreshDeferredShowError = false;
  let reloadWhenVisible = false;

  function isActiveMessage(id: string): boolean {
    return !destroyed && activeId === id;
  }

  function getGrantState(id: string): GrantState {
    let state = grantStates.get(id);
    if (!state) {
      state = { epoch: resources.epoch, pending: 0, maybe: false, revokeRequested: false, revoking: null };
      grantStates.set(id, state);
    }
    return state;
  }

  function noteTemporaryGrantFromDetail(d: MessageDetail | null): void {
    if (!d) return;
    const remote = d.viewer.remote;
    const granted = d.temporaryGrant === true
      || remote.sites.some((site) => site.oneTimeGranted)
      || remote.images.some((image) => (image.reason || '').toLowerCase().includes('one_time'));
    if (granted) getGrantState(d.message.id).maybe = true;
  }

  function hasRemoteGrantActivity(id: string): boolean {
    const state = grantStates.get(id);
    return Boolean(state && (state.pending > 0 || state.maybe));
  }

  function beginGrantAttempt(id: string): void {
    const state = getGrantState(id);
    state.pending += 1;
    state.maybe = true;
    state.revokeRequested = false;
    invalidateCachedMessage(id);
  }

  function endGrantAttempt(id: string): void {
    const state = grantStates.get(id);
    if (!state) return;
    state.pending = Math.max(0, state.pending - 1);
    if (state.pending === 0 && state.revokeRequested) void runRevoke(id, state);
    rearmDeferredDetailWork();
  }

  function runRevoke(id: string, state: GrantState): Promise<void> {
    if (state.revoking) return state.revoking;
    state.revokeRequested = false;
    const task = (async () => {
      for (let attempt = 0; attempt < 3; attempt += 1) {
        if (state.epoch !== resources.epoch) return;
        try {
          await api.messages.remoteRevoke(id);
          if (state.epoch !== resources.epoch) return;
          state.maybe = false;
          state.revokeRequested = false;
          invalidateCachedMessage(id);
          rearmDeferredDetailWork();
          if (isActiveMessage(id) && detail?.message.id === id) {
            // The active view may still show the granted viewer; reload it
            // after the revoke promise settles.
            setTimeout(() => {
              if (isActiveMessage(id) && detail?.message.id === id) void refreshActiveDetail(false);
            }, 0);
          }
          return;
        } catch {
          if (attempt < 2) await new Promise((resolve) => setTimeout(resolve, 350 * (attempt + 1)));
        }
      }
    })().finally(() => {
      state.revoking = null;
    });
    state.revoking = task;
    return task;
  }

  function requestRevoke(id: string | null): void {
    if (!id) return;
    const state = grantStates.get(id);
    if (!state || (!state.maybe && state.pending === 0)) return;
    state.revokeRequested = true;
    if (state.pending > 0) return;
    void runRevoke(id, state);
  }

  function isCurrentGrantView(id: string, session: number): boolean {
    return session === resources.epoch && isActiveMessage(id);
  }

  async function waitForRevoke(id: string): Promise<void> {
    const state = grantStates.get(id);
    if (state?.revoking) await state.revoking;
  }

  function clearCalibrateTimer(): void {
    if (calibrateTimer) {
      clearTimeout(calibrateTimer);
      calibrateTimer = null;
    }
  }

  function resetCalibrateState(): void {
    clearCalibrateTimer();
    calibrateRetries = 0;
    calibrateDeferred = false;
  }

  function resetRefreshWork(): void {
    activeRefreshAgain = false;
    activeRefreshShowError = false;
    refreshDeferred = false;
    refreshDeferredShowError = false;
  }

  function rearmDeferredDetailWork(): void {
    if (destroyed) return;
    if (refreshDeferred && activeId && detail && detail.message.id === activeId && !loading && !hasPendingDetailMutation()) {
      const showError = refreshDeferredShowError;
      refreshDeferred = false;
      refreshDeferredShowError = false;
      void refreshActiveDetail(showError);
    }
    if (!calibrateDeferred || calibrateTimer) return;
    const id = activeId;
    if (!id || !detail || detail.message.id !== id) {
      calibrateDeferred = false;
      return;
    }
    if (document.hidden) {
      calibrateDeferred = false;
      reloadWhenVisible = true;
      return;
    }
    if (loading || hasPendingDetailMutation() || hasRemoteGrantActivity(id)) return;
    calibrateDeferred = false;
    scheduleCalibrateActive();
  }

  function cancelFrameImages() {
    frameImageGen += 1;
    frameImageAbort?.abort();
    frameImageAbort = null;
    if (resizeFrameHandle !== null) {
      cancelAnimationFrame(resizeFrameHandle);
      resizeFrameHandle = null;
    }
  }

  function revokeFrameBlobs() {
    cancelFrameImages();
    bodyObserver?.disconnect();
    bodyObserver = null;
    for (const u of frameBlobUrls) {
      try { URL.revokeObjectURL(u); } catch { /* ignore */ }
    }
    frameBlobUrls = [];
  }

  function hasPendingDetailMutation(): boolean {
    return actionBusy === 'read' || actionBusy === 'unread' || actionBusy === 'flag'
      || actionBusy === 'unflag' || Boolean(receiptBusy)
      || (activeId !== null && (autoReadInFlight.has(activeId) || mutationQueue.hasPendingForMessage(activeId)));
  }

  function applyPendingFlagOverlay(id: string): void {
    if (!detail || detail.message.id !== id) return;
    for (const job of mutationQueue.activeForMessage(id)) {
      if (job.op === 'read' || job.op === 'unread' || job.op === 'flag' || job.op === 'unflag') {
        applyLocalFlagOp(id, job.op);
      }
    }
  }

  function resetMessageUi(): void {
    loadError = '';
    contentMode = 'html';
    remoteNoticeOpen = false;
    hoveredLink = null;
    headersOpen = false;
    trashConfirm = false;
    moveOpen = false;
    unsubOpen = false;
    relatedOpen = false;
    muteOpen = false;
    receiptOpen = false;
    ruleDlg.open = false;
    linkDialog.open = false;
  }

  async function loadDetail(id: string): Promise<void> {
    const token = ++seq;
    reloadWhenVisible = false;
    clearMarkTimer();
    resetCalibrateState();
    resetRefreshWork();
    activeRefresh = null;
    activeRefreshId = null;
    activeRefreshMarker = null;
    resetMessageUi();
    const cached = getCachedDetail(id);
    if (cached) {
      const d = normalizeDetail(cached.detail);
      detail = d;
      applyPendingFlagOverlay(id);
      eff = { ...defaultEffective, ...cached.settings };
      contentMode = normalizeMode(d.viewer.selectedMode);
      loading = false;
      noteTemporaryGrantFromDetail(d);
      await tick();
      if (token !== seq) return;
      scheduleMarkRead();
      if (!cached.fresh) void refreshActiveDetail(false);
      rearmDeferredDetailWork();
      return;
    }
    detail = null;
    loading = true;
    const generation = readerCacheGeneration();
    try {
      await waitForRevoke(id);
      if (token !== seq) return;
      const raw = await readDetail(id, api.messages.get);
      if (token !== seq) return;
      if (!isReaderCacheGenerationValid(generation)) {
        if (isActiveMessage(id)) void loadDetail(id);
        return;
      }
      const d = normalizeDetail(raw);
      let settings = readerSettingsFromDetail(d);
      let settingsResolved = Boolean(settings);
      if (!settings) {
        const loaded = await fetchReaderSettings(d.message.mailboxId);
        if (token !== seq) return;
        if (!isReaderCacheGenerationValid(generation)) {
          if (isActiveMessage(id)) void loadDetail(id);
          return;
        }
        if (loaded) {
          settings = loaded;
          settingsResolved = true;
        } else {
          settings = { ...defaultEffective };
        }
      }
      noteTemporaryGrantFromDetail(d);
      if (settingsResolved && isCacheableDetail(d) && !hasRemoteGrantActivity(id)) putCachedDetail(d, settings);
      else invalidateCachedMessage(id);
      eff = settings;
      detail = d;
      applyPendingFlagOverlay(id);
      contentMode = normalizeMode(d.viewer.selectedMode);
      loading = false;
      await tick();
      if (token !== seq) return;
      scheduleMarkRead();
      rearmDeferredDetailWork();
    } catch (err) {
      if (token !== seq) return;
      loading = false;
      loadError = localizeError(err);
      rearmDeferredDetailWork();
    }
  }

  function deferActiveRefresh(showError: boolean): void {
    refreshDeferred = true;
    if (showError || activeRefreshShowError) refreshDeferredShowError = true;
    activeRefreshAgain = false;
    activeRefreshShowError = false;
  }

  function refreshActiveDetail(showError = false): Promise<void> {
    const id = activeId;
    if (!id || !detail || detail.message.id !== id || destroyed) return Promise.resolve();
    if (activeRefresh && activeRefreshId === id) {
      activeRefreshAgain = true;
      if (showError) activeRefreshShowError = true;
      return activeRefresh;
    }
    if (loading || hasPendingDetailMutation()) {
      deferActiveRefresh(showError);
      return Promise.resolve();
    }
    if (refreshDeferred) {
      showError = showError || refreshDeferredShowError;
      refreshDeferred = false;
      refreshDeferredShowError = false;
    }
    const marker = Symbol('reader-refresh');
    activeRefreshMarker = marker;
    let showErr = showError || activeRefreshShowError;
    let token = seq;
    activeRefreshAgain = false;
    activeRefreshShowError = false;
    const task = (async () => {
      try {
        while (true) {
          if (activeRefreshAgain) {
            if (activeRefreshShowError) showErr = true;
            activeRefreshShowError = false;
            activeRefreshAgain = false;
          }
          token = seq;
          if (destroyed || activeId !== id || detail?.message.id !== id) return;
          if (loading || hasPendingDetailMutation()) {
            deferActiveRefresh(showErr);
            return;
          }
          const generation = readerCacheGeneration();
          await waitForRevoke(id);
          if (destroyed || token !== seq || activeId !== id || detail?.message.id !== id) return;
          if (loading || hasPendingDetailMutation()) {
            deferActiveRefresh(showErr);
            return;
          }
          const raw = await readDetail(id, api.messages.get);
          if (destroyed || token !== seq || activeId !== id || detail?.message.id !== id) return;
          if (!isReaderCacheGenerationValid(generation)) {
            if (loading || hasPendingDetailMutation()) {
              deferActiveRefresh(showErr);
              return;
            }
            continue;
          }
          if (hasPendingDetailMutation() || loading) {
            deferActiveRefresh(showErr);
            return;
          }
          const fresh = normalizeDetail(raw);
          let settings = readerSettingsFromDetail(fresh);
          let settingsResolved = Boolean(settings);
          if (!settings) {
            const loaded = await fetchReaderSettings(fresh.message.mailboxId);
            if (destroyed || token !== seq || activeId !== id || detail?.message.id !== id) return;
            if (!isReaderCacheGenerationValid(generation)) {
              if (loading || hasPendingDetailMutation()) {
                deferActiveRefresh(showErr);
                return;
              }
              continue;
            }
            if (loading || hasPendingDetailMutation()) {
              deferActiveRefresh(showErr);
              return;
            }
            if (loaded) {
              settings = loaded;
              settingsResolved = true;
            } else {
              settings = eff;
            }
          }
          if (hasPendingDetailMutation() || loading) {
            deferActiveRefresh(showErr);
            return;
          }
          const keepMode = contentMode;
          detail = fresh;
          applyPendingFlagOverlay(id);
          contentMode = keepMode;
          eff = settings;
          noteTemporaryGrantFromDetail(fresh);
          if (settingsResolved && isCacheableDetail(fresh) && !hasRemoteGrantActivity(id)) putCachedDetail(fresh, settings);
          else invalidateCachedMessage(id);
          if (detail.message.unread && !markTimer) scheduleMarkRead();
          if (!activeRefreshAgain) return;
        }
      } catch (err) {
        if (showErr && token === seq && isActiveMessage(id)) {
          app.toast({ title: localizeError(err), variant: 'destructive' });
        }
        if (token === seq && activeRefreshAgain && !destroyed && activeId === id && detail?.message.id === id) {
          activeRefreshAgain = false;
          refreshDeferred = true;
          if (activeRefreshShowError) refreshDeferredShowError = true;
          activeRefreshShowError = false;
          setTimeout(() => {
            if (!destroyed) rearmDeferredDetailWork();
          }, 0);
        }
      } finally {
        if (activeRefreshMarker === marker) {
          activeRefresh = null;
          activeRefreshId = null;
          activeRefreshMarker = null;
          activeRefreshAgain = false;
          activeRefreshShowError = false;
        }
      }
    })();
    activeRefresh = task;
    activeRefreshId = id;
    return task;
  }

  function armCalibrate(delay: number): void {
    clearCalibrateTimer();
    calibrateTimer = setTimeout(() => {
      calibrateTimer = null;
      const id = activeId;
      if (destroyed || !id || !detail || detail.message.id !== id) return;
      if (document.hidden) {
        calibrateDeferred = false;
        calibrateRetries = 0;
        reloadWhenVisible = true;
        return;
      }
      if (loading || hasPendingDetailMutation() || hasRemoteGrantActivity(id)) {
        calibrateDeferred = true;
        if (calibrateRetries < CALIBRATE_MAX_RETRIES) {
          calibrateRetries += 1;
          armCalibrate(Math.min(CALIBRATE_DELAY_MS, CALIBRATE_RETRY_BASE_MS * calibrateRetries));
        }
        return;
      }
      calibrateDeferred = false;
      calibrateRetries = 0;
      void refreshActiveDetail(false);
    }, delay);
  }

  function scheduleCalibrateActive(): void {
    if (!activeId || !detail) return;
    calibrateDeferred = false;
    calibrateRetries = 0;
    armCalibrate(CALIBRATE_DELAY_MS);
  }

  function onResourceEvent(event: ResourceEvent): void {
    if (event.kind === 'resume' && reloadWhenVisible && activeId) {
      void loadDetail(activeId);
      return;
    }
    if (event.kind === 'reset') {
      seq += 1;
      clearMarkTimer();
      resetCalibrateState();
      resetRefreshWork();
      activeRefresh = null;
      activeRefreshId = null;
      activeRefreshMarker = null;
      detail = null;
      loading = false;
      loadError = '';
      revokeFrameBlobs();
      grantStates.clear();
      reloadWhenVisible = false;
      return;
    }
    if (event.kind === 'purge' || event.kind === 'settings' || event.kind === 'mailboxes') {
      if (event.mailboxId && detail && detail.message.mailboxId !== event.mailboxId) return;
      if (event.kind === 'purge' && event.op === 'remove' && detail) {
        seq++;
        clearMarkTimer();
        resetCalibrateState();
        resetRefreshWork();
        revokeFrameBlobs();
        detail = null;
        loading = false;
        onclose?.();
        return;
      }
      if (event.kind === 'settings' || document.hidden) {
        clearMarkTimer();
        if (activeId && (detail || loading)) {
          seq++;
          revokeFrameBlobs();
          if (document.hidden) {
            detail = null;
            reloadWhenVisible = true;
            resetCalibrateState();
            resetRefreshWork();
          } else void loadDetail(activeId);
        }
        return;
      }
      if (activeId && detail && detail.message.id === activeId) void refreshActiveDetail(false);
      return;
    }
    if (event.kind === 'mail' || event.kind === 'messages') {
      const ids = Array.isArray(event.ids) ? event.ids : [];
      if (ids.length) {
        if (!activeId || !ids.includes(activeId)) return;
        if (!detail || detail.message.id !== activeId) return;
        if (event.op === 'read' || event.op === 'unread' || event.op === 'flag' || event.op === 'unflag') {
          applyLocalFlagOp(activeId, event.op);
          return;
        }
        if (event.kind === 'mail') {
          if (document.hidden) reloadWhenVisible = true;
          else void refreshActiveDetail(false);
        }
        return;
      }
      if (event.op === 'receipt') {
        if (detail && (!event.mailboxId || detail.message.mailboxId === event.mailboxId)) {
          if (document.hidden) reloadWhenVisible = true;
          else void refreshActiveDetail(false);
        }
        return;
      }
      if (event.mailboxId && detail?.message.mailboxId === event.mailboxId) scheduleCalibrateActive();
    }
  }

  function scheduleMarkRead(retryDelayMs?: number) {
    clearMarkTimer();
    if (!detail || !detail.message.unread) return;
    if (eff.markReadPolicy === 'manual') return;
    if (detail.message.junk || detail.message.phishing) {
      // Junk/phishing still allows local mark-read only on explicit action.
      return;
    }
    const id = detail.message.id;
    if (autoReadSuppressedId === id || autoReadBlockedId === id) return;
    if (mutationQueue.hasPendingReadState(id)) return;
    const delayMs = retryDelayMs ?? Math.max(0, Math.min(120, eff.markReadDelay)) * 1000;
    const trigger = () => {
      if (destroyed || activeId !== id || !detail || detail.message.id !== id || !detail.message.unread) return;
      if (autoReadSuppressedId === id || autoReadBlockedId === id) return;
      if (!mutationQueue.synced) {
        scheduleMarkRead(150);
        return;
      }
      if (mutationQueue.hasPendingReadState(id)) return;
      // A manual mutation locks the reader briefly. Defer instead of dropping
      // the pending read, otherwise the message stays unread until reload.
      if (actionBusy) {
        scheduleMarkRead(150);
        return;
      }
      autoMarkRead(id, detail.message.mailboxId);
    };
    if (delayMs <= 0) {
      // No timer when the delay is zero: once the content was displayed the
      // mark-read must not be lost to a route change or unmount.
      trigger();
      return;
    }
    markTimer = setTimeout(() => {
      markTimer = null;
      trigger();
    }, delayMs);
  }

  // Automatic read marking has its own per-message in-flight state so it is
  // neither blocked by nor blocking user mutations on another message.
  function autoMarkRead(id: string, mailboxId: string) {
    if (destroyed || activeId !== id || !detail || detail.message.id !== id || !detail.message.unread) return;
    if (detail.message.junk || detail.message.phishing) return;
    if (autoReadSuppressedId === id || autoReadBlockedId === id) return;
    if (!mutationQueue.synced) return;
    if (mutationQueue.hasPendingReadState(id) || autoReadInFlight.has(id)) return;
    const prevUnread = detail.message.unread;
    const handle = onoptimistic?.(id, 'read') ?? null;
    applyLocalFlagOp(id, 'read');
    const task = (async () => {
      try {
        const res = await api.mutations.enqueue({ id, op: 'read' });
        const r = res.results?.find((x) => x.id === id) ?? res.results?.[0];
        if (!r || r.status !== 'queued') {
          autoReadBlockedId = id;
          handle?.rollback();
          if (detail?.message.id === id) rollbackLocalFlagOp(id, 'read', prevUnread, false);
          const reason = mutationErrorReason(r?.error, r?.unsupported);
          app.toast({ title: t('reader.markReadFailed', { reason }), variant: 'destructive' });
          return;
        }
        mutationQueue.trackEnqueued(r, {
          mailboxId,
          messageId: id,
          op: 'read',
          requestId: res.requestId
        });
        handle?.commit();
        onchanged?.({ id, op: 'read' });
      } catch (err) {
        autoReadBlockedId = id;
        handle?.rollback();
        if (detail?.message.id === id) rollbackLocalFlagOp(id, 'read', prevUnread, false);
        app.toast({ title: t('reader.markReadFailed', { reason: localizeError(err) }), variant: 'destructive' });
      }
    })();
    autoReadInFlight.set(id, task);
    const cleanup = () => {
      if (autoReadInFlight.get(id) === task) autoReadInFlight.delete(id);
      rearmDeferredDetailWork();
    };
    void task.then(cleanup, cleanup);
  }

  async function refreshViewer() {
    await refreshActiveDetail(true);
  }

  interface GrantFailureView {
    origin: string;
    reason: string;
  }

  function parseGrantFailures(raw: unknown): GrantFailureView[] {
    if (!Array.isArray(raw)) return [];
    const out: GrantFailureView[] = [];
    for (const item of raw) {
      if (!item || typeof item !== 'object') continue;
      const rec = item as Record<string, unknown>;
      const origin = typeof rec.origin === 'string' ? rec.origin : '';
      if (!origin) continue;
      out.push({ origin, reason: typeof rec.reason === 'string' ? rec.reason : '' });
    }
    return out;
  }

  function applyGrantResponse(res: unknown): GrantFailureView[] {
    if (!detail) return [];
    const id = detail.message.id;
    getGrantState(id).maybe = true;
    invalidateCachedMessage(id);
    const raw = (res && typeof res === 'object' ? res : {}) as Record<string, unknown>;
    const failures = parseGrantFailures(raw.failedOrigins);
    const maybeViewer = (raw?.viewer ?? (raw && ('html' in raw || 'remote' in raw) ? raw : null)) as MessageViewer | null;
    if (maybeViewer) {
      detail = {
        ...detail,
        viewer: normalizeViewer(maybeViewer),
        temporaryGrant: typeof raw.temporaryGrant === 'boolean' ? raw.temporaryGrant : true
      };
    } else {
      void refreshViewer();
    }
    return failures;
  }

  $effect(() => {
    const id = messageId;
    if (id === activeId) return;
    const prev = activeId;
    activeId = id;
    autoReadSuppressedId = null;
    autoReadBlockedId = null;
    clearMarkTimer();
    resetCalibrateState();
    resetRefreshWork();
    activeRefresh = null;
    activeRefreshId = null;
    activeRefreshMarker = null;
    revokeFrameBlobs();
    if (id) {
      const state = grantStates.get(id);
      if (state && state.pending > 0) state.revokeRequested = false;
    }
    if (prev) requestRevoke(prev);
    if (id) {
      void loadDetail(id);
    } else {
      seq += 1;
      detail = null;
      loading = false;
      loadError = '';
    }
  });

  // Replay the content entry animation when a different message detail is
  // rendered, without remounting the article (which would reload the iframe).
  let articleEnter = $state(false);
  let lastArticleId = '';
  let lastPendingJobsKey = '';
  $effect(() => {
    const id = detail?.message.id ?? '';
    if (id === lastArticleId) return;
    lastArticleId = id;
    articleEnter = false;
    if (!id) return;
    const raf = requestAnimationFrame(() => {
      articleEnter = true;
    });
    return () => cancelAnimationFrame(raf);
  });

  $effect(() => resources.subscribe(onResourceEvent));

  $effect(() => mutationQueue.onFailed((failure: MutationFailure) => {
    const id = failure.messageId;
    if (!id) return;
    if (failure.op === 'read') autoReadBlockedId = id;
    if (activeId !== id || !detail || detail.message.id !== id) return;
    if (failure.op === 'read' && !detail.message.unread) applyLocalFlagOp(id, 'unread');
    else if (failure.op === 'unread' && detail.message.unread) applyLocalFlagOp(id, 'read');
    else if (failure.op === 'flag' && detail.message.flagged) applyLocalFlagOp(id, 'unflag');
    else if (failure.op === 'unflag' && !detail.message.flagged) applyLocalFlagOp(id, 'flag');
    rearmDeferredDetailWork();
    if (activeRefresh) activeRefreshAgain = true;
    else void refreshActiveDetail(false);
  }));

  $effect(() => {
    const id = detail?.message.id ?? activeId;
    const jobs = id ? mutationQueue.activeForMessage(id) : [];
    const key = `${id ?? ''}|${jobs.map((job) => `${job.id}:${job.op}:${job.state}`).join('|')}`;
    if (key === lastPendingJobsKey) return;
    lastPendingJobsKey = key;
    untrack(() => {
      if (id && detail?.message.id === id) {
        for (const job of jobs) {
          if (job.op === 'read' || job.op === 'unread' || job.op === 'flag' || job.op === 'unflag') {
            applyLocalFlagOp(id, job.op);
          }
        }
      }
      rearmDeferredDetailWork();
      if (!jobs.length && id && detail?.message.id === id && detail.message.unread) scheduleMarkRead();
    });
  });

  // Keep the shared summary store attached while a reader is mounted.
  $effect(() => untrack(() => summaryStore.attach()));

  let summaryRefreshedKey: string | null = null;
  $effect(() => {
    const id = detail?.message.id ?? null;
    const enabled = eff.showSummaryAction;
    if (!id) {
      summaryRefreshedKey = null;
      return;
    }
    if (!enabled) {
      summaryRefreshedKey = null;
      return;
    }
    const key = id;
    if (key === summaryRefreshedKey) return;
    summaryRefreshedKey = key;
    untrack(() => { void summaryStore.refresh(id); });
  });

  async function startSummaryFromToolbar(): Promise<void> {
    if (!detail) return;
    const id = detail.message.id;
    const entry = summaryStore.entries[id];
    if (entry?.loaded && !entry.available) {
      router.navigate('/settings/ai');
      return;
    }
    const outcome = await summaryStore.start(id, false);
    if (outcome === 'needs_config') {
      summaryStore.clearRequestError(id);
      router.navigate('/settings/ai');
    } else if (outcome === 'failed') {
      void summaryStore.refresh(id);
    }
  }

  onDestroy(() => {
    destroyed = true;
    seq += 1;
    clearMarkTimer();
    resetCalibrateState();
    resetRefreshWork();
    if (hoverTimer) clearTimeout(hoverTimer);
    revokeFrameBlobs();
    requestRevoke(activeId);
  });

  $effect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (!detail || loading) return;
      const target = e.target as HTMLElement | null;
      if (target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.isContentEditable)) return;
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      if (headersOpen || linkDialog.open || trashConfirm || moveOpen || unsubOpen || relatedOpen || muteOpen || receiptOpen || ruleDlg.open) return;
      const k = e.key.toLowerCase();
      if (k === 'r' || k === 'a') {
        if (draftBusy) return;
        e.preventDefault();
        void startDraft(k === 'r' ? 'reply' : 'reply_all');
      } else if (k === 'f' || k === 'u') {
        if (!caps.flags || actionBusy) return;
        e.preventDefault();
        void mutateOne(k === 'f' ? (detail.message.flagged ? 'unflag' : 'flag') : (detail.message.unread ? 'read' : 'unread'));
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  });

  // ---------------- Mutations ----------------
  type FlagMutationOp = 'read' | 'unread' | 'flag' | 'unflag';

  function applyLocalFlagOp(id: string, op: FlagMutationOp): void {
    if (!detail || detail.message.id !== id) return;
    if (op === 'read') detail = { ...detail, message: { ...detail.message, unread: false } };
    else if (op === 'unread') detail = { ...detail, message: { ...detail.message, unread: true } };
    else if (op === 'flag') detail = { ...detail, message: { ...detail.message, flagged: true } };
    else detail = { ...detail, message: { ...detail.message, flagged: false } };
  }

  function rollbackLocalFlagOp(id: string, op: FlagMutationOp, prevUnread: boolean, prevFlagged: boolean): void {
    if (!detail || detail.message.id !== id) return;
    const message = detail.message;
    if (op === 'read' || op === 'unread') {
      const applied = op === 'unread';
      if (message.unread === applied) detail = { ...detail, message: { ...message, unread: prevUnread } };
      return;
    }
    const applied = op === 'flag';
    if (message.flagged === applied) detail = { ...detail, message: { ...message, flagged: prevFlagged } };
  }

  async function mutateOne(op: 'read' | 'unread' | 'flag' | 'unflag' | 'archive' | 'trash' | 'junk' | 'not_junk' | 'move' | 'add_label' | 'remove_label', folderId?: string, silent = false) {
    if (!detail || actionBusy) return false;
    const id = detail.message.id;
    const mailboxId = detail.message.mailboxId;
    if (op === 'unread') {
      clearMarkTimer();
      autoReadSuppressedId = id;
    }
    actionBusy = op;
    try {
      // Wait for a pending automatic read of the same message so the manual
      // mutation is sent after it and neither write can overwrite the other.
      const autoRead = autoReadInFlight.get(id);
      if (autoRead) {
        try { await autoRead; } catch { /* auto read reports its own failure */ }
      }
      if (destroyed || !detail || detail.message.id !== id) return false;
      const prevUnread = detail.message.unread;
      const prevFlagged = detail.message.flagged;
      const optimisticOp: FlagMutationOp | null =
        op === 'read' || op === 'unread' || op === 'flag' || op === 'unflag' ? op : null;
      const handle = onoptimistic?.(id, op) ?? null;
      if (optimisticOp) applyLocalFlagOp(id, optimisticOp);
      try {
        const res = await api.mutations.enqueue({ id, op, ...(folderId ? { folderId } : {}) });
        const r = res.results?.find((x) => x.id === id) ?? res.results?.[0];
        if (!r || r.status !== 'queued') {
          handle?.rollback();
          if (optimisticOp) rollbackLocalFlagOp(id, optimisticOp, prevUnread, prevFlagged);
          const reason = mutationErrorReason(r?.error, r?.unsupported);
          if (op === 'read' && silent) app.toast({ title: t('reader.markReadFailed', { reason }), variant: 'destructive' });
          else app.toast({ title: t('reader.actionFailed', { reason }), variant: 'destructive' });
          return false;
        }
        mutationQueue.trackEnqueued(r, {
          mailboxId,
          messageId: id,
          op,
          folderId,
          requestId: res.requestId
        });
        handle?.commit();
        onchanged?.({ id, op, folderId });
        if (!silent) {
          if (op === 'read') app.toast({ title: t('reader.markedRead'), duration: 2200 });
          else if (op === 'unread') app.toast({ title: t('reader.markedUnread'), duration: 2200 });
          else if (op === 'archive') app.toast({ title: t('reader.archiveDone'), duration: 2200 });
          else if (op === 'junk') app.toast({ title: t('actions.markedJunk'), duration: 2200 });
          else if (op === 'not_junk') app.toast({ title: t('actions.markedNotJunk'), duration: 2200 });
        }
        if (isActiveMessage(id) && (op === 'archive' || op === 'trash' || op === 'junk' || op === 'not_junk' || op === 'move')) {
          onclose?.();
        }
        return true;
      } catch (err) {
        handle?.rollback();
        if (optimisticOp) rollbackLocalFlagOp(id, optimisticOp, prevUnread, prevFlagged);
        const reason = localizeError(err);
        app.toast({ title: op === 'read' && silent ? t('reader.markReadFailed', { reason }) : t('reader.actionFailed', { reason }), variant: 'destructive' });
        return false;
      }
    } finally {
      actionBusy = '';
      rearmDeferredDetailWork();
    }
  }

  async function startDraft(action: 'reply' | 'reply_all' | 'forward') {
    if (!detail || draftBusy) return;
    draftBusy = action;
    try {
      const created = await api.drafts.createFromMessage(detail.message.id, action, detail.message.mailboxId);
      putComposePreload(created);
      router.navigate(`/compose?id=${encodeURIComponent(created.id)}`);
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      draftBusy = '';
    }
  }

  async function downloadEml() {
    if (!detail || actionBusy) return;
    const id = detail.message.id;
    actionBusy = 'eml';
    try {
      const blob = await api.messages.eml(id);
      downloadBlob(blob, `${id}.eml`);
    } catch (err) {
      app.toast({ title: t('reader.rawUnavailable'), description: localizeError(err), variant: 'destructive' });
    } finally {
      actionBusy = '';
    }
  }

  let attachmentBusy = $state('');
  async function downloadAttachment(partId: string, filename: string) {
    if (!detail || attachmentBusy) return;
    attachmentBusy = partId;
    try {
      const blob = await api.messages.attachment(detail.message.id, partId);
      downloadBlob(blob, filename);
    } catch (err) {
      app.toast({ title: t('reader.attachmentFailed'), description: localizeError(err), variant: 'destructive' });
    } finally {
      attachmentBusy = '';
    }
  }

  async function copyLabeled(text: string, label: string) {
    if (!text) return;
    const ok = await copyText(text);
    if (ok) app.toast({ title: t('common.copied'), description: label, variant: 'success', duration: 2200 });
    else app.toast({ title: t('common.copyFailed'), variant: 'destructive' });
  }

  async function copyCode() {
    const code = detail?.viewer.shortcuts.copyCode.code;
    if (!code) return;
    const ok = await copyText(code);
    if (ok) app.toast({ title: t('code.copied'), variant: 'success', duration: 2200 });
    else app.toast({ title: t('reader.copyFailed'), variant: 'destructive' });
  }

  // ---------------- Move / labels ----------------
  async function openMoveDialog() {
    if (!detail) return;
    moveOpen = true;
    moveError = '';
    moveFolders = [];
    moveLoading = true;
    const id = detail.message.id;
    try {
      const folders = await resources.getFolders(detail.message.mailboxId);
      if (isActiveMessage(id)) moveFolders = folders;
    } catch (err) {
      if (isActiveMessage(id)) moveError = localizeError(err);
    } finally {
      if (isActiveMessage(id)) moveLoading = false;
    }
  }

  async function doMove(op: 'move' | 'add_label', folderId: string) {
    moveBusy = folderId;
    const ok = await mutateOne(op, folderId);
    moveBusy = '';
    if (ok) moveOpen = false;
  }

  async function doTrash() {
    trashConfirm = false;
    await mutateOne('trash');
  }

  async function moveToJunk() {
    if (!detail || junkBusy) return;
    if (!caps.move) {
      app.toast({ title: t('reader.unsupportedAction', { action: t('unsub.altJunk'), reason: t('reader.unsupported.move') }), variant: 'warning' });
      return;
    }
    junkBusy = true;
    const id = detail.message.id;
    try {
      const folders = await resources.getFolders(detail.message.mailboxId);
      if (!isActiveMessage(id)) return;
      const junk = folders.find((f) => f.role === 'junk');
      if (!junk) {
        app.toast({ title: t('reader.noDestinationFolders'), variant: 'warning' });
        return;
      }
      const ok = await mutateOne('move', junk.id);
      if (ok) unsubOpen = false;
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      junkBusy = false;
    }
  }

  function folderLabel(f: Folder): string {
    const roleKey = `sidebar.${f.role === 'other' ? 'other' : f.role}`;
    if (f.role && f.role !== 'other' && hasKey(roleKey)) return t(roleKey);
    return f.name;
  }

  function actionLabel(actionKey: string, supported: boolean, reasonKey?: string): string {
    if (supported) return t(actionKey);
    return t('reader.unsupportedAction', { action: t(actionKey), reason: t(reasonKey || 'error.unsupported') });
  }

  // ---------------- Links ----------------
  function showHovered(link: import('$lib/api').ViewerLink | null) {
    if (hoverTimer) {
      clearTimeout(hoverTimer);
      hoverTimer = null;
    }
    hoveredLink = link;
  }

  function clearHoveredSoon() {
    if (hoverTimer) clearTimeout(hoverTimer);
    hoverTimer = setTimeout(() => { hoveredLink = null; }, 700);
  }

  function requestOpenLink(link: import('$lib/api').ViewerLink) {
    if (junkBlocked) {
      app.toast({ title: t('link.openBlockedTitle'), description: t('link.blockedJunk'), variant: 'warning' });
      return;
    }
    if (!link.href || !/^https?:/i.test(link.href)) {
      app.toast({ title: t('link.openBlockedTitle'), description: t('link.blockedScheme'), variant: 'warning' });
      return;
    }
    const reasons: string[] = [];
    if (link.hostMismatch) reasons.push(t('link.reasonMismatch'));
    if (link.numericHost) reasons.push(t('link.reasonNumeric'));
    if (link.suspicious) reasons.push(t('link.reasonSuspicious'));
    if (eff.askExternal) reasons.push(t('link.reasonAsk'));
    if (reasons.length) {
      linkDialog = { open: true, link, reasons };
    } else {
      if (!safeOpenExternal(link.href)) {
        app.toast({ title: t('link.openBlockedTitle'), description: t('link.blockedScheme'), variant: 'warning' });
      }
    }
  }

  async function copyLinkUrl() {
    if (!linkDialog.link) return;
    const ok = await copyText(linkDialog.link.href);
    app.toast({ title: ok ? t('link.copied') : t('common.copyFailed'), variant: ok ? 'success' : 'destructive', duration: 2200 });
  }

  function openLinkFromDialog() {
    const link = linkDialog.link;
    if (!link) return;
    if (!safeOpenExternal(link.href)) {
      app.toast({ title: t('link.openBlockedTitle'), description: t('link.blockedScheme'), variant: 'warning' });
    }
    linkDialog.open = false;
  }

  // ---------------- Remote content ----------------
  function reasonText(raw: string): string {
    const s = (raw || '').toLowerCase();
    if (!s) return '';
    if (s.includes('policy_block') || s.includes('policy block')) return t('remote.reasonPolicyBlock');
    if (s.includes('exception_block') || s.includes('blocked by exception')) return t('remote.reasonExceptionBlock');
    if (s.includes('no_exception') || s.includes('no exception')) return t('remote.reasonNoException');
    if (s.includes('one_time') || s.includes('one-time')) return t('remote.reasonOneTime');
    if (s.includes('exception_allow') || s.includes('allowed by exception')) return t('remote.reasonExceptionAllow');
    if (s.includes('default_allow') || s.includes('default allow')) return t('remote.reasonDefaultAllow');
    if (s.includes('sender_unverified') || s.includes('sender unverified')) return t('remote.reasonSenderUnverified');
    if (s.includes('ineligible')) return t('remote.reasonIneligible');
    if (s.includes('disabled')) return t('remote.reasonDisabled');
    if (s.includes('junk')) return t('remote.reasonJunk');
    if (s.includes('phish')) return t('remote.reasonPhishing');
    if (s.includes('mode')) return t('remote.reasonMode');
    if (s.includes('sender_auth') || s.includes('dkim') || s.includes('auth')) return t('remote.reasonSenderAuth');
    if (s.includes('unknown')) return t('remote.reasonAuthUnknown');
    return raw;
  }

  function siteDecisionText(site: import('$lib/api').RemoteSite): string {
    if (site.oneTimeGranted) return t('remote.siteOneTime');
    if (site.decision === 'block') return t('remote.siteBlocked');
    if (site.decision === 'allow') return t('remote.siteAllowed');
    if (site.decision === 'default') return detail?.viewer.remote.defaultPolicy === 'allow' ? t('remote.siteDefaultAllow') : t('remote.siteDefaultBlock');
    if (site.decision === 'default_allow') return t('remote.siteDefaultAllow');
    if (site.decision === 'default_block') return t('remote.siteDefaultBlock');
    return site.decision || '';
  }

  function grantFailureText(reason: string): string {
    const r = (reason || '').toLowerCase();
    if (r === 'blocked_by_exception') return t('remote.reasonExceptionBlock');
    if (r === 'target_not_relevant' || r === 'invalid_target') return t('remote.reasonIneligible');
    if (r === 'junk') return t('remote.reasonJunk');
    if (r === 'phishing') return t('remote.reasonPhishing');
    if (r === 'auth_evidence_missing') return t('remote.reasonSenderAuth');
    return reasonText(r);
  }

  async function loadOnce(origin: string) {
    if (!detail) return;
    if (contentMode !== 'html' || junkBlocked) {
      app.toast({ title: t('remote.junkDisabled'), variant: 'warning' });
      return;
    }
    const site = detail.viewer.remote.sites.find((s) => s.origin === origin);
    if (site && !site.eligible) {
      app.toast({ title: t('remote.loadFailed', { reason: t('remote.reasonIneligible') }), variant: 'warning' });
      return;
    }
    const id = detail.message.id;
    const grantSession = resources.epoch;
    const busyKey = `site:${origin}`;
    if (actionBusy) return;
    actionBusy = busyKey;
    beginGrantAttempt(id);
    let res: unknown = null;
    let failure: unknown = null;
    try {
      res = await api.messages.remoteGrant(id, { type: 'origin', origin });
    } catch (err) {
      failure = err;
    } finally {
      endGrantAttempt(id);
      actionBusy = '';
    }
    if (failure) {
      if (isCurrentGrantView(id, grantSession)) app.toast({ title: t('remote.loadFailed', { reason: localizeError(failure) }), variant: 'destructive' });
      return;
    }
    if (isCurrentGrantView(id, grantSession)) {
      if (detail?.message.id === id) {
        applyGrantResponse(res);
        app.toast({ title: t('remote.loaded', { host: origin.replace(/^https?:\/\//, '') }), variant: 'success', duration: 2500 });
      } else {
        getGrantState(id).maybe = true;
        invalidateCachedMessage(id);
      }
    } else if (grantSession === resources.epoch) {
      requestRevoke(id);
    }
  }

  async function loadAllEligible() {
    if (!detail) return;
    if (contentMode !== 'html' || junkBlocked) {
      app.toast({ title: t('remote.junkDisabled'), variant: 'warning' });
      return;
    }
    if (actionBusy) return;
    const origins = [...new Set(detail.viewer.remote.sites.filter((s) => s.eligible && !s.oneTimeGranted).map((s) => s.origin))];
    if (!origins.length) return;
    const id = detail.message.id;
    const grantSession = resources.epoch;
    actionBusy = 'all-sites';
    beginGrantAttempt(id);
    let res: unknown = null;
    let failure: unknown = null;
    try {
      res = await api.messages.remoteGrantOrigins(id, origins);
    } catch (err) {
      failure = err;
    } finally {
      endGrantAttempt(id);
      actionBusy = '';
    }
    if (failure) {
      if (isCurrentGrantView(id, grantSession)) {
        if (detail?.message.id === id) {
          app.toast({ title: t('remote.loadFailed', { reason: localizeError(failure) }), variant: 'destructive' });
        } else {
          getGrantState(id).maybe = true;
          invalidateCachedMessage(id);
        }
      } else if (grantSession === resources.epoch) {
        requestRevoke(id);
      }
      return;
    }
    if (!isCurrentGrantView(id, grantSession)) {
      if (grantSession === resources.epoch) requestRevoke(id);
      return;
    }
    if (detail?.message.id !== id) {
      getGrantState(id).maybe = true;
      invalidateCachedMessage(id);
      return;
    }
    const failed = applyGrantResponse(res);
    if (failed.length > 0) {
      const reason = [...new Set(failed.map((f) => grantFailureText(f.reason)).filter(Boolean))].join(' · ');
      app.toast({ title: t('remote.loadSomeFailed'), description: reason || undefined, variant: 'warning' });
    }
  }

  function openRuleDialog(decision: 'allow' | 'block', type: 'resource_origin' | 'sender' | 'sender_domain' = 'resource_origin', value?: string) {
    if (!detail) return;
    const originVal = value || detail.viewer.remote.sites[0]?.origin || '';
    const val = type === 'resource_origin' ? originVal : type === 'sender' ? fromAddress : fromDomain;
    ruleDlg = { open: true, decision, type, value: val, scope: 'mailbox', confirmBroad: false, busy: false, error: '' };
  }

  function onRuleTypeChange(next: string) {
    if (!detail) return;
    ruleDlg.type = next as 'resource_origin' | 'sender' | 'sender_domain';
    ruleDlg.confirmBroad = false;
    ruleDlg.value = next === 'resource_origin' ? (detail.viewer.remote.sites[0]?.origin || '') : next === 'sender' ? fromAddress : fromDomain;
  }

  async function saveRule() {
    if (!detail || ruleDlg.busy) return;
    ruleDlg.error = '';
    if (!ruleDlg.value.trim()) {
      ruleDlg.error = t('settings.privacy.exceptionsValueRequired');
      return;
    }
    if (ruleDlg.type === 'sender_domain' && !ruleDlg.confirmBroad) {
      ruleDlg.error = t('settings.privacy.exceptionsBroadRequired');
      return;
    }
    ruleDlg.busy = true;
    try {
      await api.privacy.putException({
        scope: ruleDlg.scope,
        mailboxId: ruleDlg.scope === 'mailbox' ? detail.message.mailboxId : undefined,
        type: ruleDlg.type,
        value: ruleDlg.value.trim(),
        decision: ruleDlg.decision,
        confirmBroadDomain: ruleDlg.type === 'sender_domain' ? ruleDlg.confirmBroad : undefined
      });
      ruleDlg.open = false;
      app.toast({ title: t('remote.ruleSaved'), variant: 'success' });
    } catch (err) {
      const reason = err instanceof ApiError ? localizeError(err, 'remote.ruleSaveFailed') : localizeError(err);
      ruleDlg.error = reason;
    } finally {
      ruleDlg.busy = false;
    }
  }

  // ---------------- Unsubscribe ----------------
  function methodLabel(method: string): string {
    if (method === 'one_click') return t('unsub.method.one_click');
    if (method === 'https') return t('unsub.method.https');
    if (method === 'mailto') return t('unsub.method.mailto');
    return method;
  }

  function attemptStatusText(status: string): string {
    const key = `unsub.attemptStatus.${status}`;
    return hasKey(key) ? t(key) : status;
  }

  async function openUnsubscribe() {
    if (!detail) return;
    const u = detail.viewer.shortcuts.unsubscribe;
    unsubOptions = [...(u.options || [])];
    unsubPrepared = null;
    unsubError = '';
    unsubBusy = '';
    unsubConfirming = false;
    unsubAttempts = [];
    unsubOpen = true;
    if (!junkBlocked) {
      setTimeout(() => highlightUnsubscribeHints(), 80);
    }
    unsubAttemptsLoading = true;
    try {
      const res = await api.unsubscribe.attempts(detail.message.id);
      unsubAttempts = res.attempts || [];
    } catch {
      // history is optional; the dialog still works
    } finally {
      unsubAttemptsLoading = false;
    }
  }

  function closeUnsubscribe() {
    unsubOpen = false;
    unsubPrepared = null;
    unsubError = '';
  }

  function highlightUnsubscribeHints() {
    const doc = frame?.contentDocument;
    if (!doc) return;
    const anchors = Array.from(doc.querySelectorAll('a[data-mail-link-id]')) as HTMLAnchorElement[];
    let first: HTMLElement | null = null;
    for (const a of anchors) {
      const text = (a.textContent || '').trim();
      if (/unsubscribe|opt[\s-]?out|退订|取消订阅/i.test(text)) {
        a.setAttribute('data-unsubscribe-highlight', 'true');
        a.style.outline = '2px solid #2563eb';
        a.style.outlineOffset = '2px';
        a.style.borderRadius = '2px';
        if (!first) first = a;
      }
    }
    if (first && frame && contentViewport) {
      const rect = first.getBoundingClientRect();
      const frameRect = frame.getBoundingClientRect();
      const target = contentViewport.scrollTop + (frameRect.top - contentViewport.getBoundingClientRect().top) + rect.top - 80;
      contentViewport.scrollTo({ top: Math.max(0, target), behavior: 'smooth' });
    }
  }

  function oneClickBlockReason(opt: UnsubscribeOption): string {
    if (!opt.eligible) return opt.reason || caps.oneClickReason || t('unsub.methodUnavailable');
    if (!caps.oneClickUnsubscribe) return caps.oneClickReason || t('reader.unsupported.oneClick');
    if (!eff.oneClick) return t('settings.reader.oneClickUnsubscribe.label');
    if (junkBlocked) return t('remote.junkDisabled');
    return '';
  }

  async function prepareUnsubscribe(opt: UnsubscribeOption) {
    if (!detail || unsubBusy) return;
    unsubError = '';
    unsubPrepared = null;
    if (opt.method === 'one_click') {
      const blocked = oneClickBlockReason(opt);
      if (blocked) {
        unsubError = t('unsub.methodUnavailableReason', { reason: blocked });
        return;
      }
    } else if (!opt.eligible) {
      unsubError = t('unsub.methodUnavailableReason', { reason: opt.reason || t('unsub.methodUnavailable') });
      return;
    }
    unsubBusy = opt.method;
    try {
      const res = await api.unsubscribe.prepare(detail.message.id, opt.method, opt.uriIndex);
      if (opt.method === 'one_click') {
        if (res.kind === 'confirmation') {
          unsubPrepared = {
            kind: 'confirm',
            actionId: res.actionId,
            targetHost: res.targetHost,
            listId: res.listId,
            expiresAt: res.expiresAt
          };
        } else {
          unsubError = t('unsub.prepareFailed', { reason: t('error.generic') });
        }
      } else if (opt.method === 'https') {
        if (res.kind === 'open') {
          unsubPrepared = { kind: 'open', url: res.url, host: res.host };
        } else {
          unsubError = t('unsub.prepareFailed', { reason: t('error.generic') });
        }
      } else if (opt.method === 'mailto') {
        const draftId = res.kind === 'draft' ? (res as { draftId?: string; draft?: { id?: string } }).draftId || (res as { draft?: { id?: string } }).draft?.id : '';
        if (draftId) {
          unsubOpen = false;
          router.navigate(`/compose?id=${encodeURIComponent(draftId)}`);
        } else {
          unsubError = t('unsub.prepareFailed', { reason: t('error.generic') });
        }
      }
    } catch (err) {
      const reason = localizeError(err);
      unsubError = t('unsub.prepareFailed', { reason });
    } finally {
      unsubBusy = '';
    }
  }

  async function confirmOneClick() {
    if (!unsubPrepared || unsubPrepared.kind !== 'confirm' || unsubConfirming) return;
    unsubError = '';
    unsubConfirming = true;
    try {
      const res = await api.unsubscribe.confirm(unsubPrepared.actionId);
      const att = res.attempt;
      const toastTitle = att.status === 'accepted'
        ? t('unsub.oneClickAccepted')
        : att.status === 'rejected'
          ? t('unsub.oneClickRejected')
          : att.status === 'unknown'
            ? t('unsub.oneClickUnknown')
            : attemptStatusText(att.status);
      const toastBody = att.status === 'accepted'
        ? t('unsub.oneClickAcceptedBody')
        : att.status === 'rejected'
          ? t('unsub.oneClickRejectedBody')
          : att.status === 'unknown'
            ? t('unsub.oneClickUnknownBody')
            : '';
      app.toast({
        title: toastTitle,
        description: [att.httpStatus ? `HTTP ${att.httpStatus}` : '', toastBody].filter(Boolean).join(' · ') || undefined,
        variant: att.status === 'accepted' ? 'success' : att.status === 'rejected' ? 'destructive' : 'warning'
      });
      unsubPrepared = null;
      await loadUnsubAttempts();
    } catch (err) {
      if (err instanceof ApiError && (err.status === 410 || err.status === 404)) {
        unsubError = t('unsub.oneClickExpired');
        unsubPrepared = null;
      } else {
        unsubError = t('unsub.confirmFailed', { reason: localizeError(err) });
      }
    } finally {
      unsubConfirming = false;
    }
  }

  async function loadUnsubAttempts() {
    if (!detail) return;
    unsubAttemptsLoading = true;
    try {
      const res = await api.unsubscribe.attempts(detail.message.id);
      unsubAttempts = res.attempts || [];
    } catch {
      // ignore
    } finally {
      unsubAttemptsLoading = false;
    }
  }

  function openPreparedPage() {
    if (!unsubPrepared || unsubPrepared.kind !== 'open') return;
    if (!safeOpenExternal(unsubPrepared.url)) {
      app.toast({ title: t('link.openBlockedTitle'), description: t('link.blockedScheme'), variant: 'warning' });
    }
  }

  function unsubSearchSender() {
    if (!detail) return;
    unsubOpen = false;
    const qs = new URLSearchParams();
    qs.set('tab', 'local');
    qs.set('mailboxId', detail.message.mailboxId);
    qs.set('from', detail.message.fromAddress);
    qs.set('ran', '1');
    router.navigate(`/search?${qs.toString()}`);
  }

  function openMuteFromUnsub() {
    unsubOpen = false;
    void openMute();
  }

  // ---------------- Related mail ----------------
  async function openRelated() {
    if (!detail) return;
    relatedMode = listId ? 'list' : 'sender';
    relatedWiden = false;
    relatedGroups = [];
    relatedError = '';
    relatedSelected = {};
    relatedResult = null;
    relatedOpen = true;
    await runRelated();
  }

  async function runRelated() {
    if (!detail || relatedLoading) return;
    relatedLoading = true;
    relatedError = '';
    relatedResult = null;
    try {
      let mailboxes: { mailboxId: string; mailboxName: string }[];
      if (relatedWiden) {
        const list = await resources.getMailboxes();
        mailboxes = list.map((m) => ({ mailboxId: m.id, mailboxName: m.name }));
      } else {
        mailboxes = [{ mailboxId: detail.message.mailboxId, mailboxName: detail.message.mailboxName || '' }];
      }
      if (!mailboxes.length) {
        relatedError = t('search.noMailboxSelected');
        return;
      }
      const query = relatedMode === 'list'
        ? { text: listId }
        : { from: detail.message.fromAddress };
      const res = await api.search.providers({
        query,
        mailboxes: mailboxes.map((m) => ({ mailboxId: m.mailboxId })),
        limit: 50
      });
      const groups = res.results || [];
      for (const g of groups) {
        if (!g.mailboxName) g.mailboxName = mailboxes.find((m) => m.mailboxId === g.mailboxId)?.mailboxName || '';
      }
      relatedGroups = groups;
      relatedSelected = {};
    } catch (err) {
      relatedError = t('related.error', { reason: localizeError(err) });
    } finally {
      relatedLoading = false;
    }
  }

  function toggleRelated(id: string, checked: boolean) {
    relatedSelected = { ...relatedSelected, [id]: checked };
  }

  function toggleAllRelated(checked: boolean) {
    const next: Record<string, boolean> = {};
    if (checked) for (const item of relatedMessages) next[item.msg.id] = true;
    relatedSelected = next;
  }

  async function archiveRelated() {
    const selected = relatedMessages.filter((m) => relatedSelected[m.msg.id]);
    const ids = selected.map((m) => m.msg.id);
    if (!ids.length || relatedArchiving) return;
    relatedArchiving = true;
    relatedResult = null;
    try {
      const res = await api.mutations.enqueue({ ids, op: 'archive' });
      const results = res.results || [];
      let ok = 0;
      const failed: { id: string; label: string; reason: string }[] = [];
      const succeeded = new Set<string>();
      for (const item of selected) {
        const msg = item.msg;
        const r = results.find((x) => x.id === msg.id);
        if (r?.status === 'queued') {
          ok += 1;
          succeeded.add(msg.id);
          mutationQueue.trackEnqueued(r, {
            mailboxId: msg.mailboxId,
            messageId: msg.id,
            op: 'archive',
            requestId: res.requestId
          });
          onchanged?.({ id: msg.id, op: 'archive' });
        } else {
          failed.push({
            id: msg.id,
            label: msg.subject || t('list.noSubject'),
            reason: mutationErrorReason(r?.error, r?.unsupported)
          });
        }
      }
      relatedResult = { ok, failed };
      relatedGroups = relatedGroups.map((g) => ({
        ...g,
        messages: g.messages.filter((m) => !succeeded.has(m.id))
      }));
      const nextSelected = { ...relatedSelected };
      for (const id of succeeded) delete nextSelected[id];
      relatedSelected = nextSelected;
      app.toast({
        title: t('related.queued', { ok, failed: failed.length }),
        variant: failed.length ? 'warning' : 'success'
      });
    } catch (err) {
      relatedError = t('related.error', { reason: localizeError(err) });
    } finally {
      relatedArchiving = false;
    }
  }

  // ---------------- Mute / route ----------------
  function muteRuleInput(): import('$lib/api').RuleInput | null {
    if (!detail) return null;
    const base: import('$lib/api').RuleInput = {
      enabled: true,
      mailboxId: detail.message.mailboxId,
      action: 'mute'
    };
    if (listId) base.matchListIds = [listId];
    else base.matchFromAddresses = [detail.message.fromAddress];
    return base;
  }

  async function openMute() {
    if (!detail) return;
    muteOpen = true;
    mutePreview = null;
    muteError = '';
    muteSavedRule = null;
    muteSaving = false;
    muteRuleCount = 0;
    muteLoading = true;
    const input = muteRuleInput();
    if (!input) return;
    try {
      const [rulesRes, preview] = await Promise.all([
        api.notifications.rules().catch(() => ({ rules: [] as Rule[] })),
        api.notifications.previewRule({
          rule: input,
          event: {
            mailboxId: detail.message.mailboxId,
            from: detail.message.fromAddress,
            listId: listId || undefined,
            subject: detail.message.subject,
            receivedAt: detail.message.receivedAt,
            unread: true
          }
        })
      ]);
      muteRuleCount = rulesRes.rules?.length || 0;
      mutePreview = preview;
    } catch (err) {
      muteError = t('mute.previewFailed', { reason: localizeError(err) });
    } finally {
      muteLoading = false;
    }
  }

  async function runMutePreview() {
    if (!detail || muteLoading) return;
    muteLoading = true;
    muteError = '';
    const input = muteRuleInput();
    try {
      const preview = await api.notifications.previewRule({
        rule: input!,
        event: {
          mailboxId: detail.message.mailboxId,
          from: detail.message.fromAddress,
          listId: listId || undefined,
          subject: detail.message.subject,
          receivedAt: detail.message.receivedAt,
          unread: true
        }
      });
      mutePreview = preview;
    } catch (err) {
      muteError = t('mute.previewFailed', { reason: localizeError(err) });
    } finally {
      muteLoading = false;
    }
  }

  async function saveMuteRule() {
    if (!detail || !mutePreview || muteSaving || muteSavedRule) return;
    const input = muteRuleInput();
    if (!input) return;
    muteSaving = true;
    muteError = '';
    try {
      const rule = await api.notifications.createRule(input);
      muteSavedRule = rule;
      app.toast({ title: t('mute.saved'), variant: 'success' });
    } catch (err) {
      muteError = t('mute.saveFailed', { reason: localizeError(err) });
    } finally {
      muteSaving = false;
    }
  }

  async function undoMuteRule() {
    if (!muteSavedRule || muteUndoing) return;
    muteUndoing = true;
    try {
      await api.notifications.deleteRule(muteSavedRule.id);
      muteSavedRule = null;
      app.toast({ title: t('mute.undone'), variant: 'success' });
    } catch (err) {
      muteError = t('mute.undoFailed', { reason: localizeError(err) });
    } finally {
      muteUndoing = false;
    }
  }

  function muteDecisionText(decision: string): string {
    if (decision === 'mute') return t('mute.decisionMute');
    if (decision === 'notify') return t('mute.decisionNotify');
    return t('mute.decisionNone');
  }

  function overrideRuleText(rule: Rule | { id?: string; position?: number; action?: string } | null | undefined): string {
    if (!rule) return '';
    const pos = 'position' in rule && rule.position ? `#${rule.position}` : '';
    const action = 'action' in rule && rule.action === 'mute' ? t('settings.routing.decisionMute') : ('action' in rule && rule.action === 'notify' ? t('settings.routing.decisionNotify') : '');
    return `${pos} ${action}`.trim() || ('id' in rule && rule.id ? rule.id : '—');
  }

  // ---------------- Receipts ----------------
  function openReceipt() {
    if (!detail) return;
    receiptError = '';
    receiptResult = null;
    receiptOpen = true;
  }

  async function decideReceipt(decision: 'send' | 'decline') {
    if (!detail || receiptBusy) return;
    receiptBusy = true;
    receiptError = '';
    const id = detail.message.id;
    try {
      const res = await api.receipts.decide(id, decision);
      if (!isActiveMessage(id)) return;
      receiptResult = res;
      if (decision === 'decline') {
        app.toast({ title: t('receipt.declined'), duration: 2400 });
        receiptOpen = false;
        return;
      }
      if (res.status === 'sent') {
        updateReceiptState(true);
        app.toast({ title: t('receipt.sent'), variant: 'success' });
      } else if (res.status === 'already_sent') {
        updateReceiptState(true);
        app.toast({ title: t('receipt.alreadySent'), variant: 'warning' });
      }
    } catch (err) {
      if (isActiveMessage(id)) receiptResult = { status: 'failed', detail: localizeError(err) };
    } finally {
      receiptBusy = false;
      rearmDeferredDetailWork();
    }
  }

  function updateReceiptState(alreadySent: boolean) {
    if (!detail) return;
    const r = detail.viewer.shortcuts.receipt;
    detail = {
      ...detail,
      viewer: {
        ...detail.viewer,
        shortcuts: {
          ...detail.viewer.shortcuts,
          receipt: { ...r, alreadySent, canSend: alreadySent ? false : r.canSend }
        }
      }
    };
  }

  function receiptStatusText(status: string): string {
    switch (status) {
      case 'sent': return t('receipt.sent');
      case 'declined': return t('receipt.declined');
      case 'already_sent': return t('receipt.alreadySent');
      case 'suppressed': return t('receipt.suppressed', { reason: receiptResult?.detail || '' });
      case 'failed': return t('receipt.failed', { reason: receiptResult?.detail || t('error.generic') });
      case 'unknown': return t('receipt.unknown');
      default: return status;
    }
  }

  // ---------------- More menu ----------------
  const moreItems = $derived.by<MenuItem[]>(() => {
    if (!detail) return [];
    const items: MenuItem[] = [];
    items.push({
      label: t('reader.replyAll'),
      icon: ReplyAll,
      disabled: Boolean(draftBusy),
      onSelect: () => { startDraft('reply_all'); }
    });
    items.push({
      label: t('reader.forward'),
      icon: Forward,
      disabled: Boolean(draftBusy),
      onSelect: () => { startDraft('forward'); }
    });
    items.push({ label: '', separatorBefore: true });
    if (senderActionsVisible) {
      items.push({
        label: t('related.title'),
        icon: Search,
        disabled: !caps.search,
        hint: !caps.search ? t('reader.unsupported.related') : t('related.byList'),
        onSelect: () => { void openRelated(); }
      });
      items.push({
        label: t('mute.action'),
        icon: BellOff,
        hint: t('mute.targetList', { value: detail?.message.listId || detail?.message.fromAddress || '—' }),
        onSelect: () => { void openMute(); }
      });
      items.push({ label: '', separatorBefore: true });
    }
    items.push({ label: t('reader.inspectHeaders'), icon: Code2, onSelect: () => { headersOpen = true; } });
    items.push({
      label: t('reader.copySender'),
      icon: Copy,
      disabled: !fromAddress,
      hint: !fromAddress ? t('reader.senderUnavailable') : detail.message.fromAddress,
      onSelect: () => { void copyLabeled(fromAddress, t('reader.copySender')); }
    });
    items.push({
      label: t('reader.copyMessageId'),
      icon: Copy,
      disabled: !messageIdHeader,
      hint: !messageIdHeader ? t('reader.messageIdUnavailable') : messageIdHeader,
      onSelect: () => { void copyLabeled(messageIdHeader, t('reader.copyMessageId')); }
    });
    items.push({
      label: t('reader.downloadEml'),
      icon: Download,
      disabled: !canDownloadEml || actionBusy === 'eml',
      hint: !canDownloadEml ? t('reader.unsupported.raw') : '',
      onSelect: () => { void downloadEml(); }
    });
    if (receipt && receipt.requested && eff.receiptPolicy === 'ask' && !junkBlocked) {
      items.push({
        label: t('receipt.action'),
        icon: Receipt,
        disabled: receipt.alreadySent || !receipt.canSend || !caps.readReceipts,
        hint: receipt.alreadySent
          ? t('receipt.alreadySent')
          : !caps.readReceipts
            ? t('receipt.unavailable')
            : !receipt.canSend
              ? t('receipt.suppressed', { reason: receipt.suppressedReason || t('receipt.policyNever') })
              : '',
        onSelect: () => openReceipt()
      });
    }
    return items;
  });

  const inspectText = $derived.by(() => {
    if (!detail) return '';
    return detail.viewer.headers.map((h) => `${h.name}: ${h.value}`).join('\n');
  });

  // ---------------- Iframe rendering ----------------
  function buildFrameDoc(raw: string, mode: Mode): string {
    if (!raw) return '';
    const isSimplified = mode === 'simplified';
    const config: Parameters<typeof DOMPurify.sanitize>[1] = {
      ALLOWED_TAGS: [
        'a', 'b', 'strong', 'i', 'em', 'u', 's', 'strike', 'del', 'ins', 'sub', 'sup', 'small', 'big',
        'p', 'div', 'span', 'br', 'hr', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6', 'ul', 'ol', 'li', 'dl', 'dt', 'dd',
        'blockquote', 'pre', 'code', 'table', 'thead', 'tbody', 'tfoot', 'tr', 'th', 'td', 'caption', 'colgroup', 'col',
        'img', 'figure', 'figcaption', 'center', 'font'
      ],
      ALLOWED_ATTR: [
        'style', 'class', 'title', 'dir', 'lang', 'align', 'valign', 'width', 'height', 'colspan', 'rowspan',
        'cellpadding', 'cellspacing', 'border', 'bgcolor', 'color', 'face', 'size', 'alt', 'src', 'data-mail-image-id',
        'data-mail-link-id', 'start', 'hspace', 'vspace', 'clear', 'nowrap', 'noshade'
      ],
      ALLOW_DATA_ATTR: true,
      FORBID_TAGS: ['script', 'style', 'iframe', 'frame', 'frameset', 'object', 'embed', 'form', 'input', 'button', 'select', 'option', 'textarea', 'link', 'meta', 'base', 'svg', 'math', 'video', 'audio', 'source', 'canvas', 'template', 'noscript'],
      FORBID_ATTR: ['srcset', 'sizes', 'poster', 'background', 'onerror', 'onload', 'onclick', 'srcdoc', 'formaction', 'ping']
    };
    if (isSimplified) {
      config.FORBID_TAGS = [...(config.FORBID_TAGS as string[]), 'img', 'font', 'center'];
      config.FORBID_ATTR = [...(config.FORBID_ATTR as string[]), 'style', 'class', 'bgcolor', 'background', 'width', 'height'];
    }
    const clean = DOMPurify.sanitize(raw, config) as string;
    // Simplified HTML has no sender styling, so it follows the app theme.
    // Full HTML keeps the sender's palette and therefore always uses a light
    // canvas and dark default text; applying a dark-theme foreground would
    // make unstyled text invisible on white mail backgrounds.
    const dark = isSimplified && app.isDark;
    const background = dark ? 'oklch(14% 0 0)' : '#ffffff';
    const colorScheme = dark ? 'dark' : 'light';
    const fg = dark ? '#e8e8e8' : '#1a1a1a';
    const muted = dark ? '#a3a3a3' : '#6b6b6b';
    const border = dark ? '#3a3a3a' : '#d8d8d8';
    const box = dark ? '#242424' : '#f3f3f3';
    const link = dark ? '#c7c7c7' : '#1a1a1a';
    const quote = dark ? '#8d8d8d' : '#5b5b5b';
    const csp = "default-src 'none'; img-src data: blob:; style-src 'unsafe-inline'; font-src 'none'; media-src 'none'; frame-src 'none'; connect-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'";
    return `<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="${csp}"><meta name="referrer" content="no-referrer"><meta name="viewport" content="width=device-width, initial-scale=1"><style>
html,body{margin:0;padding:0;background:${background};color-scheme:${colorScheme};}
body{font-family:ui-sans-serif,system-ui,-apple-system,"Segoe UI",Roboto,"Noto Sans SC",sans-serif;font-size:${app.densityPref === 'compact' ? '87.5%' : '100%'};line-height:1.6;color:${fg};overflow-wrap:break-word;padding:2px 2px 10px;}
p{margin:0 0 .75em;}
a[data-mail-link-id]{color:inherit;text-decoration:underline;text-underline-offset:2px;cursor:pointer;}
a[data-mail-link-id]:focus-visible{outline:2px solid ${link};outline-offset:2px;}
a[data-unsubscribe-highlight="true"]{outline:2px solid #2563eb !important;outline-offset:2px;border-radius:2px;}
blockquote{margin:.6em 0;padding-left:.8em;border-left:2px solid ${border};color:${quote};}
ul,ol{margin:.5em 0;padding-left:1.5em;}
table{max-width:100%;}
img{max-width:100%;height:auto;}
img[data-mail-image-id]{display:inline-block;min-width:96px;min-height:36px;box-sizing:border-box;border:1px dashed ${border};border-radius:4px;background:${box};color:${muted};font-size:12px;line-height:1.4;padding:6px 8px;vertical-align:middle;}
img[data-mail-image-id][src]{min-width:0;min-height:0;border:0;background:transparent;padding:0;}
img[data-load-failed="true"]{border-style:dashed;border-color:#b45309;}
pre{white-space:pre-wrap;background:${box};padding:8px;border-radius:6px;font-family:ui-monospace,monospace;font-size:.875em;}
h1,h2,h3{line-height:1.25;margin:.8em 0 .4em;}
h1{font-size:1.35em;}h2{font-size:1.2em;}h3{font-size:1.05em;}
hr{border:0;border-top:1px solid ${border};margin:1em 0;}
</style></head><body>${clean}</body></html>`;
  }

  const activeHtml = $derived.by(() => {
    if (!detail) return '';
    if (contentMode === 'html') return detail.viewer.html || '';
    if (contentMode === 'simplified') return detail.viewer.simplifiedHtml || '';
    return '';
  });
  const frameDoc = $derived(contentMode === 'text' || !detail ? '' : buildFrameDoc(activeHtml, contentMode));

  function resizeFrame() {
    const doc = frame?.contentDocument;
    if (!doc) return;
    const h = Math.max(
      doc.body?.scrollHeight || 0,
      doc.documentElement?.scrollHeight || 0,
      160
    );
    const next = Math.min(Math.max(h + 6, 160), 30000);
    if (next !== frameHeight) frameHeight = next;
  }

  function scheduleResizeFrame() {
    if (resizeFrameHandle !== null) return;
    resizeFrameHandle = requestAnimationFrame(() => {
      resizeFrameHandle = null;
      resizeFrame();
    });
  }

  async function fetchRemoteImage(
    messageId: string,
    rawUrl: string,
    imageId: string | number | undefined,
    cached: boolean | undefined,
    signal: AbortSignal
  ): Promise<string> {
    if (signal.aborted) throw new DOMException('Aborted', 'AbortError');
    let blob: Blob;
    if (cached && imageId !== undefined) {
      blob = await api.messages.remoteImage(messageId, imageId, signal);
    } else {
      if (!/^https:\/\//i.test(rawUrl)) throw new Error('https_required');
      const res = await fetch(rawUrl, {
        credentials: 'omit',
        referrerPolicy: 'no-referrer',
        redirect: 'error',
        mode: 'cors',
        signal
      });
      if (!res.ok) throw new Error(`http_${res.status}`);
      blob = await res.blob();
    }
    if (signal.aborted) throw new DOMException('Aborted', 'AbortError');
    const ct = (blob.type || '').split(';')[0].trim().toLowerCase().replace('image/jpg', 'image/jpeg');
    if (!['image/png', 'image/jpeg', 'image/gif', 'image/webp'].includes(ct)) {
      throw new Error('content_type');
    }
    return URL.createObjectURL(blob);
  }

  async function onFrameLoad() {
    const iframe = frame;
    const doc = iframe?.contentDocument;
    if (!iframe || !doc || destroyed) return;
    revokeFrameBlobs();
    bodyObserver = null;

    // Secure link navigation: anchors carry only opaque ids, never hrefs.
    const anchors = Array.from(doc.querySelectorAll('a[data-mail-link-id]')) as HTMLAnchorElement[];
    for (const a of anchors) {
      a.setAttribute('role', 'link');
      a.setAttribute('tabindex', '0');
      a.setAttribute('rel', 'noopener noreferrer');
    }
    const findLink = (target: EventTarget | null): import('$lib/api').ViewerLink | null => {
      // Event targets come from the iframe's JS realm, so parent-window
      // `instanceof Element` is always false. Duck-type across realms instead.
      const el = target as Element | null;
      if (!el || typeof el.closest !== 'function') return null;
      const a = el.closest('a[data-mail-link-id]');
      if (!a) return null;
      const id = a.getAttribute('data-mail-link-id') || '';
      return detail?.viewer.links.find((l) => String(l.id) === id) || null;
    };
    doc.onmouseover = (ev) => {
      const link = findLink(ev.target);
      if (link) showHovered(link);
    };
    doc.onmouseout = (ev) => {
      if (findLink(ev.target)) clearHoveredSoon();
    };
    doc.addEventListener('focusin', (ev: Event) => {
      const link = findLink(ev.target);
      if (link) showHovered(link);
    });
    doc.addEventListener('focusout', (ev: Event) => {
      if (findLink(ev.target)) clearHoveredSoon();
    });
    doc.onclick = (ev) => {
      const link = findLink(ev.target);
      if (!link) return;
      ev.preventDefault();
      requestOpenLink(link);
    };
    doc.onkeydown = (ev) => {
      if (ev.key !== 'Enter' && ev.key !== ' ') return;
      const link = findLink(ev.target);
      if (!link) return;
      ev.preventDefault();
      requestOpenLink(link);
    };
    (iframe as unknown as { _touchHandler?: (ev: TouchEvent) => void })._touchHandler = (ev: TouchEvent) => {
      const link = findLink(ev.target);
      if (link) showHovered(link);
    };
    doc.addEventListener('touchstart', (iframe as unknown as { _touchHandler?: (ev: TouchEvent) => void })._touchHandler as EventListener, { passive: true });

    if (contentMode === 'html' && detail) {
      const messageId = detail.message.id;
      const images = detail.viewer.remote.images || [];
      const imageById = new Map(images.map((x) => [String(x.id), x]));
      const imgEls = Array.from(doc.querySelectorAll('img[data-mail-image-id]')) as HTMLImageElement[];
      const jobs = new Map<string, { remote: RemoteImage; elements: HTMLImageElement[] }>();
      for (const img of imgEls) {
        img.removeAttribute('src');
        const imageId = img.getAttribute('data-mail-image-id') || '';
        const remote = imageById.get(imageId);
        if (!remote || remote.blocked || !remote.url) {
          img.setAttribute('data-blocked', 'true');
          continue;
        }
        // Duplicate image IDs (cached API) or URLs share one fetch job.
        const key = remote.cached ? `id:${messageId}:${remote.id}` : `url:${remote.url}`;
        let job = jobs.get(key);
        if (!job) {
          job = { remote, elements: [] };
          jobs.set(key, job);
        }
        job.elements.push(img);
      }
      const list = Array.from(jobs.values());
      const gen = frameImageGen;
      const frameController = new AbortController();
      frameImageAbort = frameController;
      let next = 0;
      const worker = async () => {
        while (!frameController.signal.aborted && gen === frameImageGen && !destroyed &&
          frame === iframe && iframe.isConnected) {
          const job = list[next++];
          if (!job) return;
          // Each deduplicated job owns its controller. Aborting the frame
          // cancels every active job; one job's failure or cancellation never
          // aborts the other jobs in the same frame.
          const controller = new AbortController();
          const abortJob = () => controller.abort();
          if (frameController.signal.aborted) controller.abort();
          else frameController.signal.addEventListener('abort', abortJob, { once: true });
          try {
            const blobUrl = await fetchRemoteImage(
              messageId, job.remote.url!, job.remote.id, job.remote.cached, controller.signal
            );
            if (gen !== frameImageGen || controller.signal.aborted || destroyed ||
              frame !== iframe || !iframe.isConnected || !iframe.contentDocument) {
              try { URL.revokeObjectURL(blobUrl); } catch { /* ignore */ }
              return;
            }
            frameBlobUrls.push(blobUrl);
            for (const el of job.elements) {
              if (!el.isConnected) continue;
              el.removeAttribute('data-blocked');
              el.removeAttribute('data-load-failed');
              el.src = blobUrl;
            }
            scheduleResizeFrame();
          } catch {
            if (gen !== frameImageGen || frameController.signal.aborted || controller.signal.aborted ||
              destroyed || frame !== iframe) return;
            for (const el of job.elements) {
              if (!el.isConnected) continue;
              el.removeAttribute('src');
              el.setAttribute('data-load-failed', 'true');
              el.setAttribute('data-blocked', 'true');
            }
            scheduleResizeFrame();
          } finally {
            frameController.signal.removeEventListener('abort', abortJob);
            controller.abort();
          }
        }
      };
      // Bounded pool: fetch only images the server currently permits, with at
      // most IMAGE_FETCH_CONCURRENCY requests in flight per frame.
      void Promise.all(
        Array.from({ length: Math.min(IMAGE_FETCH_CONCURRENCY, list.length) }, worker)
      ).catch(() => {}).finally(() => {
        if (frameImageAbort === frameController) frameImageAbort = null;
      });
    }

    resizeFrame();
    if (typeof ResizeObserver !== 'undefined' && doc.body) {
      bodyObserver = new ResizeObserver(() => scheduleResizeFrame());
      try { bodyObserver.observe(doc.body); } catch { /* ignore */ }
    }
    if (unsubOpen) highlightUnsubscribeHints();
    setTimeout(scheduleResizeFrame, 60);
  }

  // Keep frame height adjusted on viewport changes.
  $effect(() => {
    const onResize = () => scheduleResizeFrame();
    window.addEventListener('resize', onResize);
    return () => window.removeEventListener('resize', onResize);
  });

  // When mode changes, clean blob URLs after frame reloads.
  $effect(() => {
    const _mode = contentMode;
    const _doc = frameDoc;
    hoveredLink = null;
    if (hoverTimer) clearTimeout(hoverTimer);
    void _mode;
    void _doc;
  });

  function openRelatedMessage(id: string) {
    relatedOpen = false;
    onchanged?.({ id, op: 'open' });
  }
</script>

<div class="flex h-full min-h-0 flex-1 flex-col bg-background">
  {#if loading}
    <div class="flex flex-col gap-3 p-4" aria-label={t('reader.loading')}>
      <div class="flex items-center gap-2 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('reader.loading')}</div>
      <Skeleton className="h-5 w-2/3" />
      <Skeleton className="h-4 w-1/3" />
      <Skeleton className="h-24 w-full" />
      <Skeleton className="h-4 w-5/6" />
      <Skeleton className="h-4 w-4/6" />
    </div>
  {:else if loadError}
    <div class="empty-state flex-1">
      <span class="empty-icon"><CircleAlert class="size-5" aria-hidden="true" /></span>
      <p class="empty-title">{t('reader.loadError')}</p>
      <p class="empty-sub">{loadError}</p>
      <div class="mt-3 flex gap-2">
        {#if showBack}<Button variant="outline" onclick={() => onback?.()}><ArrowLeft class="size-4" aria-hidden="true" /> {t('reader.back')}</Button>{/if}
        <Button variant="outline" onclick={() => { if (messageId) void loadDetail(messageId); }}>{t('reader.retry')}</Button>
      </div>
    </div>
  {:else if !detail}
    <div class="empty-state flex-1">
      <span class="empty-icon"><MailOpen class="size-5" aria-hidden="true" /></span>
      <p class="empty-title">{t('reader.noSelectionTitle')}</p>
    </div>
  {:else}
    <!-- Toolbar -->
    <div class="pane-head reader-head">
      {#if showBack}
        <IconButton label={t('reader.back')} className="reader-back" size="sm" onclick={() => onback?.()}>
          <ArrowLeft class="size-4" aria-hidden="true" />
        </IconButton>
      {/if}
      <div class="reader-actions">
        <IconButton
          label={actionLabel('reader.archive', caps.archive, 'reader.unsupported.archive')}
          size="sm"
          disabled={!caps.archive || Boolean(actionBusy)}
          onclick={() => mutateOne('archive')}
        >
          <Archive class="size-4" aria-hidden="true" />
        </IconButton>
        <IconButton
          label={actionLabel('reader.moveTo', caps.move || caps.labels, caps.move ? 'reader.unsupported.labels' : 'reader.unsupported.move')}
          size="sm"
          disabled={!(caps.move || caps.labels) || Boolean(actionBusy)}
          onclick={openMoveDialog}
        >
          <FolderInput class="size-4" aria-hidden="true" />
        </IconButton>
        <IconButton
          label={detail.message.junk
            ? actionLabel('actions.notJunk', Boolean(caps.junk), 'error.unsupported')
            : actionLabel('actions.markJunk', Boolean(caps.junk), 'error.unsupported')}
          size="sm"
          disabled={!caps.junk || Boolean(actionBusy)}
          onclick={() => mutateOne(detail?.message.junk ? 'not_junk' : 'junk')}
        >
          {#if detail.message.junk}
            <ShieldCheck class="size-4" aria-hidden="true" />
          {:else}
            <ShieldX class="size-4" aria-hidden="true" />
          {/if}
        </IconButton>
        <IconButton
          label={actionLabel('reader.trash', caps.trash, 'reader.unsupported.trash')}
          size="sm"
          disabled={!caps.trash || Boolean(actionBusy)}
          onclick={() => { trashConfirm = true; }}
        >
          <Trash2 class="size-4" aria-hidden="true" />
        </IconButton>
        <span class="mx-0.5 h-4 w-px bg-border" aria-hidden="true"></span>
        <IconButton
          label={detail.message.unread
            ? actionLabel('reader.markRead', caps.flags, 'reader.unsupported.flags')
            : actionLabel('reader.markUnread', caps.flags, 'reader.unsupported.flags')}
          size="sm"
          disabled={!caps.flags || Boolean(actionBusy)}
          onclick={() => mutateOne(detail?.message.unread ? 'read' : 'unread')}
        >
          {#if detail.message.unread}<MailOpen class="size-4" aria-hidden="true" />{:else}<Mail class="size-4" aria-hidden="true" />{/if}
        </IconButton>
        <IconButton
          label={detail.message.flagged
            ? actionLabel('reader.unflag', caps.flags, 'reader.unsupported.flags')
            : actionLabel('reader.flag', caps.flags, 'reader.unsupported.flags')}
          size="sm"
          disabled={!caps.flags || Boolean(actionBusy)}
          active={detail?.message.flagged}
          onclick={() => mutateOne(detail?.message.flagged ? 'unflag' : 'flag')}
        >
          <Star class={detail.message.flagged ? 'size-4 fill-current' : 'size-4'} aria-hidden="true" />
        </IconButton>
      </div>
      <span class="head-spacer"></span>
      <div class="reader-actions">
        <IconButton label={t('reader.reply')} size="sm" disabled={Boolean(draftBusy)} onclick={() => startDraft('reply')}>
          {#if draftBusy === 'reply'}
            <LoaderCircle class="size-4 animate-spin" aria-hidden="true" />
          {:else}
            <Reply class="size-4" aria-hidden="true" />
          {/if}
        </IconButton>
        <IconButton label={t('reader.replyAll')} size="sm" className="reader-action-secondary" disabled={Boolean(draftBusy)} onclick={() => startDraft('reply_all')}>
          {#if draftBusy === 'reply_all'}
            <LoaderCircle class="size-4 animate-spin" aria-hidden="true" />
          {:else}
            <ReplyAll class="size-4" aria-hidden="true" />
          {/if}
        </IconButton>
        <IconButton label={t('reader.forward')} size="sm" className="reader-action-secondary" disabled={Boolean(draftBusy)} onclick={() => startDraft('forward')}>
          {#if draftBusy === 'forward'}
            <LoaderCircle class="size-4 animate-spin" aria-hidden="true" />
          {:else}
            <Forward class="size-4" aria-hidden="true" />
          {/if}
        </IconButton>
        <DropdownMenu items={moreItems} triggerLabel={t('reader.moreActions')} triggerTitle={t('reader.moreActions')} triggerClass="icon-btn icon-btn-sm">
          {#snippet trigger()}<MoreHorizontal class="size-4" aria-hidden="true" />{/snippet}
        </DropdownMenu>
      </div>
    </div>

    <!-- Scrollable message content -->
    <ScrollArea className="min-h-0 flex-1" viewportClass="reader-scroll" bind:viewport={contentViewport}>
      <article class={cn('reader-article', articleEnter && 'reader-content-enter')}>
        <div class="reader-meta">
          <span class="avatar" aria-hidden="true">{(detail.message.fromName || detail.message.fromAddress || '?').slice(0, 1).toUpperCase()}</span>
          <div class="sender-block">
            <div class="sender-line">
              <span class="sender-name">{detail.message.fromName || detail.message.fromAddress}</span>
              {#if detail.message.fromAddress && senderSearchUrl}
                <button
                  type="button"
                  class="sender-address cursor-pointer rounded-sm bg-transparent p-0 text-left underline decoration-muted-foreground/70 underline-offset-2 hover:text-foreground hover:decoration-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
                  title={t('reader.filterSender', { address: detail.message.fromAddress })}
                  aria-label={t('reader.filterSender', { address: detail.message.fromAddress })}
                  onclick={() => { if (senderSearchUrl) router.navigate(senderSearchUrl); }}
                >&lt;{detail.message.fromAddress}&gt;</button>
              {:else}
                <span class="sender-address">&lt;{detail.message.fromAddress}&gt;</span>
              {/if}
            </div>
            <div class="recipient-line">{recipientLine}</div>
          </div>
          <time class="message-time" title={displayDateTitle}>{displayDate}</time>
        </div>

        <h2 class="reader-subject">{detail.message.subject || t('list.noSubject')}</h2>

        <div class="mb-4 flex flex-wrap items-center gap-2">
          {#if unsubVisible}
            <Button variant="outline" size="sm" onclick={openUnsubscribe}>
              <BellOff class="size-3.5" aria-hidden="true" /> {t('unsub.button')}
            </Button>
          {/if}
          {#if codeAvailable && detail.viewer.shortcuts.copyCode.code}
            <span class="inline-flex items-center gap-1 rounded-[var(--radius-sm)] border border-border bg-muted/50 py-0.5 pl-2 pr-0.5 text-xs">
              <span class="text-muted-foreground">{t('code.detected')}:</span>
              <code class="font-mono font-semibold tracking-wide">{detail.viewer.shortcuts.copyCode.code}</code>
              <IconButton label={t('code.copyAria', { code: detail.viewer.shortcuts.copyCode.code })} size="sm" onclick={copyCode}>
                <Copy class="size-3.5" aria-hidden="true" />
              </IconButton>
            </span>
          {/if}
          {#if receiptButtonVisible}
            <Button variant="outline" size="sm" onclick={openReceipt}>
              <Receipt class="size-3.5" aria-hidden="true" /> {t('receipt.action')}
            </Button>
          {/if}
          {#if summaryActionVisible}
            <Button
              variant="outline"
              size="sm"
              disabled={summaryBusy}
              onclick={() => { void startSummaryFromToolbar(); }}
            >
              {#if summaryBusy}
                <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('summary.generating')}
              {:else}
                <Sparkles class="size-3.5" aria-hidden="true" /> {t('summary.action')}
              {/if}
            </Button>
          {/if}
          {#if replyToDiffers && detail.message.replyTo}
            <Badge variant="warning" className="h-auto whitespace-normal py-1 text-left">
              <Info class="size-3 shrink-0" aria-hidden="true" /> {t('reader.replyToNotice', { address: detail.message.replyTo })}
            </Badge>
          {/if}
          <div class="ml-auto">
            <Tabs bind:value={contentMode} items={modeItems} ariaLabel={t('reader.modeAria')} />
          </div>
        </div>

        <div class="flex min-w-0 flex-col gap-3">
        {#if detail.message.junk || detail.message.phishing || detail.viewer.remoteContentDisabledReason}
          <Banner variant="warning">
            {#snippet icon()}<ShieldAlert class="size-4" aria-hidden="true" />{/snippet}
            <div class="min-w-0">
              <p class="font-semibold">{t('reader.junkNoticeTitle')}</p>
              <p class="mt-0.5">{detail.message.phishing ? t('reader.junkNoticeBodyPhishing') : t('reader.junkNoticeBody')}</p>
              {#if detail.viewer.remoteContentDisabledReason}
                <p class="mt-0.5 opacity-90">{reasonText(detail.viewer.remoteContentDisabledReason)}</p>
              {/if}
            </div>
          </Banner>
        {:else if remoteHasBlocked && contentMode !== 'html'}
          <Banner>
            {#snippet icon()}<ImageOff class="size-4" aria-hidden="true" />{/snippet}
            <div class="min-w-0 flex-1">
              <p class="font-medium">{t('remote.blockedTitle')} · {t('remote.blockedSites', { sites: remoteBlockedSites.length, resources: remoteBlockedSites.reduce((n, s) => n + s.count, 0) })}</p>
              <p class="mt-0.5 text-muted-foreground">{t('remote.readOnlyMode')}</p>
            </div>
          </Banner>
        {:else if remoteHasBlocked && contentMode === 'html'}
          <div class="rounded-lg border border-border bg-muted/45" role="status" aria-label={t('remote.blockedTitle')}>
            <button
              type="button"
              class="flex w-full items-center gap-2 rounded-lg px-2.5 py-2 text-left hover:bg-accent/50 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
              aria-expanded={remoteNoticeOpen}
              aria-controls={remoteNoticeRegionId}
              onclick={() => (remoteNoticeOpen = !remoteNoticeOpen)}
            >
              <ImageOff class="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
              <span class="min-w-0 flex-1 text-xs font-semibold">
                {t('remote.blockedTitle')} <span class="font-normal text-muted-foreground">· {t('remote.blockedSites', { sites: remoteBlockedSites.length, resources: remoteBlockedSites.reduce((n, s) => n + s.count, 0) })}</span>
              </span>
              <ChevronDown class={cn('size-4 shrink-0 text-muted-foreground transition-transform', !remoteNoticeOpen && '-rotate-90')} aria-hidden="true" />
            </button>
            <div id={remoteNoticeRegionId} class="border-t border-border p-2.5" hidden={!remoteNoticeOpen}>
            <div class="flex flex-col gap-2 sm:flex-row sm:items-start">
              <div class="flex min-w-0 flex-1 items-start gap-2">
                <div class="min-w-0 flex-1">
                  <p class="text-xs leading-relaxed text-muted-foreground">{t('remote.noticeWarning')}</p>
                </div>
              </div>
              <div class="flex flex-wrap items-center gap-1.5">
                {#if eligibleSites.length > 0}
                  <Button variant="secondary" size="sm" disabled={Boolean(actionBusy)} onclick={loadAllEligible}>
                    {actionBusy === 'all-sites' ? t('remote.loading') : t('remote.loadAllEligible')}
                  </Button>
                {/if}
                <Button variant="ghost" size="sm" onclick={() => router.navigate('/settings/reading?focus=privacy')}>
                  <ShieldCheck class="size-3.5" aria-hidden="true" /> {t('remote.manageExceptions')}
                </Button>
              </div>
            </div>
            {#if remoteBlockedSites.length > 0}
              <ul class="mt-2 flex flex-col gap-1.5">
                {#each remoteBlockedSites as site (site.origin)}
                  {@const siteReasons = (site.reasons || []).filter((r) => r.toLowerCase() !== 'policy_block')}
                  <li class="rounded-[var(--radius-sm)] border border-border bg-background/80 px-2.5 py-2">
                    <div class="flex flex-col gap-2 sm:flex-row sm:items-start">
                      <div class="min-w-0 flex-1">
                        <div class="flex flex-wrap items-center gap-1.5">
                          <span class="truncate font-mono text-xs font-medium">{site.host}</span>
                          <Badge variant="outline">{t('remote.siteCount', { count: site.count })}</Badge>
                          <Badge variant={site.oneTimeGranted || site.decision === 'allow' ? 'success' : 'muted'}>
                            {siteDecisionText(site)}
                          </Badge>
                          {#if !site.eligible}<Badge variant="warning">{t('remote.siteIneligible')}</Badge>{/if}
                        </div>
                        {#if siteReasons.length}
                          <p class="mt-1 break-words text-xs leading-snug text-muted-foreground">
                            {t('remote.siteReason', { reason: siteReasons.map(reasonText).join(' · ') })}
                          </p>
                        {/if}
                      </div>
                      <div class="flex flex-wrap items-center gap-1">
                        {#if contentMode === 'html' && !junkBlocked}
                          <Button
                            variant="outline"
                            size="sm"
                            disabled={!site.eligible || Boolean(actionBusy) || site.oneTimeGranted}
                            title={!site.eligible ? t('remote.siteReason', { reason: (site.reasons || []).map(reasonText).join(' · ') || t('remote.reasonIneligible') }) : ''}
                            onclick={() => loadOnce(site.origin)}
                          >
                            {actionBusy === `site:${site.origin}` ? t('remote.loading') : site.oneTimeGranted ? t('remote.siteOneTime') : t('remote.loadOnce')}
                          </Button>
                          <Button variant="ghost" size="sm" onclick={() => openRuleDialog('allow', 'resource_origin', site.origin)}>{t('remote.alwaysAllow')}</Button>
                          <Button variant="ghost" size="sm" onclick={() => openRuleDialog('block', 'resource_origin', site.origin)}>{t('remote.alwaysBlock')}</Button>
                        {/if}
                      </div>
                    </div>
                  </li>
                {/each}
              </ul>
            {/if}
            </div>
          </div>
        {/if}

        {#if eff.showSummaryAction}
          <SummaryCard messageId={detail.message.id} />
        {/if}

        {#if contentMode === 'text'}
          <pre class="mail-prose whitespace-pre-wrap break-words font-sans leading-relaxed">{detail.viewer.plainText || ''}</pre>
        {:else if frameDoc}
          <iframe
            bind:this={frame}
            class="reader-frame"
            title={t('reader.contentFrameLabel')}
            sandbox="allow-same-origin"
            referrerpolicy="no-referrer"
            srcdoc={frameDoc}
            onload={onFrameLoad}
            style={`height:${frameHeight}px`}
          ></iframe>
        {/if}

        {#if detail.viewer.attachments.filter((a) => !a.inline).length > 0}
          <div class="mt-1 rounded-lg border border-border bg-muted/30 p-2.5">
            <p class="mb-1.5 flex items-center gap-1.5 text-xs font-semibold"><Paperclip class="size-3.5" aria-hidden="true" /> {t('reader.attachmentsTitle')} <span class="font-normal text-muted-foreground">· {t('reader.attachmentsCount', { count: detail.viewer.attachments.filter((a) => !a.inline).length })}</span></p>
            <ul class="flex flex-wrap gap-1.5">
              {#each detail.viewer.attachments.filter((a) => !a.inline) as att (att.partId)}
                <li>
                  <button
                    type="button"
                    class="inline-flex max-w-full items-center gap-1.5 rounded-md border border-border bg-background px-2 py-1 text-xs hover:bg-accent disabled:opacity-50"
                    disabled={attachmentBusy === att.partId}
                    aria-label={t('reader.downloadAttachment', { name: att.filename })}
                    onclick={() => downloadAttachment(att.partId, att.filename)}
                  >
                    <Paperclip class="size-3.5 shrink-0" aria-hidden="true" />
                    <span class="truncate">{att.filename}</span>
                    <span class="shrink-0 text-xs text-muted-foreground">{formatBytes(att.size)}</span>
                    {#if attachmentBusy === att.partId}
                      <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
                    {:else}
                      <Download class="size-3.5 shrink-0" aria-hidden="true" />
                    {/if}
                  </button>
                </li>
              {/each}
            </ul>
          </div>
        {/if}
        </div>
      </article>
    </ScrollArea>

    <!-- Link destination hover/focus status bar -->
    {#if hoveredLink}
      <div class="pointer-events-none absolute inset-x-0 bottom-0 z-10 px-2 pb-2">
        <div class="mx-auto flex max-w-2xl flex-wrap items-center gap-x-2 gap-y-1 rounded-md border border-border bg-popover/95 px-2.5 py-1.5 text-xs text-popover-foreground shadow-[var(--shadow-pop)] backdrop-blur">
          <Link2 class="size-3.5 shrink-0" aria-hidden="true" />
          <span class="min-w-0 truncate" title={hoveredLink.href}>{t('link.destinationFull', { url: hoveredLink.href })}</span>
          {#if hoveredLink.hostMismatch}<Badge variant="warning">{t('link.mismatchBadge')}</Badge>{/if}
          {#if hoveredLink.numericHost}<Badge variant="warning">{t('link.numericBadge')}</Badge>{/if}
          {#if hoveredLink.suspicious}<Badge variant="destructive">{t('link.suspiciousBadge')}</Badge>{/if}
        </div>
      </div>
    {/if}
  {/if}
</div>

<!-- Move / label dialog -->
<Dialog bind:open={moveOpen} title={t('reader.moveToTitle')} description={t('reader.moveToHint')} size="sm">
  {#if moveLoading}
    <div class="flex items-center gap-2 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('common.loading')}</div>
  {:else if moveError}
    <Banner variant="destructive">{moveError}</Banner>
  {:else if moveFolders.length === 0}
    <p class="text-xs text-muted-foreground">{t('reader.noDestinationFolders')}</p>
  {:else}
    <div class="flex flex-col gap-3">
      {#if caps.move}
        <div>
          <p class="mb-1 text-xs font-semibold">{t('reader.moveTo')}</p>
          <div class="grid max-h-56 gap-1 overflow-y-auto">
            {#each moveFolders as f (f.id)}
              <button type="button" class="flex items-center justify-between gap-2 rounded-md border border-border px-2.5 py-1.5 text-left text-xs hover:bg-accent disabled:opacity-50" disabled={Boolean(moveBusy)} onclick={() => doMove('move', f.id)}>
                <span class="truncate">{folderLabel(f)}</span>
                {#if moveBusy === f.id}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<FolderInput class="size-3.5 text-muted-foreground" aria-hidden="true" />{/if}
              </button>
            {/each}
          </div>
        </div>
      {/if}
      {#if caps.labels}
        <div>
          <p class="mb-1 text-xs font-semibold">{t('reader.addLabel')}</p>
          <div class="grid max-h-48 gap-1 overflow-y-auto">
            {#each moveFolders as f (f.id)}
              <button type="button" class="flex items-center justify-between gap-2 rounded-md border border-border px-2.5 py-1.5 text-left text-xs hover:bg-accent disabled:opacity-50" disabled={Boolean(moveBusy)} onclick={() => doMove('add_label', f.id)}>
                <span class="truncate">{folderLabel(f)}</span>
                {#if moveBusy === f.id}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<Tag class="size-3.5 text-muted-foreground" aria-hidden="true" />{/if}
              </button>
            {/each}
          </div>
        </div>
      {/if}
      {#if !caps.move && !caps.labels}
        <Banner>{t('reader.unsupportedAction', { action: t('reader.moveTo'), reason: caps.move ? t('reader.unsupported.labels') : t('reader.unsupported.move') })}</Banner>
      {/if}
    </div>
  {/if}
</Dialog>

<!-- Trash confirm -->
<AlertDialog bind:open={trashConfirm} title={t('reader.deleteConfirmTitle')} description={t('reader.deleteConfirmBody')} confirmLabel={t('reader.trash')} destructive pending={actionBusy === 'trash'} onConfirm={doTrash} />

<!-- Inspect headers -->
<Dialog bind:open={headersOpen} title={t('reader.headerInspectTitle')} description={t('reader.headerInspectNote')} size="lg">
  <pre class="max-h-[55vh] overflow-auto whitespace-pre-wrap break-all rounded-md border border-border bg-muted/50 p-3 font-mono text-xs leading-relaxed">{inspectText || t('reader.messageIdUnavailable')}</pre>
  <div class="mt-3 flex flex-wrap justify-end gap-2">
    <Button variant="outline" onclick={() => copyLabeled(inspectText, t('reader.inspectHeaders'))}><Copy class="size-3.5" aria-hidden="true" /> {t('reader.headerCopyAll')}</Button>
    <Button variant="secondary" onclick={() => { headersOpen = false; }}>{t('common.close')}</Button>
  </div>
</Dialog>

<!-- Link warning -->
<Dialog bind:open={linkDialog.open} title={t('link.warningTitle')} description={t('link.warningBody')} size="md" footer={undefined}>
  {#if linkDialog.link}
    <div class="flex flex-col gap-3">
      <div class="rounded-md border border-border bg-muted/40 p-2.5 text-xs">
        <p class="break-all font-mono">{linkDialog.link.href}</p>
        <div class="mt-2 flex flex-wrap gap-1.5">
          <Badge variant="outline">{t('link.displayHost', { host: linkDialog.link.displayHost })}</Badge>
          <Badge variant="outline">{t('link.actualHost', { host: linkDialog.link.actualHost })}</Badge>
        </div>
      </div>
      <ul class="flex flex-col gap-1 text-xs">
        {#each linkDialog.reasons as reason (reason)}
          <li class="flex items-start gap-1.5"><CircleAlert class="mt-0.5 size-3.5 shrink-0 text-warning-fg" aria-hidden="true" /><span>{reason}</span></li>
        {/each}
      </ul>
      <div class="flex flex-wrap justify-end gap-2">
        <Button variant="outline" onclick={copyLinkUrl}><Copy class="size-3.5" aria-hidden="true" /> {t('link.copyUrl')}</Button>
        <Button variant="ghost" onclick={() => { linkDialog.open = false; }}>{t('link.cancel')}</Button>
        <Button variant="primary" onclick={openLinkFromDialog}><ExternalLink class="size-3.5" aria-hidden="true" /> {t('link.openExternal')}</Button>
      </div>
    </div>
  {/if}
</Dialog>

<!-- Remote content exception dialog -->
<Dialog bind:open={ruleDlg.open} title={ruleDlg.decision === 'allow' ? t('remote.allowDialogTitle') : t('remote.blockDialogTitle')} description={ruleDlg.decision === 'allow' ? t('remote.allowBroadWarning') : t('remote.blockBroadWarning')} size="md" closeOnOutsideClick={false}>
  {#if detail}
    <div class="flex flex-col gap-3">
      {#if ruleDlg.decision === 'allow'}
        <Banner variant="warning">
          {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
          <span>{t('remote.allowBroadWarning')}</span>
        </Banner>
      {:else}
        <Banner variant="warning">
          {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
          <span>{t('remote.blockBroadWarning')}</span>
        </Banner>
      {/if}
      {#if ruleDlg.error}<Banner variant="destructive">{ruleDlg.error}</Banner>{/if}
      <FormField label={t('remote.targetLabel')} id="remote-target-type">
        <Select value={ruleDlg.type} onValueChange={onRuleTypeChange} ariaLabel={t('remote.targetLabel')} options={[
          { value: 'resource_origin', label: t('remote.targetOrigin', { value: detail.viewer.remote.sites[0]?.origin || '…' }) },
          { value: 'sender', label: t('remote.targetSender', { value: fromAddress }) },
          { value: 'sender_domain', label: t('remote.targetSenderDomain', { value: fromDomain }) }
        ]} />
      </FormField>
      <FormField label={t('settings.privacy.exceptionsValue')} id="remote-rule-value" required hint={ruleDlg.type === 'resource_origin' ? t('settings.privacy.exceptionsValuePlaceholderOrigin') : ruleDlg.type === 'sender' ? t('settings.privacy.exceptionsValuePlaceholderSender') : t('settings.privacy.exceptionsValuePlaceholderDomain')}>
        <Input id="remote-rule-value" className="font-mono" bind:value={ruleDlg.value} />
      </FormField>
      <FormField label={t('remote.scopeLabel')} id="remote-scope">
        <Select
          value={ruleDlg.scope}
          onValueChange={(v) => { ruleDlg.scope = v as 'global' | 'mailbox'; }}
          ariaLabel={t('remote.scopeLabel')}
          options={[
            { value: 'mailbox', label: t('remote.scopeMailbox', { mailbox: detail.message.mailboxName || detail.message.mailboxEmail || '' }) },
            { value: 'global', label: t('remote.scopeGlobal') }
          ]}
        />
      </FormField>
      {#if ruleDlg.type === 'sender_domain'}
        <label class="flex items-start gap-2.5 rounded-md border border-warning-border bg-warning-bg p-2.5 text-xs leading-relaxed text-warning-fg">
          <Checkbox bind:checked={ruleDlg.confirmBroad} ariaLabel={t('remote.broadDomainConfirm', { domain: fromDomain })} />
          <span>{t('remote.broadDomainConfirm', { domain: fromDomain })}</span>
        </label>
      {/if}
      <div class="flex justify-end gap-2">
        <Button variant="ghost" onclick={() => { ruleDlg.open = false; }}>{t('common.cancel')}</Button>
        <Button variant={ruleDlg.decision === 'block' ? 'destructive' : 'primary'} loading={ruleDlg.busy} onclick={saveRule}>
          {ruleDlg.decision === 'allow' ? t('remote.applyAllow') : t('remote.applyBlock')}
        </Button>
      </div>
    </div>
  {/if}
</Dialog>

<!-- Unsubscribe dialog -->
<Dialog bind:open={unsubOpen} title={t('unsub.dialogTitle')} size="lg">
  {#if detail}
    <div class="flex flex-col gap-3">
      {#if (dataUrl?.bodyHint || Boolean(dataUrl?.bodyHintLinkIds?.length)) && !junkBlocked}
        <Banner><span>{t('unsub.bodyHint')}</span></Banner>
      {/if}
      <dl class="grid gap-x-3 gap-y-1.5 rounded-md border border-border bg-muted/35 p-2.5 text-xs sm:grid-cols-[8.5rem_1fr]">
        <dt class="text-muted-foreground">{t('unsub.receivingMailbox')}</dt><dd class="font-medium">{detail.message.mailboxName} &lt;{detail.message.mailboxEmail}&gt;</dd>
        <dt class="text-muted-foreground">{t('unsub.sender')}</dt><dd class="break-all">{displayFrom}</dd>
        <dt class="text-muted-foreground">{t('unsub.listId')}</dt><dd class="break-all font-mono">{listId || t('unsub.listIdUnknown')}</dd>
      </dl>
      <Banner variant="warning">
        {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
        <span>{t('unsub.forwardedWarning')}</span>
      </Banner>
      {#if unsubError}<Banner variant="destructive">{unsubError}</Banner>{/if}

      <div>
        <p class="mb-1.5 flex items-center gap-1 text-xs font-semibold">
          {t('unsub.method')}
          <HintTip text={`${t('unsub.advertisedOrder')} ${t('unsub.listTokenNote')}`} ariaLabel={t('common.helpLabel', { label: t('unsub.method') })} />
        </p>
        {#if unsubOptions.length === 0}
          <p class="text-xs text-muted-foreground">{t('unsub.noOptions')}</p>
        {:else}
          <ul class="flex flex-col gap-2">
            {#each unsubOptions as opt (opt.method)}
              {@const blocked = opt.method === 'one_click' ? oneClickBlockReason(opt) : !opt.eligible ? (opt.reason || t('unsub.methodUnavailable')) : ''}
              {@const disabled = Boolean(blocked) || Boolean(unsubBusy) || unsubConfirming}
              <li class="rounded-md border border-border bg-background p-2.5">
                <div class="flex flex-wrap items-start gap-2">
                  <div class="min-w-0 flex-1">
                    <p class="flex flex-wrap items-center gap-1.5 text-sm font-medium">
                      <span>{methodLabel(opt.method)}</span>
                      {#if opt.method === 'one_click'}
                        <HintTip text={t('unsub.oneClickWarning')} ariaLabel={t('common.helpLabel', { label: t('unsub.method.one_click') })} />
                      {:else if opt.method === 'https'}
                        <HintTip text={t('unsub.openPageHint', { host: opt.host || '…' })} ariaLabel={t('common.helpLabel', { label: t('unsub.method.https') })} />
                      {:else if opt.method === 'mailto'}
                        <HintTip text={t('unsub.prepareEmailHint')} ariaLabel={t('common.helpLabel', { label: t('unsub.method.mailto') })} />
                      {/if}
                      {#if blocked}<Badge variant="warning">{t('unsub.ineligible')}</Badge>{/if}
                    </p>
                    {#if opt.host || opt.address}
                      <p class="mt-0.5 break-all font-mono text-xs text-muted-foreground">{opt.host || opt.address}</p>
                    {/if}
                    {#if blocked}<p class="mt-1 text-xs text-muted-foreground">{t('unsub.methodUnavailableReason', { reason: blocked })}</p>{/if}
                  </div>
                  <div class="flex shrink-0 items-center gap-1.5">
                    {#if opt.method === 'one_click'}
                      <Button variant="primary" size="sm" disabled={disabled} loading={unsubBusy === 'one_click'} onclick={() => prepareUnsubscribe(opt)}>
                        {t('unsub.oneClickPrepare')}
                      </Button>
                    {:else if opt.method === 'https'}
                      <Button variant="outline" size="sm" disabled={disabled} loading={unsubBusy === 'https'} onclick={() => prepareUnsubscribe(opt)}>
                        <ExternalLink class="size-3.5" aria-hidden="true" /> {t('unsub.openPage')}
                      </Button>
                    {:else if opt.method === 'mailto'}
                      <Button variant="outline" size="sm" disabled={disabled} loading={unsubBusy === 'mailto'} onclick={() => prepareUnsubscribe(opt)}>
                        <FileText class="size-3.5" aria-hidden="true" /> {t('unsub.prepareEmail')}
                      </Button>
                    {:else}
                      <Button variant="outline" size="sm" disabled>{t('unsub.methodUnavailable')}</Button>
                    {/if}
                  </div>
                </div>
              </li>
            {/each}
          </ul>
        {/if}
      </div>

      {#if unsubPrepared?.kind === 'confirm'}
        <div class="rounded-md border border-primary/40 bg-accent p-3" role="group" aria-label={t('unsub.oneClickSubmit')}>
          <p class="text-xs font-semibold">{t('unsub.oneClickSubmit')}</p>
          <p class="mt-1 text-xs">{t('unsub.oneClickTarget', { host: unsubPrepared.targetHost })}</p>
          <div class="mt-2 flex flex-wrap items-center gap-2">
            <Button variant="primary" size="sm" loading={unsubConfirming} disabled={unsubConfirming} onclick={confirmOneClick}>
              {unsubConfirming ? t('unsub.oneClickSubmitting') : t('unsub.oneClickSubmit')}
            </Button>
            <Button variant="ghost" size="sm" disabled={unsubConfirming} onclick={() => { unsubPrepared = null; }}>{t('common.cancel')}</Button>
            {#if unsubPrepared.expiresAt}<span class="text-xs text-muted-foreground">{formatDate(unsubPrepared.expiresAt, eff.dateFormat, eff.timeZone)}</span>{/if}
          </div>
        </div>
      {:else if unsubPrepared?.kind === 'open'}
        <div class="rounded-md border border-border bg-muted/40 p-3">
          <p class="text-xs font-semibold">{t('unsub.openPage')}</p>
          <div class="mt-2 flex flex-wrap items-center gap-2">
            <Button variant="primary" size="sm" onclick={openPreparedPage}><ExternalLink class="size-3.5" aria-hidden="true" /> {t('unsub.openExternalNow', { host: unsubPrepared.host })}</Button>
            <Button variant="outline" size="sm" onclick={() => copyLabeled(unsubPrepared?.kind === 'open' ? unsubPrepared.url : '', t('unsub.copyLink'))}><Copy class="size-3.5" aria-hidden="true" /> {t('unsub.copyLink')}</Button>
            <Button variant="ghost" size="sm" onclick={() => { unsubPrepared = null; }}>{t('common.cancel')}</Button>
          </div>
        </div>
      {/if}

      <div>
        <p class="mb-1.5 text-xs font-semibold">{t('unsub.localAlternatives')}</p>
        <div class="flex flex-wrap gap-1.5">
          <Button variant="outline" size="sm" onclick={unsubSearchSender}><Search class="size-3.5" aria-hidden="true" /> {t('unsub.altSearch')}</Button>
          <Button variant="outline" size="sm" title={t('mute.intro')} onclick={openMuteFromUnsub}><BellOff class="size-3.5" aria-hidden="true" /> {t('unsub.altMute')}</Button>
          <Button variant="outline" size="sm" disabled={!caps.move || junkBusy} loading={junkBusy} onclick={moveToJunk} title={!caps.move ? t('reader.unsupported.move') : ''}>
            <Archive class="size-3.5" aria-hidden="true" /> {t('unsub.altJunk')}
          </Button>
        </div>
      </div>

      {#if unsubAttemptsLoading || unsubAttempts.length > 0}
        <div class="border-t border-border pt-2.5">
          <p class="mb-1.5 flex items-center gap-1.5 text-xs font-semibold"><History class="size-3.5" aria-hidden="true" /> {t('unsub.attemptHistory')}</p>
          {#if unsubAttemptsLoading}
            <p class="flex items-center gap-1.5 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('common.loading')}</p>
          {:else}
            <ul class="flex flex-col gap-1">
              {#each [...unsubAttempts].sort((a, b) => (b.createdAt || '').localeCompare(a.createdAt || '')) as att (att.id)}
                <li class="flex flex-wrap items-center gap-x-2 gap-y-1 rounded-md border border-border px-2 py-1.5 text-xs">
                  <Badge variant={att.status === 'accepted' ? 'success' : att.status === 'rejected' ? 'destructive' : 'warning'}>{attemptStatusText(att.status)}</Badge>
                  <span>{methodLabel(att.method)}</span>
                  <span class="text-muted-foreground">{formatDate(att.createdAt, eff.dateFormat, eff.timeZone)}</span>
                  {#if att.httpStatus}<span class="font-mono text-muted-foreground">HTTP {att.httpStatus}</span>{/if}
                  <span class="ml-auto max-w-full break-all font-mono text-muted-foreground">{att.targetHost}</span>
                </li>
              {/each}
            </ul>
          {/if}
        </div>
      {/if}
      <div class="flex justify-end">
        <Button variant="secondary" onclick={closeUnsubscribe}>{t('common.close')}</Button>
      </div>
    </div>
  {/if}
</Dialog>

<!-- Related mail dialog -->
<Dialog bind:open={relatedOpen} title={t('related.title')} description={t('related.note')} size="lg">
  {#if detail}
    <div class="flex flex-col gap-3">
      <div class="flex flex-col gap-2 rounded-md border border-border bg-muted/35 p-2.5 text-xs">
        <p class="font-medium">{relatedMode === 'list' ? t('related.byList') : t('related.bySender')}</p>
        <p class="break-all font-mono text-xs text-muted-foreground">{relatedMode === 'list' ? listId : fromAddress}</p>
        {#if relatedMode === 'list'}<p class="text-xs text-muted-foreground">{t('related.filterLocal')}</p>{/if}
        <label class="flex items-center gap-2">
          <Checkbox bind:checked={relatedWiden} ariaLabel={t('related.scopeWiden')} onCheckedChange={() => { void runRelated(); }} />
          <span>{t('related.scopeWiden')}</span>
        </label>
      </div>
      {#if relatedError}<Banner variant="destructive">{relatedError}</Banner>{/if}
      {#if relatedResult}
        <Banner>
          <div>
            <p>{t('related.queued', { ok: relatedResult.ok, failed: relatedResult.failed.length })}</p>
            {#if relatedResult.failed.length}
              <ul class="mt-1 flex flex-col gap-0.5">
                {#each relatedResult.failed as f (f.id)}<li>{t('related.failed', { reason: f.reason })} — {f.label}</li>{/each}
              </ul>
            {/if}
          </div>
        </Banner>
      {/if}
      {#if relatedLoading}
        <div class="flex items-center gap-2 py-4 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('related.searching')}</div>
      {:else}
        {#if relatedMessages.length > 0}
          <div class="flex flex-wrap items-center justify-between gap-2">
            <label class="flex items-center gap-2 text-xs">
              <Checkbox checked={selectedRelatedCount === relatedMessages.length && relatedMessages.length > 0} indeterminate={selectedRelatedCount > 0 && selectedRelatedCount < relatedMessages.length} ariaLabel={t('related.selectHint')} onCheckedChange={toggleAllRelated} />
              <span>{t('related.selectHint')}</span>
            </label>
            <Button variant="primary" size="sm" loading={relatedArchiving} disabled={selectedRelatedCount === 0} onclick={archiveRelated}>
              <Archive class="size-3.5" aria-hidden="true" /> {t('related.archiveSelected', { count: selectedRelatedCount })}
            </Button>
          </div>
        {/if}
        {#if relatedGroups.some((g) => g.status !== 'ok')}
          <div class="flex flex-col gap-1.5">
            {#each relatedGroups.filter((g) => g.status !== 'ok') as g (g.mailboxId)}
              <Banner variant="warning">
                {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
                <span><strong>{g.mailboxName || g.mailboxId}</strong> — {g.status === 'timeout' ? t('search.providerTimeout') : g.error ? t('related.error', { reason: g.error }) : t('search.providerFailed')}</span>
              </Banner>
            {/each}
          </div>
        {/if}
        {#if relatedGroups.some((g) => g.unsupported?.length || g.partial || g.warning)}
          {#each relatedGroups.filter((g) => g.unsupported?.length || g.partial || g.warning) as g (g.mailboxId)}
            <Banner>
              <span class="min-w-0">
                <strong>{g.mailboxName}</strong>:
                {#if g.unsupported?.length} {t('search.unsupported')}: {g.unsupported.join(', ')}.{/if}
                {#if g.warning} {t('search.providerWarning', { warning: g.warning })}.{/if}
                {#if g.partial} {t('search.providerPartialNote')}{/if}
              </span>
            </Banner>
          {/each}
        {/if}
        {#if relatedMessages.length === 0}
          <p class="py-4 text-center text-xs text-muted-foreground">{t('related.empty')}</p>
        {:else}
          <ul class="flex max-h-[38vh] flex-col divide-y divide-border overflow-y-auto rounded-md border border-border">
            {#each relatedMessages as item (item.msg.id)}
              <li class="flex items-start gap-2.5 px-2.5 py-2 text-xs hover:bg-muted/40">
                <Checkbox checked={Boolean(relatedSelected[item.msg.id])} ariaLabel={item.msg.subject || t('list.noSubject')} onCheckedChange={(v) => toggleRelated(item.msg.id, v)} className="mt-0.5" />
                <button type="button" class="min-w-0 flex-1 text-left" onclick={() => openRelatedMessage(item.msg.id)}>
                  <p class="truncate font-medium">{item.msg.subject || t('list.noSubject')}</p>
                  <p class="mt-0.5 truncate text-xs text-muted-foreground">{item.msg.fromName || item.msg.fromAddress} · {item.msg.mailboxName} · <span title={formatDate(item.msg.receivedAt, eff.dateFormat, eff.timeZone)}>{formatMessageDate(item.msg.receivedAt, eff.relativeDates, eff.dateFormat, eff.timeZone, clock.now, currentLocale())}</span></p>
                </button>
              </li>
            {/each}
          </ul>
        {/if}
      {/if}
      <div class="flex justify-end">
        <Button variant="secondary" onclick={() => { relatedOpen = false; }}>{t('common.close')}</Button>
      </div>
    </div>
  {/if}
</Dialog>

<!-- Mute / route dialog -->
<Dialog bind:open={muteOpen} title={t('mute.title')} description={t('mute.intro')} size="md">
  {#if detail}
    <div class="flex flex-col gap-3">
      <div class="rounded-md border border-border bg-muted/35 p-2.5 text-xs">
        <p class="font-medium">{listId ? t('mute.targetList', { value: listId }) : t('mute.targetSender', { value: fromAddress })}</p>
        <p class="mt-1 text-muted-foreground">{t('mute.position', { position: muteRuleCount + 1 })}</p>
      </div>
      {#if muteError}
        <Banner variant="destructive"><span>{muteError}</span></Banner>
      {/if}
      {#if muteSavedRule}
        <Banner variant="success">
          {#snippet actions()}<Button variant="outline" size="sm" loading={muteUndoing} onclick={undoMuteRule}><Undo2 class="size-3.5" aria-hidden="true" /> {t('mute.undo')}</Button>{/snippet}
          <span>{t('mute.saved')}</span>
        </Banner>
      {:else if muteLoading}
        <div class="flex items-center gap-2 py-3 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('mute.previewing')}</div>
      {:else if mutePreview}
        <div class="flex flex-col gap-2 rounded-md border border-border p-2.5 text-xs">
          <p class="font-semibold">{t('mute.previewTitle')}</p>
          {#if mutePreview.wouldBeOverriddenBy}
            <Banner variant="warning">
              {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
              <div>
                <p class="font-semibold">{t('mute.higherPriority')}</p>
                <p class="mt-0.5">{t('mute.higherPriorityBody', { position: ('position' in mutePreview.wouldBeOverriddenBy && mutePreview.wouldBeOverriddenBy.position) || 1, rule: overrideRuleText(mutePreview.wouldBeOverriddenBy) })}</p>
              </div>
            </Banner>
          {:else}
            <p class="flex items-center gap-1.5 text-muted-foreground"><CheckCircle2 class="size-3.5 text-success-fg" aria-hidden="true" /> {t('mute.noHigherPriority')}</p>
          {/if}
          <p class="font-medium">{t('mute.previewDecision', { decision: muteDecisionText(mutePreview.decision) })}</p>
          {#if mutePreview.selectedDestinations?.length}
            <div>
              <p class="mb-1 font-medium">{t('settings.routing.selectedDestinations')}</p>
              <ul class="flex flex-col gap-1">
                {#each mutePreview.selectedDestinations as d (d.id)}
                  <li class="rounded border border-border bg-muted/30 p-1.5">
                    <p class="font-medium">{d.name} <span class="font-normal text-muted-foreground">({d.privacyMax ? enumLabel('notifications.privacyMax', d.privacyMax) : ''})</span></p>
                    {#if d.title}<p class="mt-0.5 text-muted-foreground">{t('settings.routing.payloadTitle')}: {d.title}</p>{/if}
                    {#if d.body}<p class="mt-0.5 whitespace-pre-wrap text-muted-foreground">{t('settings.routing.payloadBody')}: {d.body}</p>{/if}
                  </li>
                {/each}
              </ul>
            </div>
          {/if}
          {#if mutePreview.wouldBeOverriddenBy}
            <p class="text-xs text-muted-foreground">{t('mute.intro')}</p>
          {/if}
        </div>
      {:else if !muteError}
        <p class="text-xs text-muted-foreground">{t('mute.previewFailed', { reason: t('common.unknown') })}</p>
      {/if}
      <div class="flex flex-wrap justify-end gap-2">
        <Button variant="ghost" onclick={() => { muteOpen = false; }}>{t('common.cancel')}</Button>
        {#if !muteSavedRule}
          <Button variant="outline" disabled={muteLoading} onclick={runMutePreview}>{t('mute.preview')}</Button>
          <Button variant="primary" loading={muteSaving} disabled={!mutePreview || muteLoading || Boolean(muteError)} onclick={saveMuteRule}>{t('mute.save')}</Button>
        {/if}
      </div>
    </div>
  {/if}
</Dialog>

<!-- Read receipt dialog -->
<Dialog bind:open={receiptOpen} title={t('receipt.title')} description={t('receipt.intro')} size="md">
  {#if detail}
    <div class="flex flex-col gap-3">
      {#if receiptResult?.status === 'sent' || receiptResult?.status === 'already_sent'}
        <Banner variant="success"><span>{receiptStatusText(receiptResult.status)}</span></Banner>
      {:else if receiptResult?.status === 'suppressed' || receiptResult?.status === 'failed'}
        <Banner variant="warning">
          {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
          <span>{receiptStatusText(receiptResult.status)}</span>
        </Banner>
      {:else if receiptResult?.status === 'unknown'}
        <Banner variant="warning">
          {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
          <span>{t('receipt.unknown')}</span>
        </Banner>
      {:else if receiptError}
        <Banner variant="destructive">{receiptError}</Banner>
      {/if}
      <dl class="grid gap-x-3 gap-y-1.5 rounded-md border border-border bg-muted/35 p-2.5 text-xs sm:grid-cols-[9rem_1fr]">
        <dt class="text-muted-foreground">{t('receipt.target')}</dt><dd class="break-all font-mono">{receipt?.target || '—'}</dd>
        <dt class="text-muted-foreground">{t('receipt.sendingMailbox')}</dt><dd>{detail.message.mailboxName} &lt;{detail.message.mailboxEmail}&gt;</dd>
      </dl>
      <Banner variant="warning">
        {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
        <span>{t('receipt.warning')} {t('receipt.providerMaySend')}</span>
      </Banner>
      {#if !receiptResult}
        <div class="flex flex-wrap justify-end gap-2">
          <Button variant="outline" disabled={receiptBusy} autofocus onclick={() => decideReceipt('decline')}>{t('receipt.decline')}</Button>
          <Button variant="primary" loading={receiptBusy} disabled={!receipt?.canSend || !caps.readReceipts || receipt?.alreadySent} onclick={() => decideReceipt('send')}>
            {receiptBusy ? t('receipt.sending') : t('receipt.sendOnce')}
          </Button>
        </div>
        {#if !receipt?.canSend && receipt?.suppressedReason}
          <p class="text-xs text-muted-foreground">{t('receipt.suppressed', { reason: receipt.suppressedReason })}</p>
        {/if}
      {:else}
        <div class="flex justify-end">
          <Button variant="secondary" onclick={() => { receiptOpen = false; }}>{t('common.close')}</Button>
        </div>
      {/if}
    </div>
  {/if}
</Dialog>
