<script module lang="ts">
  import { api as listApi } from '$lib/api';
  import { resources as resourceStore } from '$lib/resources.svelte';
  import { InboxCache, inboxContextKey } from '$lib/inbox-cache';
  import { readScroll, saveScroll } from '$lib/state.svelte';

  // Module-level list cache subscribed to the shared resource events so
  // reset/purge clear cached lists immediately even between page mounts.
  const inboxCache = new InboxCache({
    list: (query) => listApi.messages.list(query),
    subscribe: (handler) => resourceStore.subscribe(handler),
    readScroll,
    writeScroll: saveScroll
  });
</script>

<script lang="ts">
  import { onMount, tick, untrack } from 'svelte';
  import { api, type Folder, type MailboxView, type MessageRow, type SettingsResponse } from '$lib/api';
  import { t, localizeError, folderRoleLabel, currentLocale, providerName } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { announceSyncStarted } from '$lib/sync-bus';
  import { putComposePreload } from '$lib/compose-preload';
  import { statusStore } from '$lib/status.svelte';
  import { resources, type ResourceEvent } from '$lib/resources.svelte';
  import type { InboxContext, InboxSnapshot } from '$lib/inbox-cache';
  import { cn, formatDate, formatMessageDate } from '$lib/utils';
  import { clock } from '$lib/clock.svelte';
  import MailSidebar from '$lib/components/MailSidebar.svelte';
  import ReaderPane from '$lib/components/ReaderPane.svelte';
  import PaneSplitter from '$lib/components/PaneSplitter.svelte';
  import ComposeMailboxPicker from '$lib/components/ComposeMailboxPicker.svelte';
  import DraftsWorkspace from '$lib/pages/DraftsWorkspace.svelte';
  import SearchWorkspace from '$lib/pages/SearchWorkspace.svelte';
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
    Archive, Trash2, Paperclip, TriangleAlert, LoaderCircle, X, CheckCircle2,
    Settings, WifiOff, CheckCheck, MoreHorizontal, Reply, ReplyAll, Forward,
    FolderInput, ShieldX, ShieldCheck, SlidersHorizontal, ChevronRight, ChevronDown
  } from '@lucide/svelte';

  type Filter = 'all' | 'unread' | 'flagged';
  type BatchOp = 'read' | 'unread' | 'flag' | 'unflag' | 'archive' | 'trash' | 'junk';
  type SingleOp = 'read' | 'unread' | 'flag' | 'unflag' | 'archive' | 'trash' | 'junk' | 'not_junk' | 'move';
  type ActiveViewTarget =
    | { scope: 'unified-inbox' }
    | { scope: 'folder'; mailboxId: string; folderId: string };
  type ThreadGroup = {
    key: string;
    messages: MessageRow[];
    latest: MessageRow;
    unreadCount: number;
    flaggedCount: number;
    hasAttachments: boolean;
  };
  const mailboxes = $derived(resources.mailboxes ?? []);
  let mailboxesFailed = $state(false);
  const mailboxesLoading = $derived(resources.mailboxes === null && !mailboxesFailed);
  const draftCount = $derived(resources.draftCount);
  const status = $derived(statusStore.summary);
  const statusMailboxes = $derived(status?.mailboxes ?? []);
  let messages = $state.raw<MessageRow[]>([]);
  let expandedThreads = $state<Set<string>>(new Set());
  let listLoading = $state(true);
  let listError = $state('');
  let loadingMore = $state(false);
  let exhausted = $state(false);
  let moreError = $state('');
  let providerErrors = $state<{ mailboxId: string; mailboxName?: string; mailboxEmail?: string; error: string }[]>([]);
  let refreshing = $state(false);
  let activeStalled = $state(false);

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
  let drawerEl = $state<HTMLDivElement | null>(null);
  let mobileSidebarOpen = $state(false);
  let sidebarCollapsed = $state(false);
  let sidebarAnimating = $state(false);
  let paneEnter = $state<'' | 'reader' | 'list'>('');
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
  let pageSizeReady = $state(false);
  let dateFormat = $state('yyyy-MM-dd HH:mm');
  let relativeDates = $state(true);
  let timeZone = $state('');

  let lastContextKey = '';
  let currentKey = '';
  let lastMenuHref = '';
  let restorePending: number | null = null;
  let prevSelected: string | null = null;
  let mediaQuery: MediaQueryList | null = null;
  let noticeDismissed = $state(false);
  let sidebarAnimTimer: ReturnType<typeof setTimeout> | undefined;
  let paneEnterTimer: ReturnType<typeof setTimeout> | undefined;
  let drawerOpener: HTMLElement | null = null;
  let drawerWasOpen = false;
  let prevActiveReaderId: string | null | undefined;

  // URL-derived context
  const mailboxId = $derived(router.route.query.get('mailboxId') || '');
  const folderId = $derived(router.route.query.get('folderId') || '');
  const folderRole = $derived(router.route.query.get('folderRole') || 'inbox');
  const rawFilter = $derived(router.route.query.get('filter') || 'all');
  const filter = $derived<Filter>(rawFilter === 'unread' || rawFilter === 'flagged' ? rawFilter : 'all');
  const selectedId = $derived(router.route.query.get('message') || null);
  const notice = $derived(router.route.query.get('notice') || '');
  const draftsMode = $derived(router.route.path === '/drafts');
  const searchMode = $derived(router.route.path === '/search');
  const selectedDraftId = $derived(router.route.query.get('draft') || null);
  const activeReaderId = $derived(draftsMode ? selectedDraftId : selectedId);

  // Single-pane list <-> reader switches get one entry animation. The first
  // observed value is the initial route, so page load stays still.
  $effect(() => {
    const id = activeReaderId;
    if (prevActiveReaderId === undefined) {
      prevActiveReaderId = id;
      return;
    }
    if (id === prevActiveReaderId) return;
    const wasOpen = prevActiveReaderId !== null;
    prevActiveReaderId = id;
    // Switching directly between two messages keeps the reader mounted; only
    // list <-> reader changes are pane switches.
    if ((id !== null) === wasOpen) return;
    paneEnter = id ? 'reader' : 'list';
    if (paneEnterTimer) clearTimeout(paneEnterTimer);
    paneEnterTimer = setTimeout(() => {
      paneEnter = '';
      paneEnterTimer = undefined;
    }, 240);
  });

  // The drawer stays mounted while it is applicable so both open and close
  // animate. Move focus into it on open and back to the opener on close.
  $effect(() => {
    if (mobileSidebarOpen) {
      drawerWasOpen = true;
      void tick().then(() => {
        if (!mobileSidebarOpen) return;
        drawerEl?.focus({ preventScroll: true });
      });
      return;
    }
    if (!drawerWasOpen) return;
    drawerWasOpen = false;
    const target = drawerOpener;
    drawerOpener = null;
    if (target?.isConnected) {
      void tick().then(() => {
        if (!mobileSidebarOpen && target.isConnected) target.focus({ preventScroll: true });
      });
    }
  });

  const unified = $derived(!mailboxId && !folderId);
  const singlePane = $derived(isNarrow || layout === 'single');
  const contextKey = $derived(inboxContextKey({ mailboxId, folderId, folderRole, filter }));

  // Current active view heartbeat: each tab registers the list view it shows
  // so realtime updates can be scoped to what is open on screen.
  const activeViewId = loadActiveViewId();
  const ACTIVE_VIEW_INTERVAL_MS = 30000;
  let pageVisible = $state(typeof document === 'undefined' ? true : !document.hidden);
  let activeViewTimer: ReturnType<typeof setInterval> | null = null;
  let activeViewKey = '';
  let activeViewWasVisible = false;
  let activeViewSent = false;
  let activeViewCurrent: ActiveViewTarget | null = null;
  let activeViewPump: Promise<unknown> = Promise.resolve();

  const activeViewTarget = $derived.by<ActiveViewTarget | null>(() => {
    if (draftsMode || searchMode) return null;
    if (!mailboxId && !folderId) {
      return folderRole === 'inbox' ? { scope: 'unified-inbox' } : null;
    }
    if (mailboxId && folderId) {
      return { scope: 'folder', mailboxId, folderId };
    }
    if (mailboxId && !folderId && folderRole === 'inbox') {
      const mailbox = mailboxes.find((m) => m.id === mailboxId);
      const inbox = (mailbox?.folders || []).find(
        (f) => f.role === 'inbox' || (f.name || '').toUpperCase() === 'INBOX'
      );
      if (inbox) return { scope: 'folder', mailboxId, folderId: inbox.id };
      return { scope: 'unified-inbox' };
    }
    return null;
  });

  function loadActiveViewId(): string {
    const storageKey = 'mail.activeViewId.v1';
    const valid = /^[A-Za-z0-9_-]{1,128}$/;
    try {
      const existing = sessionStorage.getItem(storageKey);
      if (existing && valid.test(existing)) return existing;
    } catch { /* Storage unavailable. */ }
    let id = '';
    try {
      if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
        id = crypto.randomUUID();
      }
    } catch { /* Fall through to time-based id. */ }
    if (!id) {
      id = `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}-${Math.random().toString(36).slice(2, 10)}`;
    }
    try {
      sessionStorage.setItem(storageKey, id);
    } catch { /* Storage unavailable. */ }
    return id;
  }

  function activeViewSignature(target: ActiveViewTarget): string {
    return target.scope === 'folder'
      ? `folder|${target.mailboxId}|${target.folderId}`
      : 'unified-inbox';
  }

  function stopActiveViewTimer() {
    if (activeViewTimer !== null) {
      clearInterval(activeViewTimer);
      activeViewTimer = null;
    }
  }

  function startActiveViewTimer() {
    if (activeViewTimer !== null) return;
    activeViewTimer = setInterval(() => {
      if (document.hidden) {
        stopActiveViewTimer();
        return;
      }
      if (activeViewCurrent) putActiveView(activeViewCurrent);
    }, ACTIVE_VIEW_INTERVAL_MS);
  }

  function putActiveView(target: ActiveViewTarget) {
    activeViewSent = true;
    activeViewPump = activeViewPump
      .then(() => api.activeView.put(activeViewId, target))
      .catch(() => undefined);
  }

  function deleteActiveView() {
    if (!activeViewSent) return;
    activeViewSent = false;
    activeViewPump = activeViewPump
      .then(() => api.activeView.remove(activeViewId, { keepalive: true }))
      .catch(() => undefined);
  }

  $effect(() => {
    const target = activeViewTarget;
    const visible = pageVisible;
    const key = target ? activeViewSignature(target) : '';
    activeViewCurrent = target;
    if (key === activeViewKey && visible === activeViewWasVisible) return;
    const keyChanged = key !== activeViewKey;
    const becameVisible = visible && !activeViewWasVisible;
    activeViewKey = key;
    activeViewWasVisible = visible;
    stopActiveViewTimer();
    if (!target) {
      if (keyChanged) deleteActiveView();
      return;
    }
    if (!visible) return;
    if (keyChanged || becameVisible) {
      putActiveView(target);
      startActiveViewTimer();
    }
  });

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
  const pageTitle = $derived(searchMode ? t('search.title') : draftsMode ? t('drafts.title') : listTitle);
  const showReader = $derived(!singlePane || Boolean(activeReaderId));
  const showList = $derived(!singlePane || !activeReaderId);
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
  const activeSync = $derived(statusMailboxes.filter((m) => Boolean(m.progress) || Boolean(m.running)));
  const pendingInitial = $derived(
    status?.workersPaused
      ? []
      : statusMailboxes.filter((m) => m.state === 'active' && !m.lastError && (m.initialSync || !m.lastSuccessAt))
  );
  const selectedStatus = $derived(statusMailboxes.find((m) => m.id === mailboxId) || null);
  const listSyncing = $derived(
    selectedStatus
      ? Boolean(selectedStatus.progress) || Boolean(selectedStatus.running)
      : activeSync.length > 0
  );
  const syncBusy = $derived(refreshing || listSyncing);
  const syncNotices = $derived.by(() => {
    const scoped = mailboxId ? (selectedStatus ? [selectedStatus] : []) : statusMailboxes;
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
        id: 'select',
        label: t('list.selectMode'),
        icon: CheckCheck,
        onSelect: () => selectMessageForBatch(msg.id)
      },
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
        icon: Star,
        iconClass: msg.flagged ? 'fill-current' : undefined,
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

  const peekedSettings = resources.peekSettings();
  if (peekedSettings) applySettings(peekedSettings);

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
    const onVisibility = () => { pageVisible = !document.hidden; };
    document.addEventListener('visibilitychange', onVisibility);
    const drawerQuery = window.matchMedia('(max-width: 1120px)');
    sidebarDrawer = drawerQuery.matches;
    const onDrawerMq = (e: MediaQueryListEvent) => {
      sidebarDrawer = e.matches;
      mobileSidebarOpen = false;
    };
    drawerQuery.addEventListener('change', onDrawerMq);
    try {
      sidebarCollapsed = localStorage.getItem('mail.sidebarCollapsed') === '1';
    } catch { /* ignore */ }

    void loadGlobalSettings();
    refreshMailboxes();
    const stopResources = resources.subscribe(handleResourceEvent);
    const stopCache = inboxCache.subscribe(handleCacheChange);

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
        if (draftsMode || searchMode) return;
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
        const input = document.querySelector<HTMLInputElement>('[data-mail-search-input]');
        if (input) {
          input.focus();
          input.select();
          return;
        }
        if (!searchMode) router.navigate('/search');
      }
    };
    window.addEventListener('keydown', onKey);

    return () => {
      mediaQuery?.removeEventListener('change', onMq);
      document.removeEventListener('visibilitychange', onVisibility);
      drawerQuery?.removeEventListener('change', onDrawerMq);
      window.removeEventListener('resize', onWinResize);
      window.removeEventListener('keydown', onKey);
      stopResources();
      stopCache();
      inboxCache.deactivate();
      releaseStatus();
      stopActiveViewTimer();
      deleteActiveView();
      if (sidebarAnimTimer) clearTimeout(sidebarAnimTimer);
      if (paneEnterTimer) clearTimeout(paneEnterTimer);
    };
  });

  function settingsValue(resp: SettingsResponse, key: string, fallback: unknown): unknown {
    const item = resp.snapshot?.items?.[key];
    if (item && item.value !== undefined) return item.value;
    const def = resp.definitions?.find((d) => d.key === key);
    return def?.value !== undefined ? def.value : fallback;
  }

  function applySettings(resp: SettingsResponse | undefined) {
    if (!resp) return;
    const get = (key: string, fallback: unknown) => settingsValue(resp, key, fallback);
    const lang = String(get('appearance.language', 'zh-CN'));
    const theme = String(get('appearance.theme', 'system'));
    const density = String(get('appearance.density', 'comfortable'));
    app.applyAppearance({ language: lang, theme, density });
    const l = String(get('appearance.layout', 'auto'));
    layout = l === 'split' || l === 'single' ? l : 'auto';
    const ps = Number(get('appearance.pageSize', 50));
    const nextPageSize = Number.isFinite(ps) ? Math.max(10, Math.min(200, ps)) : 50;
    const changed = !pageSizeReady || nextPageSize !== pageSize;
    pageSize = nextPageSize;
    pageSizeReady = true;
    if (changed) inboxCache.setLimit(nextPageSize);
    dateFormat = String(get('appearance.dateFormat', 'yyyy-MM-dd HH:mm'));
    relativeDates = Boolean(get('appearance.relativeDates', true));
    timeZone = String(get('appearance.timeZone', ''));
    composeDefaultMailboxId = String(get('compose.defaultMailboxId', '') || '');
  }

  async function loadGlobalSettings() {
    try {
      const resp = await resources.getSettings();
      applySettings(resp);
    } catch {
      // Defaults suffice when settings are unavailable.
    }
  }

  function currentContext(): InboxContext {
    return {
      mailboxId,
      folderId,
      folderRole,
      filter,
      mailboxName: selectedMailbox?.name || '',
      mailboxEmail: selectedMailbox?.email || ''
    };
  }

  function refreshMailboxes() {
    mailboxesFailed = false;
    void resources.getMailboxes().then(
      () => { mailboxesFailed = false; },
      () => { if (resources.mailboxes === null) mailboxesFailed = true; }
    );
  }

  function resetListView() {
    messages = [];
    exhausted = false;
    loadingMore = false;
    moreError = '';
    providerErrors = [];
    listError = '';
    activeStalled = false;
    selectedIds = new Set();
    selectMode = false;
    if (menuOpen) {
      menuOpen = false;
      menuMessage = null;
      menuTrigger = null;
    }
  }

  function activateContext() {
    resetListView();
    restoreThreadExpansion(contextKey);
    const limit = pageSizeReady ? pageSize : undefined;
    const snap = inboxCache.activate(currentContext(), limit);
    currentKey = snap.key;
    restorePending = snap.scrollTop;
    applySnapshot(snap);
    void inboxCache.revalidateActive();
  }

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
    if (document.hidden || listLoading || loadingMore || exhausted || listError || moreError || providerErrors.length > 0 || activeStalled) return;
    if (!nearListBottom()) return;
    void loadMore(true);
  }

  function applySnapshot(snap: InboxSnapshot) {
    if (snap.key !== currentKey) return;
    const active = document.activeElement as HTMLElement | null;
    const focusedId = active?.getAttribute('data-message-row') || '';
    messages = snap.rows;
    exhausted = snap.exhausted;
    providerErrors = snap.providerErrors;
    loadingMore = snap.loadingMore;
    listLoading = snap.loading;
    listError = snap.error != null ? localizeError(snap.error) : '';
    moreError = snap.moreError != null ? localizeError(snap.moreError) : '';
    activeStalled = snap.stalled || snap.refreshing;
    if (selectedIds.size > 0) {
      const valid = new Set(snap.rows.map((m) => m.id));
      const nextSel = new Set([...selectedIds].filter((id) => valid.has(id)));
      if (nextSel.size !== selectedIds.size) selectedIds = nextSel;
    }
    void tick().then(() => {
      if (currentKey !== snap.key || currentKey !== inboxCache.activeContextKey) return;
      if (restorePending !== null && snap.loaded) applyPendingScroll();
      if (focusedId) {
        const row = document.querySelector<HTMLElement>(`[data-message-row="${CSS.escape(focusedId)}"]`);
        row?.focus({ preventScroll: true });
      }
      maybeAutoLoad();
    });
  }

  function retryList() {
    void inboxCache.revalidateActive({ force: true });
  }

  function clearVisibleList() {
    resetListView();
    listLoading = false;
  }

  function handleCacheChange(key: string, reason: string) {
    if (draftsMode || searchMode || key !== currentKey || reason === 'reset' || reason === 'purge') return;
    const snap = inboxCache.snapshot(key);
    if (snap) applySnapshot(snap);
  }

  function handleResourceEvent(ev: ResourceEvent) {
    if (draftsMode || searchMode) {
      if (ev.kind === 'mailboxes' || ev.kind === 'mail' || ev.kind === 'resume' || ev.kind === 'purge') {
        if (!document.hidden) refreshMailboxes();
      }
      if (ev.kind === 'resume' && !document.hidden) void loadGlobalSettings();
      else if (ev.kind === 'settings' && !document.hidden && !ev.mailboxId && ev.op !== 'privacy') void loadGlobalSettings();
      return;
    }
    switch (ev.kind) {
      case 'reset':
        clearVisibleList();
        break;
      case 'purge':
        if (ev.op === 'body') return;
        if (ev.op === 'remove' && mailboxId === ev.mailboxId) {
          clearVisibleList();
          router.navigate('/', { replace: true });
        } else if (!ev.mailboxId || !mailboxId || mailboxId === ev.mailboxId) {
          if (document.hidden) clearVisibleList();
          else activateContext();
        }
        if (!document.hidden) refreshMailboxes();
        break;
      case 'mail':
      case 'mailboxes':
      case 'resume':
        if (document.hidden) return;
        refreshMailboxes();
        if (ev.kind === 'resume') {
          void loadGlobalSettings();
          if (!inboxCache.activeSnapshot()) activateContext();
          else maybeAutoLoad();
        }
        if (!ev.mailboxId || !mailboxId || ev.mailboxId === mailboxId) void inboxCache.revalidateActive();
        break;
      case 'settings':
        if (!document.hidden && !ev.mailboxId && ev.op !== 'privacy') void loadGlobalSettings();
        break;
      default:
        break;
    }
  }

  // Context switches load the cached list synchronously, then revalidate it
  // only when it is stale or dirty.
  $effect(() => {
    if (draftsMode || searchMode) {
      lastContextKey = '';
      return;
    }
    const key = contextKey;
    if (key === lastContextKey) return;
    lastContextKey = key;
    untrack(() => activateContext());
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
    if (draftsMode || searchMode) {
      prevSelected = id;
      return;
    }
    if (prevSelected && !id) {
      const pos = inboxCache.getScroll(contextKey);
      restorePending = pos;
      void tick().then(() => {
        applyPendingScroll();
        maybeAutoLoad();
      });
    }
    prevSelected = id;
  });

  async function loadMore(auto = false) {
    if (loadingMore || listLoading || listError || exhausted) return;
    if (auto && (moreError || providerErrors.length > 0 || activeStalled)) return;
    await inboxCache.loadMoreActive();
  }

  async function manualRefresh() {
    if (refreshing || listSyncing) return;
    refreshing = true;
    const key = currentKey;
    const revision = inboxCache.activeRevision;
    const session = resources.epoch;
    try {
      const ids = mailboxId ? [mailboxId] : mailboxes.map((m) => m.id);
      const results = ids.length
        ? await Promise.allSettled(ids.map((id) => api.mailboxes.refresh(id)))
        : [];
      if (session !== resources.epoch) return;
      statusStore.flushSyncHints();
      const failed = results.filter((r) => r.status === 'rejected').length;
      if (revision === inboxCache.activeRevision && results.some((r) => r.status === 'fulfilled')) {
        announceSyncStarted();
      }
      if (failed > 0) {
        app.toast({ title: t('list.errorTitle'), description: `${failed}/${ids.length}`, variant: 'warning' });
      }
      // A fast sync can deliver its completion event before the POST returns.
      if (inboxCache.activeContextKey === key && revision === inboxCache.activeRevision && !document.hidden) {
        await inboxCache.revalidateActive({ force: true });
      }
    } finally {
      refreshing = false;
    }
  }

  function saveListScroll() {
    if (listViewport) inboxCache.setScroll(contextKey, listViewport.scrollTop);
  }

  function onListScroll() {
    saveListScroll();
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
    const pos = inboxCache.getScroll(contextKey);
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

  function openMobileSidebar() {
    const active = document.activeElement;
    drawerOpener = active instanceof HTMLElement && !active.closest('.drawer') ? active : null;
    mobileSidebarOpen = true;
  }

  function toggleCollapse() {
    const restoreFocus = document.activeElement instanceof Element &&
      document.activeElement.closest('[data-sidebar-toggle]') !== null &&
      document.activeElement.matches(':focus-visible');
    sidebarCollapsed = !sidebarCollapsed;
    try { localStorage.setItem('mail.sidebarCollapsed', sidebarCollapsed ? '1' : '0'); } catch { /* ignore */ }
    sidebarAnimating = true;
    if (sidebarAnimTimer) clearTimeout(sidebarAnimTimer);
    sidebarAnimTimer = setTimeout(() => {
      sidebarAnimating = false;
      sidebarAnimTimer = undefined;
    }, 240);
    if (restoreFocus) {
      void tick().then(() => {
        document.querySelector<HTMLElement>('.sidebar [data-sidebar-toggle]')?.focus({ preventScroll: true });
      });
    }
  }

  function openCompose() {
    mobileSidebarOpen = false;
    if (draftsMode) {
      const returnTo = router.route.query.get('draftQ') || router.route.query.get('draftMailbox')
        ? buildDraftsReturnHref()
        : '/drafts';
      const draftMailbox = router.route.query.get('draftMailbox') || '';
      if (draftMailbox) {
        router.navigate(`/compose?mailboxId=${encodeURIComponent(draftMailbox)}&returnTo=${encodeURIComponent(returnTo)}`);
        return;
      }
      if (mailboxes.length === 0) {
        router.navigate(`/compose?returnTo=${encodeURIComponent(returnTo)}`);
        return;
      }
      if (mailboxes.length === 1) {
        router.navigate(`/compose?mailboxId=${encodeURIComponent(mailboxes[0].id)}&returnTo=${encodeURIComponent(returnTo)}`);
        return;
      }
      composePickerOpen = true;
      return;
    }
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
    const qs = new URLSearchParams({ mailboxId: id });
    if (draftsMode) qs.set('returnTo', buildDraftsReturnHref());
    router.navigate(`/compose?${qs.toString()}`);
  }

  function buildDraftsReturnHref(): string {
    const qs = new URLSearchParams();
    const q = router.route.query.get('draftQ') || '';
    const mailbox = router.route.query.get('draftMailbox') || '';
    if (q) qs.set('draftQ', q);
    if (mailbox) qs.set('draftMailbox', mailbox);
    const value = qs.toString();
    return value ? `/drafts?${value}` : '/drafts';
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
    const section = focus === 'identity' ? 'compose' : 'mailboxes';
    router.navigate(`/settings/${section}?mailboxId=${encodeURIComponent(m.id)}&focus=${focus}`);
  }

  function openMailboxConnection() {
    router.navigate('/settings/mailboxes');
  }

  async function refreshMailbox(m: MailboxView) {
    try {
      await api.mailboxes.refresh(m.id);
      announceSyncStarted();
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

  function selectMessageForBatch(id: string) {
    selectMode = true;
    const next = new Set(selectedIds);
    next.add(id);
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
      const created = await api.drafts.createFromMessage(msg.id, action, msg.mailboxId);
      putComposePreload(created);
      router.navigate(`/compose?id=${encodeURIComponent(created.id)}`);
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

  async function mutateMessage(
    msg: MessageRow,
    op: SingleOp,
    folderId?: string,
    folderName?: string
  ): Promise<{ ok: boolean; reason: string }> {
    const handle = inboxCache.optimisticActive([msg.id], op);
    try {
      const res = await api.messages.mutate({
        ids: [msg.id],
        op,
        ...(op === 'move' && folderId ? { folderId } : {})
      }, msg.mailboxId);
      const r = res.results?.find((x) => x.id === msg.id) ?? res.results?.[0];
      if (!r || !r.ok) {
        handle?.rollback();
        return { ok: false, reason: mutationErrorReason(r) };
      }
      handle?.commit();
      if (selectedId === msg.id && (op === 'archive' || op === 'trash' || op === 'move' || op === 'junk' || op === 'not_junk')) closeMessage();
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
      handle?.rollback();
      return { ok: false, reason: localizeError(err) };
    }
  }

  async function loadMoveFolders(msg: MessageRow, force = false) {
    const token = ++moveSeq;
    moveLoading = true;
    moveError = '';
    try {
      const folders = await resources.getFolders(msg.mailboxId, force);
      if (token !== moveSeq) return;
      moveFolders = folders;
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
    void loadMoveFolders(moveMessage, true);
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
    const selected = messages.filter((m) => selectedIds.has(m.id));
    const labels = new Map(selected.map((m) => [m.id, m.subject || t('list.noSubject')]));
    const scopes = new Set(selected.map((m) => m.mailboxId));
    const handle = inboxCache.optimisticActive(ids, op);
    batchBusy = true;
    try {
      const res = await api.messages.mutate({ ids, op }, scopes.size === 1 ? selected[0].mailboxId : undefined);
      const results = res.results || [];
      const okIds = new Set<string>();
      const failedIds: string[] = [];
      const failed: { id: string; label: string; reason: string }[] = [];
      for (const id of ids) {
        const r = results.find((x) => x.id === id);
        if (r?.ok) {
          okIds.add(id);
        } else {
          failedIds.push(id);
          failed.push({
            id,
            label: labels.get(id) || t('list.noSubject'),
            reason: r?.error || (r?.unsupported ? t('error.unsupported') : t('error.generic'))
          });
        }
      }
      if (failedIds.length === 0) handle?.commit();
      else {
        handle?.commit([...okIds]);
        handle?.rollback(failedIds);
      }
      if (selectedId && okIds.has(selectedId) && (op === 'archive' || op === 'trash')) {
        closeMessage();
      }
      if (failed.length) {
        batchResult = { open: true, ok: okIds.size, failed };
      } else {
        app.toast({ title: t('list.batchResultAllOk', { ok: okIds.size }), variant: 'success', duration: 2600 });
      }
    } catch (err) {
      handle?.rollback();
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      clearSelection();
      batchBusy = false;
    }
  }

  function handleReaderChanged(ev: { id: string; op: string }) {
    if (ev.op === 'open') {
      openMessage(ev.id);
    }
  }

  async function resumeWorkers() {
    try {
      await api.maintenance.resumeWorkers();
      await statusStore.refreshSummary(true);
      await resources.getMailboxes().catch(() => null);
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

  function openSettings(section = 'interface') {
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

<svelte:head><title>{pageTitle} · {t('common.appName')}</title></svelte:head>

<div class={cn(
  'mail-shell',
  singlePane && 'single-pane',
  singlePane && activeReaderId && 'show-reader',
  sidebarAnimating && 'sidebar-animating',
  paneEnter && `pane-enter-${paneEnter}`
)} style={`--sidebar-w:${effectiveSidebarWidth}px;--list-w:${effectiveListWidth}px`}>
  {#if sidebarDocked}
    <MailSidebar
      {mailboxes}
      {status}
      loading={mailboxesLoading}
      failed={mailboxesFailed}
      onretry={refreshMailboxes}
      {mailboxId}
      {folderId}
      {folderRole}
      {filter}
      {dateFormat}
      {timeZone}
      {draftCount}
      draftsSelected={draftsMode}
      searchSelected={searchMode}
      collapsed={sidebarCollapsed}
      onunified={selectUnified}
      ondrafts={() => { mobileSidebarOpen = false; router.navigate('/drafts'); }}
      onmailbox={selectMailbox}
      onfolder={selectFolder}
      oncompose={openCompose}
      onsearch={() => router.navigate('/search')}
      onconnect={() => openSettings('mailboxes')}
      onshortcut={(section) => openSettings(section)}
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

  {#if !sidebarDocked}
    <div
      bind:this={drawerEl}
      class={cn('drawer', mobileSidebarOpen && 'open')}
      role={mobileSidebarOpen ? 'dialog' : undefined}
      aria-modal={mobileSidebarOpen ? 'true' : undefined}
      aria-hidden={!mobileSidebarOpen}
      aria-label={t('sidebar.mailboxes')}
      inert={!mobileSidebarOpen}
      tabindex="-1"
    >
      <button type="button" class="drawer-scrim" onclick={() => { mobileSidebarOpen = false; }} aria-label={t('common.close')} tabindex="-1"></button>
      <div class="drawer-panel">
        <MailSidebar
          {mailboxes}
          {status}
          loading={mailboxesLoading}
          failed={mailboxesFailed}
          onretry={refreshMailboxes}
          {mailboxId}
          {folderId}
          {folderRole}
          {filter}
          {dateFormat}
          {timeZone}
          {draftCount}
          draftsSelected={draftsMode}
          searchSelected={searchMode}
          mobile
          onclose={() => { mobileSidebarOpen = false; }}
          onunified={selectUnified}
          ondrafts={() => { mobileSidebarOpen = false; router.navigate('/drafts'); }}
          onmailbox={selectMailbox}
          onfolder={selectFolder}
          oncompose={openCompose}
          onsearch={() => { mobileSidebarOpen = false; router.navigate('/search'); }}
          onconnect={() => openSettings('mailboxes')}
          onshortcut={(section) => openSettings(section)}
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

  {#if draftsMode}
    <DraftsWorkspace
      {mailboxes}
      {singlePane}
      {dateFormat}
      {relativeDates}
      {timeZone}
      listWidth={effectiveListWidth}
      {maxListWidth}
      showmenu={sidebarDrawer || singlePane}
      onmenu={openMobileSidebar}
      onresize={setListWidth}
      onreset={resetListWidth}
    />
  {/if}

  {#if searchMode}
    <SearchWorkspace
      {singlePane}
      {dateFormat}
      {relativeDates}
      {timeZone}
      {pageSize}
      listWidth={effectiveListWidth}
      {maxListWidth}
      showmenu={sidebarDrawer || singlePane}
      onmenu={openMobileSidebar}
      oncompose={openCompose}
      onresize={setListWidth}
      onreset={resetListWidth}
    />
  {/if}

  {#if !draftsMode && !searchMode && showList}
    <section class="list-pane" aria-label={listTitle}>
      <header class="pane-head list-head">
        {#if sidebarDrawer || singlePane}
          <IconButton label={t('app.menu')} onclick={openMobileSidebar}>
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
          <input type="search" bind:value={quickSearch} data-mail-search-input placeholder={t('sidebar.search')} aria-label={t('sidebar.search')} />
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
        <div class="select-toggle">
          <IconButton
            label={t('list.selectMode')}
            size="sm"
            active={selectMode}
            onclick={() => { selectMode = !selectMode; if (!selectMode) selectedIds = new Set(); }}
          >
            <CheckCheck class="size-4" aria-hidden="true" />
          </IconButton>
          {#if selectedIds.size > 0}
            <span class="select-count" aria-hidden="true">{selectedIds.size}</span>
          {/if}
        </div>
      </div>

      {#if selectedIds.size > 0}
        <div class="batch-bar" role="toolbar" aria-label={t('list.selectedCount', { count: selectedIds.size })}>
          <div class="batch-actions">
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
              <Star class="size-3.5 fill-current" aria-hidden="true" />
            </IconButton>
            <IconButton label={t('list.batchArchive')} size="sm" disabled={batchBusy} onclick={() => runBatch('archive')}>
              <Archive class="size-3.5" aria-hidden="true" />
            </IconButton>
            {#if folderRole !== 'junk'}
              <IconButton label={t('actions.batchJunk')} size="sm" disabled={batchBusy} onclick={() => runBatch('junk')}>
                <ShieldX class="size-3.5" aria-hidden="true" />
              </IconButton>
            {/if}
            <IconButton label={t('list.batchTrash')} size="sm" disabled={batchBusy} onclick={() => runBatch('trash')}>
              <Trash2 class="size-3.5" aria-hidden="true" />
            </IconButton>
            <IconButton label={t('list.clearSelection')} size="sm" disabled={batchBusy} onclick={clearSelection}>
              <X class="size-3.5" aria-hidden="true" />
            </IconButton>
          </div>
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
          {#snippet actions()}<Button variant="outline" size="sm" onclick={retryList}>{t('list.retry')}</Button>{/snippet}
          <span class="min-w-0 flex-1">{listError}</span>
        </Banner>
      {/if}

      <ScrollArea className="min-h-0 flex-1" viewportClass={cn('message-scroll', selectedIds.size > 0 && 'has-batch-toolbar')} bind:viewport={listViewport} onscroll={onListScroll}>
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
            <Button variant="outline" size="sm" className="mt-3" onclick={retryList}>{t('list.retry')}</Button>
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
          {:else if (!exhausted && !activeStalled) || loadingMore}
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

  {#if !draftsMode && !searchMode && showList && showReader && !singlePane}
    <PaneSplitter
      value={effectiveListWidth}
      min={LIST_MIN}
      max={maxListWidth}
      label={t('layout.resizeList')}
      onsize={setListWidth}
      onreset={resetListWidth}
    />
  {/if}

  {#if !draftsMode && !searchMode && showReader}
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
        onoptimistic={(id, op) => inboxCache.optimisticActive([id], op)}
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
