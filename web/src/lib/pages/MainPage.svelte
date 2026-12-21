<script lang="ts">
  import { onMount, onDestroy, tick } from 'svelte';
  import { api, type Folder, type MailboxView, type MessageRow } from '$lib/api';
  import { t, localizeError, folderRoleLabel, currentLocale, providerName } from '$lib/i18n/index.svelte';
  import { app, saveScroll, readScroll } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { announceSyncStarted, onSyncStarted } from '$lib/sync-bus';
  import { onLiveEvent } from '$lib/live';
  import { statusStore } from '$lib/status.svelte';
  import { cn, formatDate, formatMessageDate } from '$lib/utils';
  import { clock } from '$lib/clock.svelte';
  import MailSidebar from '$lib/components/MailSidebar.svelte';
  import ReaderPane from '$lib/components/ReaderPane.svelte';
  import PaneSplitter from '$lib/components/PaneSplitter.svelte';
  import ComposeMailboxPicker from '$lib/components/ComposeMailboxPicker.svelte';
  import { senderSearchHref, subjectSearchHref } from '$lib/mail-search';
  import {
    SIDEBAR_WIDTH_KEY, LIST_WIDTH_KEY,
    SIDEBAR_DEFAULT, SIDEBAR_MIN, SIDEBAR_MAX,
    LIST_DEFAULT, LIST_MIN, READER_MIN,
    clampWidth, loadStoredWidth, saveStoredWidth
  } from '$lib/layout-widths';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import ScrollArea from '$lib/components/ui/ScrollArea.svelte';
  import SyncProgress from '$lib/components/SyncProgress.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import MessageContextMenu, { type ContextMenuItem } from '$lib/components/MessageContextMenu.svelte';
  import AdvancedSearchDialog from '$lib/components/AdvancedSearchDialog.svelte';
  import { buildSearchParams, newConditionDraft, type SearchFormState } from '$lib/search-conditions';
  import {
    Menu, Pencil, Search, RefreshCw, Inbox, Mail, MailOpen, Star,
    StarOff, Archive, Trash2, Paperclip, TriangleAlert, LoaderCircle, X, CheckCircle2,
    Settings, WifiOff, CheckCheck, MoreHorizontal, Reply, ReplyAll, Forward,
    FolderInput, ShieldX, ShieldCheck, SlidersHorizontal, ChevronRight, ChevronDown
  } from '@lucide/svelte';

  type Filter = 'all' | 'unread' | 'flagged';
  type BatchOp = 'read' | 'unread' | 'flag' | 'unflag' | 'archive' | 'trash' | 'junk';
  type SingleOp = 'read' | 'unread' | 'flag' | 'unflag' | 'archive' | 'trash' | 'junk' | 'not_junk' | 'move';
  type ThreadGroup = {
    key: string;
    messages: MessageRow[];
    latest: MessageRow;
    unreadCount: number;
    flaggedCount: number;
    hasAttachments: boolean;
  };
  const NORMAL_REFRESH_MS = 30000;
  const SYNC_ACTIVE_REFRESH_MS = 2000;

  let mailboxes = $state<MailboxView[]>([]);
  const status = $derived(statusStore.current);
  let messages = $state<MessageRow[]>([]);
  let nextCursor = $state<{ beforeTime: string; beforeId: string } | null>(null);
  let expandedThreads = $state<Set<string>>(new Set());
  let listLoading = $state(true);
  let listLoaded = $state(false);
  let listError = $state('');
  let loadingMore = $state(false);
  let exhausted = $state(false);
  let moreError = $state('');
  let providerErrors = $state<{ mailboxId: string; mailboxName?: string; mailboxEmail?: string; error: string }[]>([]);
  let moreSeq = 0;
  let mailboxesLoading = $state(true);
  let refreshing = $state(false);

  let selectedIds = $state<Set<string>>(new Set());
  let selectMode = $state(false);
  let batchBusy = $state(false);
  let batchResult = $state<{ open: boolean; ok: number; failed: { id: string; label: string; reason: string }[] }>({ open: false, ok: 0, failed: [] });

  let menuOpen = $state(false);
  let menuX = $state(0);
  let menuY = $state(0);
  let menuMessage = $state<MessageRow | null>(null);
  let menuTrigger = $state.raw<HTMLElement | null>(null);

  let moveOpen = $state(false);
  let moveMessage = $state<MessageRow | null>(null);
  let moveFolders = $state<Folder[]>([]);
  let moveLoading = $state(false);
  let moveError = $state('');
  let moveBusy = $state('');
  let moveSeq = 0;

  let listViewport = $state<HTMLDivElement | null>(null);
  let mobileSidebarOpen = $state(false);
  let sidebarCollapsed = $state(false);
  let composePickerOpen = $state(false);
  let composeDefaultMailboxId = $state('');
  let sidebarWidth = $state(SIDEBAR_DEFAULT);
  let listWidth = $state(LIST_DEFAULT);
  let viewportWidth = $state(0);
  let isNarrow = $state(false);
  let sidebarDrawer = $state(false);
  let quickSearch = $state('');
  let advancedOpen = $state(false);
  let advancedInitial = $state<SearchFormState>({
    upstream: false,
    q: '',
    matchAny: false,
    conditions: [newConditionDraft()],
    localMailboxId: '',
    localFolderId: '',
    selectedMailboxes: []
  });

  let layout = $state<'auto' | 'split' | 'single'>('auto');
  let pageSize = $state(50);
  let dateFormat = $state('yyyy-MM-dd HH:mm');
  let relativeDates = $state(true);
  let timeZone = $state('');
  let draftCount = $state(0);

  let listSeq = 0;
  let mailSeq = 0;
  let lastContextKey = '';
  let lastMenuHref = '';
  let restorePending: number | null = null;
  let prevSelected: string | null = null;
  let refreshTimer: ReturnType<typeof setTimeout> | null = null;
  let liveTimer: ReturnType<typeof setTimeout> | null = null;
  let refreshDisposed = false;
  let mediaQuery: MediaQueryList | null = null;
  let noticeDismissed = $state(false);

  // URL-derived context
  const mailboxId = $derived(router.route.query.get('mailboxId') || '');
  const folderId = $derived(router.route.query.get('folderId') || '');
  const folderRole = $derived(router.route.query.get('folderRole') || 'inbox');
  const rawFilter = $derived(router.route.query.get('filter') || 'all');
  const filter = $derived<Filter>(rawFilter === 'unread' || rawFilter === 'flagged' ? rawFilter : 'all');
  const selectedId = $derived(router.route.query.get('message') || null);
  const notice = $derived(router.route.query.get('notice') || '');

  const unified = $derived(!mailboxId && !folderId);
  const singlePane = $derived(isNarrow || layout === 'single');
  const contextKey = $derived(`${mailboxId || 'all'}|${folderId || folderRole}|${filter}`);
  const threadGroups = $derived.by<ThreadGroup[]>(() => {
    const map = new Map<string, MessageRow[]>();
    for (const m of messages) {
      const key = `${m.mailboxId}\u0000${m.threadKey || m.id}`;
      const list = map.get(key);
      if (list) list.push(m);
      else map.set(key, [m]);
    }
    const groups: ThreadGroup[] = [];
    for (const [key, list] of map) {
      list.sort((a, b) => {
        const diff = new Date(a.receivedAt).getTime() - new Date(b.receivedAt).getTime();
        return diff !== 0 ? diff : a.id.localeCompare(b.id);
      });
      const latest = list[list.length - 1];
      groups.push({
        key,
        messages: list,
        latest,
        unreadCount: list.filter((m) => m.unread).length,
        flaggedCount: list.filter((m) => m.flagged).length,
        hasAttachments: list.some((m) => m.hasAttachments)
      });
    }
    groups.sort((a, b) => {
      const diff = new Date(b.latest.receivedAt).getTime() - new Date(a.latest.receivedAt).getTime();
      return diff !== 0 ? diff : b.latest.id.localeCompare(a.latest.id);
    });
    return groups;
  });
  const selectedMailbox = $derived(mailboxes.find((m) => m.id === mailboxId) || null);
  const currentFolder = $derived.by(() => {
    if (!folderId) return null;
    for (const m of mailboxes) {
      const f = (m.folders || []).find((x) => x.id === folderId);
      if (f) return f;
    }
    return null;
  });
  const listTitle = $derived.by(() => {
    if (unified) return t('list.titleUnified');
    if (folderId) {
      const name = currentFolder ? folderDisplayName(currentFolder) : folderRoleLabel(folderRole);
      return t('list.titleFolder', { folder: name });
    }
    return selectedMailbox?.email || t('list.titleUnified');
  });
  const listSubtitle = $derived.by(() => {
    if (unified) return t('sidebar.recentListNote');
    if (!selectedMailbox) return '';
    if (folderId) return selectedMailbox.email;
    const custom = selectedMailbox.name &&
      selectedMailbox.name !== selectedMailbox.email &&
      selectedMailbox.name !== providerName(selectedMailbox.provider)
      ? selectedMailbox.name
      : '';
    return custom || selectedMailbox.email;
  });
  const showReader = $derived(!singlePane || Boolean(selectedId));
  const showList = $derived(!singlePane || !selectedId);
  const sidebarDocked = $derived(!singlePane && !sidebarDrawer);
  const viewportW = $derived(viewportWidth || 1280);
  const sidebarMaxWidth = $derived.by(() => {
    const preferredList = clampWidth(listWidth, LIST_MIN, viewportW);
    return Math.max(SIDEBAR_MIN, Math.min(SIDEBAR_MAX, viewportW - preferredList - READER_MIN));
  });
  const effectiveSidebarWidth = $derived(clampWidth(sidebarWidth, SIDEBAR_MIN, sidebarMaxWidth));
  const sidebarReservedWidth = $derived(
    sidebarDrawer || singlePane ? 0 : (sidebarCollapsed ? 56 : effectiveSidebarWidth)
  );
  const maxListWidth = $derived(Math.max(LIST_MIN, viewportW - sidebarReservedWidth - READER_MIN));
  const effectiveListWidth = $derived(clampWidth(listWidth, LIST_MIN, maxListWidth));
  const activeSync = $derived(mailboxes.filter((m) => Boolean(m.progress) || Boolean(m.running)));
  const pendingInitial = $derived(
    status?.workersPaused
      ? []
      : mailboxes.filter((m) => m.state === 'active' && !m.lastError && (m.initialSync || !m.lastSuccessAt))
  );
  const listSyncing = $derived(
    selectedMailbox
      ? Boolean(selectedMailbox.progress) || Boolean(selectedMailbox.running) || pendingInitial.some((m) => m.id === selectedMailbox.id)
      : activeSync.length > 0 || pendingInitial.length > 0
  );
  const syncBusy = $derived(refreshing || listSyncing);
  const syncNotices = $derived.by(() => {
    const scoped = selectedMailbox ? [selectedMailbox] : mailboxes;
    return scoped.filter((m) => Boolean(m.progress) || Boolean(m.running) || pendingInitial.some((p) => p.id === m.id));
  });

  const menuItems = $derived.by<ContextMenuItem[]>(() => {
    const msg = menuMessage;
    if (!msg) return [];
    const flagOp: SingleOp = msg.flagged ? 'unflag' : 'flag';
    const readOp: SingleOp = msg.unread ? 'read' : 'unread';
    const junkOp: SingleOp = msg.junk ? 'not_junk' : 'junk';
    const items: ContextMenuItem[] = [
      { id: 'open', label: t('actions.open'), icon: MailOpen, onSelect: () => openMessage(msg.id) },
      {
        id: 'reply',
        label: t('actions.reply'),
        icon: Reply,
        separatorBefore: true,
        onSelect: () => { void startDraftAction(msg, 'reply'); }
      },
      {
        id: 'reply_all',
        label: t('actions.replyAll'),
        icon: ReplyAll,
        onSelect: () => { void startDraftAction(msg, 'reply_all'); }
      },
      {
        id: 'forward',
        label: t('actions.forward'),
        icon: Forward,
        onSelect: () => { void startDraftAction(msg, 'forward'); }
      },
      {
        id: 'read',
        label: msg.unread ? t('actions.markRead') : t('actions.markUnread'),
        icon: msg.unread ? MailOpen : Mail,
        separatorBefore: true,
        onSelect: () => menuOp(msg, readOp)
      },
      {
        id: 'flag',
        label: msg.flagged ? t('actions.unflag') : t('actions.flag'),
        icon: msg.flagged ? StarOff : Star,
        onSelect: () => menuOp(msg, flagOp)
      },
      {
        id: 'archive',
        label: t('actions.archive'),
        icon: Archive,
        separatorBefore: true,
        onSelect: () => menuOp(msg, 'archive')
      },
      {
        id: 'trash',
        label: t('actions.trash'),
        icon: Trash2,
        destructive: true,
        onSelect: () => menuOp(msg, 'trash')
      },
      {
        id: 'move',
        label: t('actions.moveTo'),
        icon: FolderInput,
        onSelect: () => openMoveDialog(msg)
      },
      {
        id: 'junk',
        label: msg.junk ? t('actions.notJunk') : t('actions.markJunk'),
        icon: msg.junk ? ShieldCheck : ShieldX,
        separatorBefore: true,
        onSelect: () => menuOp(msg, junkOp)
      }
    ];
    const scope = { mailboxId: mailboxId || undefined };
    const senderHref = senderSearchHref(msg.fromAddress, scope);
    if (senderHref) {
      items.push({
        id: 'filter_sender',
        label: t('filters.fromSender'),
        icon: Search,
        separatorBefore: true,
        onSelect: () => router.navigate(senderHref)
      });
    }
    const subjectHref = subjectSearchHref(msg.subject || '', scope);
    if (subjectHref) {
      items.push({
        id: 'filter_subject',
        label: t('filters.sameSubject'),
        icon: Search,
        onSelect: () => router.navigate(subjectHref)
      });
    }
    return items;
  });

  function folderDisplayName(f: Folder): string {
    if (f.role && ['inbox', 'sent', 'drafts', 'trash', 'junk', 'archive'].includes(f.role)) return folderRoleLabel(f.role);
    return f.name;
  }

  function matchesFilter(m: MessageRow, f: Filter): boolean {
    if (f === 'unread') return m.unread;
    if (f === 'flagged') return m.flagged;
    return true;
  }

  function providerNames(): string {
    const separator = String(currentLocale()).startsWith('zh') ? '、' : ', ';
    return providerErrors.map((e) => e.mailboxName || e.mailboxEmail || e.mailboxId).join(separator);
  }

  function buildHref(overrides: Record<string, string | null | undefined> = {}): string {
    const base: Record<string, string> = {};
    if (mailboxId) {
      base.mailboxId = mailboxId;
      if (folderId) {
        base.folderId = folderId;
        base.folderRole = folderRole;
      } else {
        base.folderRole = 'inbox';
      }
    }
    if (filter !== 'all') base.filter = filter;
    if (selectedId) base.message = selectedId;
    for (const [k, v] of Object.entries(overrides)) {
      if (v === null || v === undefined || v === '') delete base[k];
      else base[k] = v;
    }
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(base)) qs.set(k, v);
    const s = qs.toString();
    return s ? `/?${s}` : '/';
  }

  onMount(() => {
    const releaseStatus = statusStore.retain();
    viewportWidth = window.innerWidth;
    sidebarWidth = loadStoredWidth(SIDEBAR_WIDTH_KEY, SIDEBAR_DEFAULT, SIDEBAR_MIN, SIDEBAR_MAX);
    listWidth = loadStoredWidth(LIST_WIDTH_KEY, LIST_DEFAULT, LIST_MIN, 2000);
    const onWinResize = () => { viewportWidth = window.innerWidth; };
    window.addEventListener('resize', onWinResize);
    mediaQuery = window.matchMedia('(max-width: 820px)');
    isNarrow = mediaQuery.matches;
    const onMq = (e: MediaQueryListEvent) => { isNarrow = e.matches; };
    mediaQuery.addEventListener('change', onMq);
    const drawerQuery = window.matchMedia('(max-width: 1120px)');
    sidebarDrawer = drawerQuery.matches;
    const onDrawerMq = (e: MediaQueryListEvent) => {
      sidebarDrawer = e.matches;
      if (e.matches) mobileSidebarOpen = false;
    };
    drawerQuery.addEventListener('change', onDrawerMq);
    try {
      sidebarCollapsed = localStorage.getItem('mail.sidebarCollapsed') === '1';
    } catch { /* ignore */ }

    void loadGlobalSettings();
    void loadDraftCount();
    void loadMailboxesState(true).then(() => {
      if (!refreshDisposed) scheduleRefresh();
    });

    const onFocus = () => { if (!document.hidden) { void loadDraftCount(); void silentRefresh().then(scheduleRefresh); } };
    const onVis = () => { if (!document.hidden) { void loadDraftCount(); void silentRefresh().then(scheduleRefresh); } };
    window.addEventListener('focus', onFocus);
    document.addEventListener('visibilitychange', onVis);
    const stopSyncEvents = onSyncStarted(() => {
      if (refreshDisposed) return;
      void loadMailboxesState(false).then(() => {
        if (!refreshDisposed) scheduleRefresh();
      });
    });
    const stopLiveEvents = onLiveEvent((ev) => {
      if (refreshDisposed || ev.kind !== 'mailbox-changed') return;
      const reason = String(ev.reason || '');
      if (!['push', 'sync-finished'].includes(reason)) return;
      if (liveTimer) clearTimeout(liveTimer);
      liveTimer = setTimeout(async () => {
        liveTimer = null;
        if (refreshDisposed || document.hidden) return;
        await loadMailboxesState(false);
        if (refreshDisposed || needsSyncPolling()) return;
        await loadMessages(true);
      }, 350);
    });

    const onKey = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const target = e.target as HTMLElement | null;
      if (target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.tagName === 'SELECT' || target.isContentEditable)) return;
      if (document.querySelector('[role="dialog"], [role="alertdialog"], [role="menu"]')) return;
      if (mobileSidebarOpen) return;
      const active = document.activeElement as HTMLElement | null;
      if (active && active.closest('[data-reader-pane]')) return;
      const key = e.key;
      if (key === 'j' || key === 'k' || key === 'ArrowDown' || key === 'ArrowUp') {
        if (!messages.length || !showList) return;
        e.preventDefault();
        const rows = Array.from(document.querySelectorAll<HTMLButtonElement>('[data-message-row]'));
        if (!rows.length) return;
        const idx = rows.findIndex((r) => r === document.activeElement);
        const dir = key === 'j' || key === 'ArrowDown' ? 1 : -1;
        const next = idx < 0 ? (dir > 0 ? 0 : rows.length - 1) : Math.max(0, Math.min(rows.length - 1, idx + dir));
        rows[next]?.focus();
      } else if (key === 'c') {
        e.preventDefault();
        openCompose();
      } else if (key === '/') {
        e.preventDefault();
        router.navigate('/search');
      }
    };
    window.addEventListener('keydown', onKey);

    return () => {
      mediaQuery?.removeEventListener('change', onMq);
      drawerQuery?.removeEventListener('change', onDrawerMq);
      window.removeEventListener('resize', onWinResize);
      window.removeEventListener('focus', onFocus);
      document.removeEventListener('visibilitychange', onVis);
      window.removeEventListener('keydown', onKey);
      stopSyncEvents();
      stopLiveEvents();
      releaseStatus();
      refreshDisposed = true;
      if (liveTimer) clearTimeout(liveTimer);
      liveTimer = null;
      if (refreshTimer) clearTimeout(refreshTimer);
      refreshTimer = null;
    };
  });

  onDestroy(() => {
    listSeq += 1;
    mailSeq += 1;
  });

  async function loadGlobalSettings() {
    try {
      const resp = await api.settings.get();
      const get = (key: string, fallback: unknown) => {
        const item = resp.snapshot?.items?.[key];
        if (item && item.value !== undefined) return item.value;
        const def = resp.definitions?.find((d) => d.key === key);
        return def?.value !== undefined ? def.value : fallback;
      };
      const lang = String(get('appearance.language', 'zh-CN'));
      const theme = String(get('appearance.theme', 'system'));
      const density = String(get('appearance.density', 'comfortable'));
      app.applyAppearance({ language: lang, theme, density });
      const l = String(get('appearance.layout', 'auto'));
      layout = l === 'split' || l === 'single' ? l : 'auto';
      const ps = Number(get('appearance.pageSize', 50));
      pageSize = Number.isFinite(ps) ? Math.max(10, Math.min(200, ps)) : 50;
      dateFormat = String(get('appearance.dateFormat', 'yyyy-MM-dd HH:mm'));
      relativeDates = Boolean(get('appearance.relativeDates', true));
      timeZone = String(get('appearance.timeZone', ''));
      composeDefaultMailboxId = String(get('compose.defaultMailboxId', '') || '');
    } catch {
      // defaults suffice
    }
  }

  async function loadDraftCount() {
    try {
      const resp = await api.drafts.list();
      draftCount = (resp.drafts || []).length;
    } catch {
      // Keep the last known count when the draft list is unavailable.
    }
  }

  async function loadMailboxesState(showLoading = false) {
    const token = ++mailSeq;
    if (showLoading) mailboxesLoading = true;
    try {
      const list = await api.mailboxes.list().catch(() => null);
      if (token !== mailSeq) return;
      if (list) {
        const hydrated: MailboxView[] = [];
        for (const m of list) {
          if (!m.folders) {
            try {
              const f = await api.mailboxes.folders(m.id);
              hydrated.push({ ...m, folders: f.folders || [] });
            } catch {
              hydrated.push({ ...m, folders: [] });
            }
          } else {
            hydrated.push(m);
          }
        }
        if (token !== mailSeq) return;
        mailboxes = hydrated.sort((a, b) => (a.sortOrder || 0) - (b.sortOrder || 0));
      }
    } finally {
      if (token === mailSeq) mailboxesLoading = false;
    }
  }

  async function silentRefresh() {
    if (loadingMore) return;
    await loadMailboxesState(false);
    if (loadingMore) return;
    // Automatic refresh keeps older pages already loaded; manual refresh still resets the list.
    await loadMessages(true, true);
  }

  function hasPendingInitialSync(): boolean {
    return pendingInitial.length > 0;
  }

  function hasActiveSync(): boolean {
    return mailboxes.some((m) => Boolean(m.progress) || Boolean(m.running));
  }

  function needsSyncPolling(): boolean {
    return hasActiveSync() || hasPendingInitialSync();
  }

  async function scheduledRefresh() {
    if (loadingMore) return;
    if (!needsSyncPolling()) {
      await silentRefresh();
      return;
    }
    // While a sync is running, only poll mailbox state; don't reload the
    // message list every couple of seconds.
    await loadMailboxesState(false);
    if (needsSyncPolling()) return;
    // The sync just completed: refresh folders and the message list once so
    // newly synced data appears without waiting for the 30s cadence.
    await loadMailboxesState(false);
    await loadMessages(true);
  }

  function scheduleRefresh() {
    if (refreshDisposed) return;
    if (refreshTimer) clearTimeout(refreshTimer);
    const delay = needsSyncPolling() ? SYNC_ACTIVE_REFRESH_MS : NORMAL_REFRESH_MS;
    refreshTimer = setTimeout(async () => {
      refreshTimer = null;
      if (!document.hidden) await scheduledRefresh();
      scheduleRefresh();
    }, delay);
  }

  // Context switches load a fresh list.
  $effect(() => {
    const key = contextKey;
    if (key === lastContextKey) return;
    lastContextKey = key;
    // Drop the previous view immediately so the new context never shows stale
    // messages while its request is in flight.
    listSeq += 1;
    moreSeq += 1;
    messages = [];
    nextCursor = null;
    restoreThreadExpansion(key);
    listError = '';
    listLoaded = false;
    listLoading = true;
    loadingMore = false;
    exhausted = false;
    moreError = '';
    providerErrors = [];
    selectedIds = new Set();
    selectMode = false;
    if (menuOpen) {
      menuOpen = false;
      menuMessage = null;
      menuTrigger = null;
    }
    restorePending = readScroll(key);
    void loadMessages(false);
  });

  // Any route change (including browser back/forward) closes the context menu.
  $effect(() => {
    const href = router.route.href;
    if (href === lastMenuHref) return;
    lastMenuHref = href;
    if (menuOpen) {
      menuOpen = false;
      menuMessage = null;
      menuTrigger = null;
    }
  });

  // Browser back / in-app back from reader restores list scroll.
  $effect(() => {
    const id = selectedId;
    if (prevSelected && !id) {
      const pos = readScroll(contextKey);
      restorePending = pos;
      void tick().then(() => applyPendingScroll());
    }
    prevSelected = id;
  });

  function applyPendingScroll() {
    if (restorePending === null || !listViewport) return;
    listViewport.scrollTop = restorePending;
    restorePending = null;
  }

  function nearListBottom(): boolean {
    const el = listViewport;
    if (!el) return false;
    return el.scrollHeight - el.scrollTop - el.clientHeight < 240;
  }

  function maybeAutoLoad() {
    if (listLoading || loadingMore || exhausted || listError || moreError || providerErrors.length > 0) return;
    if (!nearListBottom()) return;
    void loadMore(true);
  }

  async function loadMessages(silent: boolean, merge = false) {
    const token = ++listSeq;
    const ctx = { mailboxId, folderId, folderRole, filter };
    const ctxKey = `${ctx.mailboxId || 'all'}|${ctx.folderId || ctx.folderRole}|${ctx.filter}`;
    const focusedId = (document.activeElement as HTMLElement | null)?.getAttribute('data-message-row') || '';
    if (!silent) {
      listLoading = true;
      listError = '';
    }
    try {
      const params: Parameters<typeof api.messages.list>[0] = {
        limit: pageSize,
        filter: ctx.filter === 'all' ? undefined : ctx.filter,
        mailboxId: ctx.mailboxId || undefined,
        threaded: true
      };
      if (ctx.folderId) params.folderId = ctx.folderId;
      else params.folderRole = 'inbox';
      const res = await api.messages.list(params);
      if (token !== listSeq || ctxKey !== contextKey) return;
      const rawRows = res.threads?.length
        ? res.threads.flatMap((thread) => thread.messages || [])
        : (res.messages || []);
      const rows = rawRows.map((m) => ({
        ...m,
        mailboxName: m.mailboxName || '',
        mailboxEmail: m.mailboxEmail || ''
      }));
      if (merge) {
        const seen = new Set<string>();
        const merged: MessageRow[] = [];
        for (const m of rows) {
          if (seen.has(m.id)) continue;
          seen.add(m.id);
          merged.push(m);
        }
        for (const m of messages) {
          if (seen.has(m.id) || !matchesFilter(m, ctx.filter)) continue;
          seen.add(m.id);
          merged.push(m);
        }
        messages = merged;
      } else {
        messages = rows;
        nextCursor = res.nextCursor ?? null;
        exhausted = Boolean(res.exhausted);
        moreError = '';
        providerErrors = [];
        moreSeq += 1;
        loadingMore = false;
      }
      if (merge && !nextCursor) nextCursor = res.nextCursor ?? null;
      listError = '';
      listLoaded = true;
      listLoading = false;
      // Drop stale selections.
      const valid = new Set(messages.map((m) => m.id));
      const nextSel = new Set([...selectedIds].filter((id) => valid.has(id)));
      if (nextSel.size !== selectedIds.size) selectedIds = nextSel;
      await tick();
      if (focusedId) {
        const row = document.querySelector<HTMLElement>(`[data-message-row="${CSS.escape(focusedId)}"]`);
        row?.focus({ preventScroll: true });
      }
      if (!merge) applyPendingScroll();
      maybeAutoLoad();
    } catch (err) {
      if (token !== listSeq || ctxKey !== contextKey) return;
      listLoading = false;
      listError = localizeError(err);
    }
  }

  // Load the next page of the current list. The server serves it from the
  // local cache first and only reaches out to providers when the cache has no
  // older rows for this scope.
  async function loadMore(auto = false) {
    if (loadingMore || listLoading || listError || exhausted) return;
    if (auto && (moreError || providerErrors.length > 0)) return;
    const token = listSeq;
    const seq = ++moreSeq;
    const ctxKey = contextKey;
    const ctxFilter = filter;
    const ctxMailboxId = mailboxId;
    const ctxFolderId = folderId;
    const ctxMailboxName = selectedMailbox?.name || '';
    const ctxMailboxEmail = selectedMailbox?.email || '';
    const last = messages[messages.length - 1];
    const cursor = nextCursor;
    loadingMore = true;
    moreError = '';
    providerErrors = [];
    let added = 0;
    let canContinue = false;
    try {
      const params: Parameters<typeof api.messages.list>[0] = {
        limit: pageSize,
        filter: ctxFilter === 'all' ? undefined : ctxFilter,
        mailboxId: ctxMailboxId || undefined,
        fallback: true,
        threaded: true
      };
      if (ctxFolderId) params.folderId = ctxFolderId;
      else params.folderRole = 'inbox';
      if (cursor) {
        params.beforeTime = cursor.beforeTime;
        params.beforeId = cursor.beforeId;
      } else if (last) {
        params.beforeTime = last.receivedAt;
        params.beforeId = last.id;
      }
      const res = await api.messages.list(params);
      if (token !== listSeq || ctxKey !== contextKey || seq !== moreSeq) return;
      const rawRows = res.threads?.length
        ? res.threads.flatMap((thread) => thread.messages || [])
        : (res.messages || []);
      const rows = rawRows.map((m) => ({
        ...m,
        mailboxName: m.mailboxName || ctxMailboxName,
        mailboxEmail: m.mailboxEmail || ctxMailboxEmail
      }));
      const seen = new Set(messages.map((m) => m.id));
      const fresh = rows.filter((m) => !seen.has(m.id));
      if (fresh.length > 0) messages = [...messages, ...fresh];
      nextCursor = res.nextCursor ?? null;
      added = fresh.length;
      exhausted = Boolean(res.exhausted);
      providerErrors = res.providerErrors || [];
      canContinue = added > 0 && !exhausted && providerErrors.length === 0;
    } catch (err) {
      if (token !== listSeq || ctxKey !== contextKey || seq !== moreSeq) return;
      moreError = localizeError(err);
    } finally {
      if (seq === moreSeq) loadingMore = false;
    }
    if (canContinue && token === listSeq && ctxKey === contextKey && seq === moreSeq) {
      await tick();
      maybeAutoLoad();
    }
  }

  async function manualRefresh() {
    if (refreshing || listSyncing) return;
    refreshing = true;
    try {
      const ids = mailboxId ? [mailboxId] : mailboxes.map((m) => m.id);
      const results = ids.length
        ? await Promise.allSettled(ids.map((id) => api.mailboxes.refresh(id)))
        : [];
      const failed = results.filter((r) => r.status === 'rejected').length;
      if (results.some((r) => r.status === 'fulfilled')) {
        announceSyncStarted();
        void statusStore.refresh({ fresh: true }).catch(() => {});
      }
      await loadMailboxesState(false);
      if (failed > 0) {
        app.toast({ title: t('list.errorTitle'), description: `${failed}/${ids.length}`, variant: 'warning' });
      }
      // The refresh endpoint starts the run and returns immediately; the
      // message list is reloaded once polling sees the run finish.
      if (!needsSyncPolling()) await loadMessages(true);
      scheduleRefresh();
    } finally {
      refreshing = false;
    }
  }

  function saveListScroll() {
    if (listViewport) saveScroll(contextKey, listViewport.scrollTop);
  }

  function onListScroll() {
    if (listViewport) saveScroll(contextKey, listViewport.scrollTop);
    maybeAutoLoad();
  }

  function openMessage(id: string) {
    if (selectMode) {
      toggleSelect(id, !selectedIds.has(id));
      return;
    }
    saveListScroll();
    router.navigate(buildHref({ message: id }));
  }

  function closeMessage() {
    const pos = readScroll(contextKey);
    router.navigate(buildHref({ message: null }), { replace: true });
    restorePending = pos;
    void tick().then(() => applyPendingScroll());
  }

  function selectUnified() {
    saveListScroll();
    mobileSidebarOpen = false;
    const qs = new URLSearchParams();
    if (filter !== 'all') qs.set('filter', filter);
    if (selectedId) qs.set('message', selectedId);
    router.navigate(qs.toString() ? `/?${qs.toString()}` : '/');
  }

  function selectMailbox(m: MailboxView, f: string = 'all') {
    saveListScroll();
    mobileSidebarOpen = false;
    const qs = new URLSearchParams();
    qs.set('mailboxId', m.id);
    qs.set('folderRole', 'inbox');
    // Expanding a mailbox only changes the list context; keep the open message
    // visible in the reader until the user explicitly picks another one.
    if (selectedId) qs.set('message', selectedId);
    const nf = f === 'unread' || f === 'flagged' ? f : 'all';
    if (nf !== 'all') qs.set('filter', nf);
    router.navigate(`/?${qs.toString()}`);
  }

  function selectFolder(m: MailboxView, f: Folder) {
    saveListScroll();
    mobileSidebarOpen = false;
    const qs = new URLSearchParams();
    qs.set('mailboxId', m.id);
    qs.set('folderId', f.id);
    qs.set('folderRole', f.role || 'other');
    if (filter !== 'all') qs.set('filter', filter);
    if (selectedId) qs.set('message', selectedId);
    router.navigate(`/?${qs.toString()}`);
  }

  function setFilter(next: Filter) {
    saveListScroll();
    router.navigate(buildHref({ filter: next === 'all' ? null : next }));
  }

  function toggleCollapse() {
    sidebarCollapsed = !sidebarCollapsed;
    try { localStorage.setItem('mail.sidebarCollapsed', sidebarCollapsed ? '1' : '0'); } catch { /* ignore */ }
  }

  function openCompose() {
    mobileSidebarOpen = false;
    if (mailboxId) {
      router.navigate(`/compose?mailboxId=${encodeURIComponent(mailboxId)}`);
      return;
    }
    if (mailboxes.length === 0) {
      router.navigate('/compose');
      return;
    }
    if (mailboxes.length === 1) {
      router.navigate(`/compose?mailboxId=${encodeURIComponent(mailboxes[0].id)}`);
      return;
    }
    composePickerOpen = true;
  }

  function pickComposeMailbox(id: string) {
    composePickerOpen = false;
    router.navigate(`/compose?mailboxId=${encodeURIComponent(id)}`);
  }

  function setSidebarWidth(next: number) {
    sidebarWidth = next;
    saveStoredWidth(SIDEBAR_WIDTH_KEY, next);
  }

  function resetSidebarWidth() {
    sidebarWidth = SIDEBAR_DEFAULT;
    saveStoredWidth(SIDEBAR_WIDTH_KEY, SIDEBAR_DEFAULT);
  }

  function setListWidth(next: number) {
    listWidth = next;
    saveStoredWidth(LIST_WIDTH_KEY, next);
  }

  function resetListWidth() {
    listWidth = LIST_DEFAULT;
    saveStoredWidth(LIST_WIDTH_KEY, LIST_DEFAULT);
  }

  function openIdentitySettings(m: MailboxView, focus: 'identity' | 'folders') {
    router.navigate(`/settings/identity?mailboxId=${encodeURIComponent(m.id)}&focus=${focus}`);
  }

  function openMailboxConnection() {
    router.navigate('/settings/connections');
  }

  async function refreshMailbox(m: MailboxView) {
    try {
      await api.mailboxes.refresh(m.id);
      announceSyncStarted();
      await loadMailboxesState(false);
      scheduleRefresh();
    } catch (err) {
      app.toast({
        title: t('actions.actionFailed', { reason: localizeError(err) }),
        variant: 'destructive'
      });
    }
  }

  function toggleSelect(id: string, checked: boolean) {
    const next = new Set(selectedIds);
    if (checked) next.add(id);
    else next.delete(id);
    selectedIds = next;
  }

  const EXPANDED_THREADS_KEY = 'mail.expandedThreads.v1';

  function readExpandedStore(): Record<string, string[]> {
    try {
      const raw = sessionStorage.getItem(EXPANDED_THREADS_KEY);
      if (!raw) return {};
      const parsed = JSON.parse(raw);
      return parsed && typeof parsed === 'object' ? parsed : {};
    } catch {
      return {};
    }
  }

  function restoreThreadExpansion(key: string) {
    const stored = readExpandedStore()[key];
    expandedThreads = new Set(Array.isArray(stored) ? stored : []);
  }

  function saveThreadExpansion() {
    try {
      const store = readExpandedStore();
      store[contextKey] = [...expandedThreads];
      sessionStorage.setItem(EXPANDED_THREADS_KEY, JSON.stringify(store));
    } catch { /* ignore */ }
  }

  function toggleThread(key: string) {
    const next = new Set(expandedThreads);
    if (next.has(key)) next.delete(key);
    else next.add(key);
    expandedThreads = next;
    saveThreadExpansion();
  }

  function threadSelection(group: ThreadGroup): { all: boolean; some: boolean } {
    const count = group.messages.filter((m) => selectedIds.has(m.id)).length;
    return { all: count === group.messages.length, some: count > 0 && count < group.messages.length };
  }

  function toggleThreadSelect(group: ThreadGroup, checked: boolean) {
    const next = new Set(selectedIds);
    for (const m of group.messages) {
      if (checked) next.add(m.id);
      else next.delete(m.id);
    }
    selectedIds = next;
  }

  function clearSelection() {
    selectedIds = new Set();
    selectMode = false;
  }

  function submitQuickSearch() {
    const q = quickSearch.trim();
    const qs = new URLSearchParams({ ran: '1' });
    if (q) qs.set('q', q);
    if (mailboxId) qs.set('mailboxId', mailboxId);
    if (folderId) qs.set('folderId', folderId);
    router.navigate(`/search?${qs.toString()}`);
  }

  function openAdvancedSearch() {
    advancedInitial = {
      upstream: false,
      q: quickSearch.trim(),
      matchAny: false,
      conditions: [newConditionDraft()],
      localMailboxId: mailboxId,
      localFolderId: folderId,
      selectedMailboxes: mailboxes.map((m) => m.id)
    };
    advancedOpen = true;
  }

  function submitAdvancedSearch(state: SearchFormState) {
    router.navigate(`/search?${buildSearchParams(state, true).toString()}`);
  }

  function openContextMenu(event: MouseEvent, msg: MessageRow) {
    event.preventDefault();
    menuTrigger = null;
    menuMessage = msg;
    menuX = event.clientX;
    menuY = event.clientY;
    menuOpen = true;
  }

  function openMoreMenu(event: MouseEvent, msg: MessageRow) {
    event.preventDefault();
    event.stopPropagation();
    if (menuOpen && menuMessage?.id === msg.id && menuTrigger === event.currentTarget) {
      menuOpen = false;
      menuMessage = null;
      menuTrigger = null;
      return;
    }
    const rect = (event.currentTarget as HTMLElement).getBoundingClientRect();
    menuTrigger = event.currentTarget as HTMLElement;
    menuMessage = msg;
    menuX = rect.right;
    menuY = rect.bottom + 4;
    menuOpen = true;
  }

  function menuOp(msg: MessageRow, op: SingleOp) {
    void (async () => {
      const result = await mutateMessage(msg, op);
      if (!result.ok) {
        app.toast({ title: t('actions.actionFailed', { reason: result.reason }), variant: 'destructive' });
      }
    })();
  }

  async function startDraftAction(msg: MessageRow, action: 'reply' | 'reply_all' | 'forward') {
    try {
      const draft = await api.drafts.createFromMessage(msg.id, action, msg.mailboxId);
      router.navigate(`/compose?id=${encodeURIComponent(draft.id)}`);
    } catch (err) {
      app.toast({ title: t('actions.draftFailed', { reason: localizeError(err) }), variant: 'destructive' });
    }
  }

  function mutationErrorReason(r?: { error?: string; unsupported?: boolean }): string {
    if (!r) return t('error.generic');
    if (r.unsupported) return t('error.unsupported');
    const raw = (r.error || '').trim();
    if (!raw) return t('error.generic');
    const lower = raw.toLowerCase();
    if (lower.includes('unsupported') || lower.includes('not supported')) return t('error.unsupported');
    if (lower.includes('not_found') || lower.includes('not found')) return t('error.notFound');
    if (lower.includes('forbidden') || lower.includes('permission')) return t('error.forbidden');
    if (lower.includes('conflict')) return t('error.conflict');
    if (lower.includes('rate limit') || lower.includes('too many')) return t('error.rateLimited');
    if (lower.includes('timeout')) return t('error.timeout');
    return raw;
  }

  function applySingleMutation(id: string, op: SingleOp) {
    const removes = op === 'archive' || op === 'trash' || op === 'move' || op === 'junk' || op === 'not_junk';
    let next = messages.map((m) => {
      if (m.id !== id) return m;
      if (op === 'read') return { ...m, unread: false };
      if (op === 'unread') return { ...m, unread: true };
      if (op === 'flag') return { ...m, flagged: true };
      if (op === 'unflag') return { ...m, flagged: false };
      if (op === 'junk') return { ...m, junk: true };
      if (op === 'not_junk') return { ...m, junk: false };
      return m;
    });
    if (removes) next = next.filter((m) => m.id !== id);
    else if (filter === 'unread' && op === 'read') next = next.filter((m) => m.id !== id);
    else if (filter === 'flagged' && op === 'unflag') next = next.filter((m) => m.id !== id);
    messages = next;
    if (selectedIds.has(id)) {
      const sel = new Set(selectedIds);
      sel.delete(id);
      selectedIds = sel;
    }
    if (selectedId === id && (op === 'archive' || op === 'trash')) closeMessage();
  }

  async function mutateMessage(
    msg: MessageRow,
    op: SingleOp,
    folderId?: string,
    folderName?: string
  ): Promise<{ ok: boolean; reason: string }> {
    const ctxKey = contextKey;
    try {
      const res = await api.messages.mutate({
        ids: [msg.id],
        op,
        ...(op === 'move' && folderId ? { folderId } : {})
      });
      const r = res.results?.find((x) => x.id === msg.id) ?? res.results?.[0];
      if (!r || !r.ok) {
        return { ok: false, reason: mutationErrorReason(r) };
      }
      if (ctxKey === contextKey) applySingleMutation(msg.id, op);
      void loadMailboxesState(false);
      if (op === 'junk') app.toast({ title: t('actions.markedJunk'), variant: 'success', duration: 2400 });
      else if (op === 'not_junk') app.toast({ title: t('actions.markedNotJunk'), variant: 'success', duration: 2400 });
      else if (op === 'archive') app.toast({ title: t('actions.archived'), variant: 'success', duration: 2400 });
      else if (op === 'trash') app.toast({ title: t('actions.trashed'), variant: 'success', duration: 2400 });
      else if (op === 'move') {
        app.toast({
          title: t('actions.movedTo', { folder: folderName || t('actions.moveTitle') }),
          variant: 'success',
          duration: 2400
        });
      }
      return { ok: true, reason: '' };
    } catch (err) {
      return { ok: false, reason: localizeError(err) };
    }
  }

  async function loadMoveFolders(msg: MessageRow) {
    const token = ++moveSeq;
    moveLoading = true;
    moveError = '';
    try {
      const res = await api.mailboxes.folders(msg.mailboxId);
      if (token !== moveSeq) return;
      moveFolders = res.folders || [];
    } catch (err) {
      if (token !== moveSeq) return;
      moveError = localizeError(err);
    } finally {
      if (token === moveSeq) moveLoading = false;
    }
  }

  function openMoveDialog(msg: MessageRow) {
    moveMessage = msg;
    moveFolders = [];
    moveError = '';
    moveBusy = '';
    moveOpen = true;
    void loadMoveFolders(msg);
  }

  function retryMoveFolders() {
    if (!moveMessage) return;
    void loadMoveFolders(moveMessage);
  }

  async function chooseMoveFolder(f: Folder) {
    if (!moveMessage || moveBusy) return;
    const msg = moveMessage;
    moveBusy = f.id;
    moveError = '';
    const result = await mutateMessage(msg, 'move', f.id, folderDisplayName(f));
    moveBusy = '';
    if (result.ok) {
      moveOpen = false;
      moveMessage = null;
    } else {
      moveError = t('actions.actionFailed', { reason: result.reason });
    }
  }

  async function runBatch(op: BatchOp) {
    if (batchBusy || selectedIds.size === 0) return;
    const ids = [...selectedIds];
    batchBusy = true;
    try {
      const res = await api.messages.mutate({ ids, op });
      const results = res.results || [];
      const okIds = new Set<string>();
      const failed: { id: string; label: string; reason: string }[] = [];
      for (const id of ids) {
        const r = results.find((x) => x.id === id);
        if (r?.ok) {
          okIds.add(id);
        } else {
          const row = messages.find((m) => m.id === id);
          failed.push({
            id,
            label: row?.subject || t('list.noSubject'),
            reason: r?.error || (r?.unsupported ? t('error.unsupported') : t('error.generic'))
          });
        }
      }
      let nextRows = messages.map((m) => {
        if (!okIds.has(m.id)) return m;
        if (op === 'read') return { ...m, unread: false };
        if (op === 'unread') return { ...m, unread: true };
        if (op === 'flag') return { ...m, flagged: true };
        if (op === 'unflag') return { ...m, flagged: false };
        return m;
      });
      if (op === 'archive' || op === 'trash' || op === 'junk') nextRows = nextRows.filter((m) => !okIds.has(m.id));
      if (filter === 'unread' && op === 'read') nextRows = nextRows.filter((m) => !okIds.has(m.id));
      if (filter === 'flagged' && op === 'unflag') nextRows = nextRows.filter((m) => !okIds.has(m.id));
      messages = nextRows;
      selectedIds = new Set();
      selectMode = false;
      if (selectedId && okIds.has(selectedId) && (op === 'archive' || op === 'trash')) {
        closeMessage();
      }
      if (failed.length) {
        batchResult = { open: true, ok: okIds.size, failed };
      } else {
        app.toast({ title: t('list.batchResultAllOk', { ok: okIds.size }), variant: 'success', duration: 2600 });
      }
      void loadMailboxesState(false);
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      batchBusy = false;
    }
  }

  function handleReaderChanged(ev: { id: string; op: string; folderId?: string }) {
    if (ev.op === 'open') {
      openMessage(ev.id);
      return;
    }
    if (ev.op === 'archive' || ev.op === 'trash' || ev.op === 'move') {
      messages = messages.filter((m) => m.id !== ev.id);
    } else {
      messages = messages.map((m) => {
        if (m.id !== ev.id) return m;
        if (ev.op === 'read') return { ...m, unread: false };
        if (ev.op === 'unread') return { ...m, unread: true };
        if (ev.op === 'flag') return { ...m, flagged: true };
        if (ev.op === 'unflag') return { ...m, flagged: false };
        return m;
      });
      if (filter === 'unread' && ev.op === 'read') messages = messages.filter((m) => m.id !== ev.id);
      if (filter === 'flagged' && ev.op === 'unflag') messages = messages.filter((m) => m.id !== ev.id);
    }
    void loadMailboxesState(false);
  }

  async function resumeWorkers() {
    try {
      await api.maintenance.resumeWorkers();
      await statusStore.refresh({ fresh: true }).catch(() => null);
      await loadMailboxesState(false);
      app.toast({ title: t('settings.maintenance.resumed'), variant: 'success' });
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    }
  }

  async function logout() {
    await app.logout();
  }

  function dismissNotice() {
    noticeDismissed = true;
    router.navigate(buildHref({ notice: null }), { replace: true });
  }

  function openSettings(section = 'appearance') {
    mobileSidebarOpen = false;
    router.navigate(`/settings/${section}`);
  }

  function folderUnsupportedReason(op: string): string {
    if (op === 'read' || op === 'unread') return t('reader.unsupported.flags');
    if (op === 'archive') return t('reader.unsupported.archive');
    if (op === 'trash') return t('reader.unsupported.trash');
    return t('error.unsupported');
  }
</script>

<svelte:head><title>{listTitle} · {t('common.appName')}</title></svelte:head>

<div class={cn(
  'mail-shell',
  singlePane && 'single-pane',
  singlePane && selectedId && 'show-reader',
  mobileSidebarOpen && 'sidebar-open'
)} style={`--sidebar-w:${effectiveSidebarWidth}px;--list-w:${effectiveListWidth}px`}>
  {#if sidebarDocked}
    <MailSidebar
      {mailboxes}
      {status}
      {mailboxId}
      {folderId}
      {folderRole}
      {filter}
      {dateFormat}
      {timeZone}
      {draftCount}
      collapsed={sidebarCollapsed}
      onunified={selectUnified}
      ondrafts={() => router.navigate('/drafts')}
      onmailbox={selectMailbox}
      onfolder={selectFolder}
      oncompose={openCompose}
      onsearch={() => router.navigate('/search')}
      onconnect={() => openSettings('connections')}
      onsettings={() => openSettings()}
      oneditidentity={(m) => openIdentitySettings(m, 'identity')}
      oneditfolders={(m) => openIdentitySettings(m, 'folders')}
      onrefreshmailbox={(m) => { void refreshMailbox(m); }}
      onmailboxconnection={openMailboxConnection}
      onlogout={logout}
      onresumeWorkers={resumeWorkers}
      oncollapse={toggleCollapse}
    />
  {/if}
  {#if sidebarDocked && !sidebarCollapsed}
    <PaneSplitter
      value={effectiveSidebarWidth}
      min={SIDEBAR_MIN}
      max={sidebarMaxWidth}
      label={t('layout.resizeSidebar')}
      onsize={setSidebarWidth}
      onreset={resetSidebarWidth}
    />
  {/if}

  {#if mobileSidebarOpen}
    <div class="fixed inset-0 z-40 flex" role="dialog" aria-modal="true" aria-label={t('sidebar.mailboxes')}>
      <button type="button" class="absolute inset-0 cursor-default bg-black/45" onclick={() => { mobileSidebarOpen = false; }} aria-label={t('common.close')}></button>
      <div class="relative z-10 h-full">
        <MailSidebar
          {mailboxes}
          {status}
          {mailboxId}
          {folderId}
          {folderRole}
          {filter}
          {dateFormat}
          {timeZone}
          {draftCount}
          mobile
          onclose={() => { mobileSidebarOpen = false; }}
          onunified={selectUnified}
          ondrafts={() => { mobileSidebarOpen = false; router.navigate('/drafts'); }}
          onmailbox={selectMailbox}
          onfolder={selectFolder}
          oncompose={openCompose}
          onsearch={() => { mobileSidebarOpen = false; router.navigate('/search'); }}
          onconnect={() => openSettings('connections')}
          onsettings={() => openSettings()}
          oneditidentity={(m) => openIdentitySettings(m, 'identity')}
          oneditfolders={(m) => openIdentitySettings(m, 'folders')}
          onrefreshmailbox={(m) => { void refreshMailbox(m); }}
          onmailboxconnection={openMailboxConnection}
          onlogout={logout}
          onresumeWorkers={resumeWorkers}
        />
      </div>
    </div>
  {/if}

  {#if showList}
    <section class="list-pane" aria-label={listTitle}>
      <header class="pane-head list-head">
        {#if sidebarDrawer || singlePane}
          <IconButton label={t('app.menu')} onclick={() => { mobileSidebarOpen = true; }}>
            <Menu class="size-4" aria-hidden="true" />
          </IconButton>
        {/if}
        <h1 class="pane-title" title={listSubtitle}>{listTitle}</h1>
        <span class="head-spacer"></span>
        <IconButton label={syncBusy ? t('sidebar.refreshing') : t('sidebar.refresh')} onclick={manualRefresh} disabled={syncBusy}>
          <RefreshCw class={cn('size-4', syncBusy && 'animate-spin')} aria-hidden="true" />
        </IconButton>
        <IconButton label={t('sidebar.compose')} onclick={openCompose}>
          <Pencil class="size-4" aria-hidden="true" />
        </IconButton>
      </header>

      {#if syncNotices.length > 0}
        <div class="sync-notices">
          {#each syncNotices as m (m.id)}
            <SyncProgress mailbox={m} showName={unified} />
          {/each}
        </div>
      {/if}

      <div class="list-tools">
        <form class="search-box" role="search" onsubmit={(e) => { e.preventDefault(); submitQuickSearch(); }}>
          <Search aria-hidden="true" />
          <input type="search" bind:value={quickSearch} placeholder={t('sidebar.search')} aria-label={t('sidebar.search')} />
          <IconButton label={t('search.advanced.open')} size="sm" className="search-box-action" onclick={openAdvancedSearch}>
            <SlidersHorizontal class="size-4" aria-hidden="true" />
          </IconButton>
        </form>
      </div>

      <div class="tabs-row">
        <div class="tabs" role="tablist" aria-label={t('search.filters')}>
          {#each [{ v: 'all', label: t('list.filterAll') }, { v: 'unread', label: t('list.filterUnread') }, { v: 'flagged', label: t('list.filterFlagged') }] as item (item.v)}
            <button
              type="button"
              role="tab"
              aria-selected={filter === item.v}
              class={cn('tab', filter === item.v && 'active')}
              onclick={() => setFilter(item.v as Filter)}
            >
              {item.label}
            </button>
          {/each}
        </div>
        <IconButton
          label={t('list.selectMode')}
          size="sm"
          active={selectMode}
          onclick={() => { selectMode = !selectMode; if (!selectMode) selectedIds = new Set(); }}
        >
          <CheckCheck class="size-4" aria-hidden="true" />
        </IconButton>
      </div>

      {#if selectedIds.size > 0}
        <div class="batch-bar" role="toolbar" aria-label={t('list.selectedCount', { count: selectedIds.size })}>
          <span class="font-medium text-foreground">{t('list.selectedCount', { count: selectedIds.size })}</span>
          <span class="flex-1"></span>
          <IconButton label={t('list.batchRead')} size="sm" disabled={batchBusy} onclick={() => runBatch('read')}>
            <MailOpen class="size-3.5" aria-hidden="true" />
          </IconButton>
          <IconButton label={t('list.batchUnread')} size="sm" disabled={batchBusy} onclick={() => runBatch('unread')}>
            <Mail class="size-3.5" aria-hidden="true" />
          </IconButton>
          <IconButton label={t('list.batchFlag')} size="sm" disabled={batchBusy} onclick={() => runBatch('flag')}>
            <Star class="size-3.5" aria-hidden="true" />
          </IconButton>
          <IconButton label={t('list.batchUnflag')} size="sm" disabled={batchBusy} onclick={() => runBatch('unflag')}>
            <StarOff class="size-3.5" aria-hidden="true" />
          </IconButton>
          <IconButton label={t('list.batchArchive')} size="sm" disabled={batchBusy} onclick={() => runBatch('archive')}>
            <Archive class="size-3.5" aria-hidden="true" />
          </IconButton>
          <IconButton label={t('list.batchTrash')} size="sm" disabled={batchBusy} onclick={() => runBatch('trash')}>
            <Trash2 class="size-3.5" aria-hidden="true" />
          </IconButton>
          {#if folderRole !== 'junk'}
            <IconButton label={t('actions.batchJunk')} size="sm" disabled={batchBusy} onclick={() => runBatch('junk')}>
              <ShieldX class="size-3.5" aria-hidden="true" />
            </IconButton>
          {/if}
          <IconButton label={t('list.clearSelection')} size="sm" disabled={batchBusy} onclick={clearSelection}>
            <X class="size-3.5" aria-hidden="true" />
          </IconButton>
        </div>
      {/if}

      {#if notice === 'message_unavailable' && !noticeDismissed}
        <Banner variant="warning" className="mx-3 mt-2">
          {#snippet actions()}<IconButton label={t('common.dismiss')} size="sm" onclick={dismissNotice}><X class="size-3.5" aria-hidden="true" /></IconButton>{/snippet}
          <span class="min-w-0 flex-1">{t('main.noticeUnavailable')}</span>
        </Banner>
      {/if}

      {#if listError && messages.length > 0}
        <Banner variant="destructive" className="mx-3 mt-2">
          {#snippet actions()}<Button variant="outline" size="sm" onclick={() => loadMessages(false)}>{t('list.retry')}</Button>{/snippet}
          <span class="min-w-0 flex-1">{listError}</span>
        </Banner>
      {/if}

      <ScrollArea className="min-h-0 flex-1" viewportClass="message-scroll" bind:viewport={listViewport} onscroll={onListScroll}>
        {#if listLoading && messages.length === 0}
          <div class="flex flex-col gap-2.5 px-1 py-1" aria-label={t('actions.listLoading')}>
            <div class="flex items-center justify-center gap-2 py-1 text-xs text-muted-foreground" role="status" aria-live="polite">
              <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
              <span>{t('actions.listLoading')}</span>
            </div>
            {#each Array(7) as _, i (i)}
              <div class="rounded-[var(--radius)] border border-border bg-card p-3">
                <div class="flex items-center justify-between gap-3"><Skeleton className="h-3.5 w-28" /><Skeleton className="h-3 w-16" /></div>
                <Skeleton className="mt-2 h-4 w-3/4" />
                <Skeleton className="mt-2 h-3 w-1/2" />
              </div>
            {/each}
          </div>
        {:else if listError && messages.length === 0}
          <div class="empty-state">
            <span class="empty-icon"><WifiOff class="size-5" aria-hidden="true" /></span>
            <p class="empty-title">{t('list.errorTitle')}</p>
            <p class="empty-sub">{listError}</p>
            <Button variant="outline" size="sm" className="mt-3" onclick={() => loadMessages(false)}>{t('list.retry')}</Button>
          </div>
        {:else if messages.length === 0}
          {#if moreError}
            <div class="empty-state">
              <span class="empty-icon"><WifiOff class="size-5" aria-hidden="true" /></span>
              <p class="empty-title">{t('list.errorTitle')}</p>
              <p class="empty-sub">{moreError}</p>
              <Button variant="outline" size="sm" className="mt-3" onclick={() => loadMore(false)}>{t('list.retry')}</Button>
            </div>
          {:else if providerErrors.length > 0}
            <div class="empty-state">
              <span class="empty-icon"><WifiOff class="size-5" aria-hidden="true" /></span>
              <p class="empty-title">{t('list.errorTitle')}</p>
              <p class="empty-sub">{t('list.providerLoadFailed', { names: providerNames() })}</p>
              <Button variant="outline" size="sm" className="mt-3" onclick={() => loadMore(false)}>{t('list.retry')}</Button>
            </div>
          {:else if !exhausted}
            <div class="flex items-center justify-center gap-2 py-6 text-xs text-muted-foreground" role="status" aria-live="polite">
              <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
              <span>{t('list.loadingMore')}</span>
            </div>
          {:else}
            <div class="empty-state">
              <span class="empty-icon"><Inbox class="size-5" aria-hidden="true" /></span>
              <p class="empty-title">{filter !== 'all' ? t('list.emptyFilterTitle') : t('list.emptyTitle')}</p>
              <p class="empty-sub">{filter !== 'all' ? t('list.emptyFilterBody') : t('list.emptyBody')}</p>
              {#if filter !== 'all'}
                <Button variant="outline" size="sm" className="mt-3" onclick={() => setFilter('all')}>{t('search.clear')}</Button>
              {/if}
            </div>
          {/if}
        {:else}
          {#if listLoading}
            <div class="flex items-center justify-center gap-2 px-1 pb-1 pt-2 text-xs text-muted-foreground" role="status">
              <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
              <span>{t('actions.listLoading')}</span>
            </div>
          {/if}
          <div class={cn('message-list', selectMode && 'select-mode')} role="list">
            {#each threadGroups as group (group.key)}
              {@const expanded = expandedThreads.has(group.key)}
              {@const older = expanded ? group.messages.slice(0, -1).reverse() : []}
              <div class="thread-group" role="group" data-thread-key={group.key}>
                {#each [group.latest, ...older] as msg, idx (msg.id)}
                  {@const isSummary = idx === 0}
                  {@const hasThread = isSummary && group.messages.length > 1}
                  {@const shownUnread = isSummary ? group.unreadCount > 0 : msg.unread}
                  {@const shownFlagged = isSummary ? group.flaggedCount > 0 : msg.flagged}
                  {@const shownAttach = isSummary ? group.hasAttachments : Boolean(msg.hasAttachments)}
                  <div
                    role="listitem"
                    class={cn(
                      'message-card',
                      shownUnread && 'unread',
                      idx > 0 && 'thread-child',
                      selectedId === msg.id && 'selected'
                    )}
                    data-message-card={msg.id}
                    oncontextmenu={(e) => openContextMenu(e, msg)}
                  >
                    {#if hasThread}
                      <button
                        type="button"
                        class="thread-toggle"
                        aria-expanded={expanded}
                        aria-label={expanded ? t('list.collapseThread', { count: group.messages.length }) : t('list.expandThread', { count: group.messages.length })}
                        title={expanded ? t('list.collapseThread', { count: group.messages.length }) : t('list.expandThread', { count: group.messages.length })}
                        onclick={() => toggleThread(group.key)}
                        onkeydown={(e) => {
                          if (e.key === 'ArrowRight' && !expanded) {
                            e.preventDefault();
                            toggleThread(group.key);
                          } else if (e.key === 'ArrowLeft' && expanded) {
                            e.preventDefault();
                            toggleThread(group.key);
                          }
                        }}
                      >
                        {#if expanded}
                          <ChevronDown class="size-4" aria-hidden="true" />
                        {:else}
                          <ChevronRight class="size-4" aria-hidden="true" />
                        {/if}
                      </button>
                    {:else}
                      <span class="thread-toggle-spacer" aria-hidden="true"></span>
                    {/if}
                    {#if selectMode}
                      <div class="msg-check">
                        {#if hasThread}
                          {@const sel = threadSelection(group)}
                          <Checkbox
                            checked={sel.all}
                            indeterminate={sel.some}
                            ariaLabel={t('list.selectThread', { count: group.messages.length, subject: group.latest.subject || t('list.noSubject') })}
                            onCheckedChange={(v) => toggleThreadSelect(group, v)}
                          />
                        {:else}
                          <Checkbox
                            checked={selectedIds.has(msg.id)}
                            ariaLabel={t('list.selectMessage', { subject: msg.subject || t('list.noSubject') })}
                            onCheckedChange={(v) => toggleSelect(msg.id, v)}
                          />
                        {/if}
                      </div>
                    {/if}
                    <button
                      type="button"
                      data-message-row={msg.id}
                      class="msg-main"
                      aria-current={selectedId === msg.id ? 'true' : undefined}
                      onclick={() => openMessage(msg.id)}
                    >
                      <span class="msg-top">
                        <span class="msg-unread-dot" aria-hidden="true"></span>
                        <span class="msg-sender">{msg.fromName || msg.fromAddress}</span>
                        {#if shownUnread}<span class="sr-only">{t('list.unread')}</span>{/if}
                        {#if hasThread}
                          <span class="thread-count" title={t('list.threadMessages', { count: group.messages.length })}>{t('list.threadCount', { count: group.messages.length })}</span>
                        {/if}
                        <span class="msg-flags">
                          {#if shownFlagged}<Star class="size-3.5 fill-current text-foreground" role="img" aria-label={t('list.flagged')} />{/if}
                          {#if shownAttach}<Paperclip class="size-3.5" role="img" aria-label={t('list.hasAttachment')} />{/if}
                        </span>
                        <span class="msg-time" title={formatDate(msg.receivedAt, dateFormat, timeZone)}>{formatMessageDate(msg.receivedAt, relativeDates, dateFormat, timeZone, clock.now, currentLocale())}</span>
                      </span>
                      <span class="msg-subject-row">
                        <span class="msg-subject">{msg.subject || t('list.noSubject')}</span>
                        {#if msg.phishing}
                          <Badge variant="destructive" className="shrink-0">{t('list.phishing')}</Badge>
                        {:else if msg.junk}
                          <Badge variant="warning" className="shrink-0">{t('list.junk')}</Badge>
                        {/if}
                      </span>
                      <span class="msg-snippet">{msg.snippet || ''}</span>
                    </button>
                    <button
                      type="button"
                      class="inline-flex h-7 w-7 shrink-0 items-center justify-center self-start rounded-[var(--radius-sm)] text-muted-foreground transition-colors hover:bg-background hover:text-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--foreground)]"
                      aria-label={t('actions.openMenu', { subject: msg.subject || t('list.noSubject') })}
                      aria-haspopup="menu"
                      aria-expanded={menuOpen && menuMessage?.id === msg.id}
                      title={t('common.more')}
                      onclick={(e) => openMoreMenu(e, msg)}
                    >
                      <MoreHorizontal class="size-4" aria-hidden="true" />
                    </button>
                  </div>
                {/each}
              </div>
            {/each}
          </div>

          <!-- Boundary actions -->
          {#if !listLoading}
            <div class="flex flex-col gap-2 px-1 py-3">
              {#if moreError}
                <p class="text-center text-xs text-destructive" role="alert">{moreError}</p>
                <Button variant="outline" size="sm" onclick={() => loadMore(false)}>{t('list.retry')}</Button>
              {:else if providerErrors.length > 0}
                <p class="text-center text-xs text-destructive" role="alert">{t('list.providerLoadFailed', { names: providerNames() })}</p>
                <Button variant="outline" size="sm" onclick={() => loadMore(false)}>{t('list.retry')}</Button>
              {:else if loadingMore}
                <div class="flex items-center justify-center gap-2 py-1 text-xs text-muted-foreground" role="status" aria-live="polite">
                  <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
                  <span>{t('list.loadingMore')}</span>
                </div>
              {:else if !exhausted}
                <Button variant="outline" size="sm" onclick={() => loadMore(false)}>{t('list.loadMore')}</Button>
              {:else}
                <p class="text-center text-xs text-muted-foreground">{t('list.noMore')}</p>
              {/if}
            </div>
          {/if}
        {/if}
      </ScrollArea>
    </section>
  {/if}

  {#if showList && showReader && !singlePane}
    <PaneSplitter
      value={effectiveListWidth}
      min={LIST_MIN}
      max={maxListWidth}
      label={t('layout.resizeList')}
      onsize={setListWidth}
      onreset={resetListWidth}
    />
  {/if}

  {#if showReader}
    <section
      class="reader-pane"
      data-reader-pane
      aria-label={selectedId ? t('reader.messageActions') : t('common.appName')}
    >
      <ReaderPane
        messageId={selectedId}
        searchScopeMailboxId={mailboxId}
        showBack={singlePane && Boolean(selectedId)}
        onback={closeMessage}
        onchanged={handleReaderChanged}
        onclose={closeMessage}
      />
    </section>
  {/if}
</div>

<!-- Message context menu -->
<MessageContextMenu
  bind:open={menuOpen}
  x={menuX}
  y={menuY}
  label={t('actions.menuLabel')}
  items={menuItems}
  trigger={menuTrigger}
  onclose={() => { menuMessage = null; menuTrigger = null; }}
/>

<!-- Move to folder dialog -->
<Dialog
  bind:open={moveOpen}
  title={t('actions.moveTitle')}
  description={moveMessage ? t('actions.moveDescription', { subject: moveMessage.subject || t('list.noSubject') }) : ''}
  size="sm"
  onOpenChange={(open) => {
    if (!open) {
      moveSeq += 1;
      moveBusy = '';
      moveMessage = null;
    }
  }}
>
  {#if moveLoading}
    <div class="flex items-center gap-2 text-xs text-muted-foreground" role="status">
      <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
      {t('actions.moveLoading')}
    </div>
  {:else if moveError && moveFolders.length === 0}
    <div class="flex flex-col gap-2">
      <Banner variant="destructive">{moveError}</Banner>
      <div class="flex justify-end">
        <Button variant="outline" size="sm" onclick={retryMoveFolders}>{t('common.retry')}</Button>
      </div>
    </div>
  {:else if moveFolders.length === 0}
    <p class="text-xs text-muted-foreground">{t('actions.moveEmpty')}</p>
  {:else}
    <div class="flex flex-col gap-2">
      {#if moveError}<Banner variant="destructive">{moveError}</Banner>{/if}
      <div class="grid max-h-64 gap-1 overflow-y-auto">
        {#each moveFolders as f (f.id)}
          {@const current = Boolean(moveMessage?.folderIds?.includes(f.id))}
          <button
            type="button"
            class="flex items-center justify-between gap-2 rounded-md border border-border px-2.5 py-1.5 text-left text-xs hover:bg-accent disabled:opacity-50"
            disabled={Boolean(moveBusy) || current}
            onclick={() => chooseMoveFolder(f)}
          >
            <span class="flex min-w-0 flex-col">
              <span class="truncate">{folderDisplayName(f)}</span>
              {#if current}
                <span class="text-[0.7rem] text-muted-foreground">{t('actions.currentFolder')}</span>
              {/if}
            </span>
            {#if moveBusy === f.id}
              <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
            {:else}
              <FolderInput class="size-3.5 text-muted-foreground" aria-hidden="true" />
            {/if}
          </button>
        {/each}
      </div>
      <div class="flex justify-end">
        <Button variant="secondary" size="sm" onclick={() => { moveOpen = false; }}>{t('common.cancel')}</Button>
      </div>
    </div>
  {/if}
</Dialog>

<AdvancedSearchDialog
  bind:open={advancedOpen}
  {mailboxes}
  initial={advancedInitial}
  onSearch={submitAdvancedSearch}
/>

<ComposeMailboxPicker
  bind:open={composePickerOpen}
  {mailboxes}
  defaultMailboxId={composeDefaultMailboxId}
  onpick={pickComposeMailbox}
/>

<!-- Batch result dialog -->
<Dialog bind:open={batchResult.open} title={t('list.batchResultTitle')} size="md">
  <div class="flex flex-col gap-3">
    <div class={batchResult.failed.length ? 'banner banner-warning' : 'banner banner-success'} role="status">
      {#if batchResult.failed.length}
        <TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      {:else}
        <CheckCircle2 class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      {/if}
      <span>{t('list.batchResultOk', { ok: batchResult.ok, failed: batchResult.failed.length })}</span>
    </div>
    {#if batchResult.failed.length}
      <ul class="flex max-h-64 flex-col gap-1 overflow-y-auto">
        {#each batchResult.failed as f (f.id)}
          <li class="rounded-md border border-border bg-muted/30 px-2.5 py-1.5 text-xs">
            <p class="font-medium">{f.label}</p>
            <p class="mt-0.5 text-muted-foreground">{f.reason}</p>
          </li>
        {/each}
      </ul>
    {/if}
    <div class="flex justify-end">
      <Button variant="secondary" onclick={() => { batchResult.open = false; }}>{t('common.close')}</Button>
    </div>
  </div>
</Dialog>
