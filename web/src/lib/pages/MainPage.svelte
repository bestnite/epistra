<script lang="ts">
  import { onMount, onDestroy, tick } from 'svelte';
  import { api, type Folder, type MailboxView, type MessageRow, type StatusResponse } from '$lib/api';
  import { t, localizeError, folderRoleLabel } from '$lib/i18n/index.svelte';
  import { app, saveScroll, readScroll } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { cn, formatDate } from '$lib/utils';
  import MailSidebar from '$lib/components/MailSidebar.svelte';
  import ReaderPane from '$lib/components/ReaderPane.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import ScrollArea from '$lib/components/ui/ScrollArea.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import {
    Menu, Pencil, Search, RefreshCw, PanelLeftClose, PanelLeftOpen, Inbox, Mail, MailOpen, Star,
    StarOff, Archive, Trash2, Paperclip, CircleAlert, TriangleAlert, LoaderCircle, X, CheckCircle2,
    FolderSearch, Settings, WifiOff
  } from '@lucide/svelte';

  type Filter = 'all' | 'unread' | 'flagged';
  type BatchOp = 'read' | 'unread' | 'flag' | 'unflag' | 'archive' | 'trash';
  // Upper bound on provider pages scanned in one "load older" action while a filter matches nothing.
  const OLDER_SCAN_PAGE_CAP = 10;

  let mailboxes = $state<MailboxView[]>([]);
  let status = $state<StatusResponse | null>(null);
  let messages = $state<MessageRow[]>([]);
  let nextCursor = $state<{ beforeTime: string; beforeId: string } | null>(null);
  let listLoading = $state(true);
  let listLoaded = $state(false);
  let listError = $state('');
  let loadingMore = $state(false);
  let loadingOlder = $state(false);
  let olderDone = $state(false);
  let olderError = $state('');
  let olderToken: string | undefined = undefined;
  let olderSeq = 0;
  let mailboxesLoading = $state(true);
  let refreshing = $state(false);

  let selectedIds = $state<Set<string>>(new Set());
  let batchBusy = $state(false);
  let batchResult = $state<{ open: boolean; ok: number; failed: { id: string; label: string; reason: string }[] }>({ open: false, ok: 0, failed: [] });

  let listViewport = $state<HTMLDivElement | null>(null);
  let mobileSidebarOpen = $state(false);
  let sidebarCollapsed = $state(false);
  let isNarrow = $state(false);

  let layout = $state<'auto' | 'split' | 'single'>('auto');
  let pageSize = $state(50);
  let dateFormat = $state('yyyy-MM-dd HH:mm');
  let timeZone = $state('');

  let listSeq = 0;
  let mailSeq = 0;
  let lastContextKey = '';
  let restorePending: number | null = null;
  let prevSelected: string | null = null;
  let refreshTimer: ReturnType<typeof setInterval> | null = null;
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
    return selectedMailbox?.name || t('list.titleUnified');
  });
  const listSubtitle = $derived.by(() => {
    if (unified) return t('sidebar.recentListNote');
    if (selectedMailbox) return selectedMailbox.email;
    return '';
  });
  const composeHref = $derived(mailboxId ? `/compose?mailboxId=${encodeURIComponent(mailboxId)}` : '/compose');
  const showReader = $derived(!singlePane || Boolean(selectedId));
  const showList = $derived(!singlePane || !selectedId);
  const sidebarVisible = $derived(!singlePane && !sidebarCollapsed);

  function folderDisplayName(f: Folder): string {
    if (f.role && ['inbox', 'sent', 'drafts', 'trash', 'junk', 'archive'].includes(f.role)) return folderRoleLabel(f.role);
    return f.name;
  }

  function matchesFilter(m: MessageRow, f: Filter): boolean {
    if (f === 'unread') return m.unread;
    if (f === 'flagged') return m.flagged;
    return true;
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
    mediaQuery = window.matchMedia('(max-width: 820px)');
    isNarrow = mediaQuery.matches;
    const onMq = (e: MediaQueryListEvent) => { isNarrow = e.matches; };
    mediaQuery.addEventListener('change', onMq);
    try {
      sidebarCollapsed = localStorage.getItem('mail.sidebarCollapsed') === '1';
    } catch { /* ignore */ }

    void loadGlobalSettings();
    void loadMailboxesAndStatus(true);

    const onFocus = () => { if (!document.hidden) void silentRefresh(); };
    const onVis = () => { if (!document.hidden) void silentRefresh(); };
    window.addEventListener('focus', onFocus);
    document.addEventListener('visibilitychange', onVis);
    refreshTimer = setInterval(() => {
      if (!document.hidden) void silentRefresh();
    }, 30000);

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
        router.navigate(composeHref);
      } else if (key === '/') {
        e.preventDefault();
        router.navigate('/search');
      }
    };
    window.addEventListener('keydown', onKey);

    return () => {
      mediaQuery?.removeEventListener('change', onMq);
      window.removeEventListener('focus', onFocus);
      document.removeEventListener('visibilitychange', onVis);
      window.removeEventListener('keydown', onKey);
      if (refreshTimer) clearInterval(refreshTimer);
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
      timeZone = String(get('appearance.timeZone', ''));
    } catch {
      // defaults suffice
    }
  }

  async function loadMailboxesAndStatus(showLoading = false) {
    const token = ++mailSeq;
    if (showLoading) mailboxesLoading = true;
    try {
      const [list, st] = await Promise.all([
        api.mailboxes.list().catch(() => null),
        api.status().catch(() => null)
      ]);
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
      if (st) status = st;
    } finally {
      if (token === mailSeq) mailboxesLoading = false;
    }
  }

  async function silentRefresh() {
    if (loadingMore || loadingOlder) return;
    await loadMailboxesAndStatus(false);
    if (loadingMore || loadingOlder) return;
    // Automatic refresh keeps older pages already loaded; manual refresh still resets the list.
    await loadMessages(true, false, true);
  }

  // Context switches load a fresh list.
  $effect(() => {
    const key = contextKey;
    if (key === lastContextKey) return;
    lastContextKey = key;
    selectedIds = new Set();
    olderSeq += 1;
    loadingOlder = false;
    olderToken = undefined;
    olderDone = false;
    olderError = '';
    nextCursor = null;
    restorePending = readScroll(key);
    void loadMessages(false);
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

  async function loadMessages(silent: boolean, append = false, merge = false) {
    const token = ++listSeq;
    const ctx = { mailboxId, folderId, folderRole, filter };
    const ctxKey = `${ctx.mailboxId || 'all'}|${ctx.folderId || ctx.folderRole}|${ctx.filter}`;
    const focusedId = (document.activeElement as HTMLElement | null)?.getAttribute('data-message-row') || '';
    if (!silent && !append) {
      listLoading = true;
      listError = '';
    }
    try {
      const params: Parameters<typeof api.messages.list>[0] = {
        limit: pageSize,
        filter: ctx.filter === 'all' ? undefined : ctx.filter,
        mailboxId: ctx.mailboxId || undefined
      };
      if (ctx.folderId) params.folderId = ctx.folderId;
      else if (!ctx.mailboxId) params.folderRole = 'inbox';
      else params.folderRole = 'inbox';
      if (append && nextCursor) {
        params.beforeTime = nextCursor.beforeTime;
        params.beforeId = nextCursor.beforeId;
      }
      const res = await api.messages.list(params);
      if (token !== listSeq || ctxKey !== contextKey) return;
      const rows = (res.messages || []).map((m) => ({
        ...m,
        mailboxName: m.mailboxName || '',
        mailboxEmail: m.mailboxEmail || ''
      }));
      if (append) {
        const seen = new Set(messages.map((m) => m.id));
        messages = [...messages, ...rows.filter((m) => !seen.has(m.id))];
      } else if (merge) {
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
        olderToken = undefined;
        olderDone = false;
        olderError = '';
      }
      nextCursor = res.nextCursor || null;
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
      if (!append) applyPendingScroll();
    } catch (err) {
      if (token !== listSeq || ctxKey !== contextKey) return;
      listLoading = false;
      listError = localizeError(err);
    }
  }

  async function loadMoreCached() {
    if (loadingMore || !nextCursor) return;
    loadingMore = true;
    try {
      await loadMessages(true, true);
    } finally {
      loadingMore = false;
    }
  }

  async function loadOlder() {
    if (!mailboxId || !folderId || loadingOlder || olderDone) return;
    const token = listSeq;
    const seq = ++olderSeq;
    const ctxKey = contextKey;
    const ctxFilter = filter;
    const ctxMailboxId = mailboxId;
    const ctxFolderId = folderId;
    const ctxMailboxName = selectedMailbox?.name || '';
    const ctxMailboxEmail = selectedMailbox?.email || '';
    loadingOlder = true;
    olderError = '';
    try {
      let pageToken = olderToken;
      let nextToken: string | undefined;
      let exhausted = false;
      let warning = '';
      const matched: MessageRow[] = [];
      for (let pages = 0; pages < OLDER_SCAN_PAGE_CAP; pages += 1) {
        const res = await api.mailboxes.folderOlder(ctxMailboxId, ctxFolderId, pageToken, pageSize);
        if (token !== listSeq || ctxKey !== contextKey || seq !== olderSeq) return;
        const rows = (res.messages || []).map((m) => ({
          ...m,
          mailboxName: m.mailboxName || ctxMailboxName,
          mailboxEmail: m.mailboxEmail || ctxMailboxEmail
        }));
        for (const row of rows) {
          if (matchesFilter(row, ctxFilter)) matched.push(row);
        }
        if (res.warning) warning = res.warning;
        nextToken = res.nextPageToken || undefined;
        if (!nextToken) {
          exhausted = true;
          break;
        }
        if (matched.length > 0) break;
        pageToken = nextToken;
      }
      const seen = new Set(messages.map((m) => m.id));
      messages = [...messages, ...matched.filter((m) => !seen.has(m.id))];
      olderToken = nextToken;
      olderDone = exhausted;
      if (warning) app.toast({ title: warning, variant: 'warning' });
    } catch (err) {
      if (token !== listSeq || ctxKey !== contextKey || seq !== olderSeq) return;
      olderError = localizeError(err);
    } finally {
      if (seq === olderSeq) loadingOlder = false;
    }
  }

  async function manualRefresh() {
    if (refreshing) return;
    refreshing = true;
    try {
      const ids = mailboxId ? [mailboxId] : mailboxes.map((m) => m.id);
      if (!ids.length) {
        await loadMailboxesAndStatus(false);
        await loadMessages(true);
        return;
      }
      const results = await Promise.allSettled(ids.map((id) => api.mailboxes.refresh(id)));
      const failed = results.filter((r) => r.status === 'rejected').length;
      await loadMailboxesAndStatus(false);
      await loadMessages(true);
      if (failed > 0) {
        app.toast({ title: t('list.errorTitle'), description: `${failed}/${ids.length}`, variant: 'warning' });
      }
    } finally {
      refreshing = false;
    }
  }

  function saveListScroll() {
    if (listViewport) saveScroll(contextKey, listViewport.scrollTop);
  }

  function onListScroll() {
    if (listViewport) saveScroll(contextKey, listViewport.scrollTop);
  }

  function openMessage(id: string) {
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
    router.navigate('/' + (filter !== 'all' ? `?filter=${filter}` : ''));
  }

  function selectMailbox(m: MailboxView, f: string = 'all') {
    saveListScroll();
    mobileSidebarOpen = false;
    const qs = new URLSearchParams();
    qs.set('mailboxId', m.id);
    qs.set('folderRole', 'inbox');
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
    router.navigate(`/?${qs.toString()}`);
  }

  function setFilter(next: Filter) {
    saveListScroll();
    router.navigate(buildHref({ filter: next === 'all' ? null : next, message: null }));
  }

  function toggleCollapse() {
    sidebarCollapsed = !sidebarCollapsed;
    try { localStorage.setItem('mail.sidebarCollapsed', sidebarCollapsed ? '1' : '0'); } catch { /* ignore */ }
  }

  function toggleSelect(id: string, checked: boolean) {
    const next = new Set(selectedIds);
    if (checked) next.add(id);
    else next.delete(id);
    selectedIds = next;
  }

  function clearSelection() {
    selectedIds = new Set();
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
      if (op === 'archive' || op === 'trash') nextRows = nextRows.filter((m) => !okIds.has(m.id));
      if (filter === 'unread' && op === 'read') nextRows = nextRows.filter((m) => !okIds.has(m.id));
      if (filter === 'flagged' && op === 'unflag') nextRows = nextRows.filter((m) => !okIds.has(m.id));
      messages = nextRows;
      selectedIds = new Set();
      if (selectedId && okIds.has(selectedId) && (op === 'archive' || op === 'trash')) {
        closeMessage();
      }
      if (failed.length) {
        batchResult = { open: true, ok: okIds.size, failed };
      } else {
        app.toast({ title: t('list.batchResultAllOk', { ok: okIds.size }), variant: 'success', duration: 2600 });
      }
      void loadMailboxesAndStatus(false);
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
    void loadMailboxesAndStatus(false);
  }

  async function resumeWorkers() {
    try {
      await api.maintenance.resumeWorkers();
      await loadMailboxesAndStatus(false);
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

  function openOlderSearch() {
    saveListScroll();
    const ids = mailboxes.map((m) => m.id);
    const qs = new URLSearchParams();
    qs.set('tab', 'providers');
    qs.set('scope', 'older');
    if (mailboxId) qs.set('mailboxIds', mailboxId);
    else if (ids.length) qs.set('mailboxIds', ids.join(','));
    router.navigate(`/search?${qs.toString()}`);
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

<div class="flex h-dvh w-full overflow-hidden bg-background text-foreground">
  <!-- Desktop sidebar -->
  {#if sidebarVisible}
    <div class="hidden w-[15rem] shrink-0 md:block">
      <MailSidebar
        {mailboxes}
        {status}
        {mailboxId}
        {folderId}
        {folderRole}
        {filter}
        {dateFormat}
        {timeZone}
        onunified={selectUnified}
        onmailbox={selectMailbox}
        onfolder={selectFolder}
        oncompose={() => router.navigate(composeHref)}
        onsearch={() => router.navigate('/search')}
        onsettings={() => openSettings()}
        onlogout={logout}
        onresumeWorkers={resumeWorkers}
        oncollapse={toggleCollapse}
        onrefresh={manualRefresh}
      />
    </div>
  {/if}

  <!-- Mobile sidebar drawer -->
  {#if mobileSidebarOpen}
    <div class="fixed inset-0 z-40 flex" role="dialog" aria-modal="true" aria-label={t('sidebar.mailboxes')}>
      <div class="absolute inset-0 bg-black/45" onclick={() => { mobileSidebarOpen = false; }} aria-hidden="true"></div>
      <div class="relative z-10 h-full w-[17rem] max-w-[86vw] shadow-xl">
        <MailSidebar
          {mailboxes}
          {status}
          {mailboxId}
          {folderId}
          {folderRole}
          {filter}
          {dateFormat}
          {timeZone}
          mobile
          onclose={() => { mobileSidebarOpen = false; }}
          onunified={selectUnified}
          onmailbox={selectMailbox}
          onfolder={selectFolder}
          oncompose={() => { mobileSidebarOpen = false; router.navigate(composeHref); }}
          onsearch={() => { mobileSidebarOpen = false; router.navigate('/search'); }}
          onsettings={() => openSettings()}
          onlogout={logout}
          onresumeWorkers={resumeWorkers}
          onrefresh={manualRefresh}
        />
      </div>
    </div>
  {/if}

  <!-- List pane -->
  {#if showList}
    <section
      class={cn(
        'flex h-full min-h-0 min-w-0 flex-col bg-background',
        singlePane ? 'w-full' : cn('w-[22rem] shrink-0 border-r border-border xl:w-[24rem]', !sidebarVisible && 'md:w-[24rem]')
      )}
      aria-label={t('list.titleUnified')}
    >
      <div class="shrink-0 border-b border-border">
        <div class="flex items-center gap-1.5 px-2.5 pt-2.5 pb-1.5">
          {#if singlePane}
            <IconButton label={t('nav.openMenu')} onclick={() => { mobileSidebarOpen = true; }}>
              <Menu class="size-4" aria-hidden="true" />
            </IconButton>
          {:else if !sidebarVisible}
            <IconButton label={t('app.expandSidebar')} onclick={toggleCollapse}>
              <PanelLeftOpen class="size-4" aria-hidden="true" />
            </IconButton>
          {/if}
          <div class="min-w-0 flex-1">
            <h1 class="truncate text-base font-semibold leading-tight tracking-tight">{listTitle}</h1>
            <p class="truncate text-xs text-muted-foreground">{listSubtitle}</p>
          </div>
          <IconButton label={t('sidebar.refresh')} onclick={manualRefresh} disabled={refreshing}>
            <RefreshCw class={cn('size-4', refreshing && 'animate-spin')} aria-hidden="true" />
          </IconButton>
          <IconButton label={t('sidebar.search')} onclick={() => router.navigate('/search')}>
            <Search class="size-4" aria-hidden="true" />
          </IconButton>
          <Button variant="primary" size="sm" className="shrink-0" onclick={() => router.navigate(composeHref)} aria-label={t('sidebar.compose')}>
            <Pencil class="size-3.5" aria-hidden="true" />
            <span class="hidden sm:inline">{t('sidebar.compose')}</span>
          </Button>
        </div>

        <div class="flex flex-wrap items-center justify-between gap-2 px-2.5 pb-2">
          <div class="inline-flex items-center rounded-lg bg-muted p-0.5" role="tablist" aria-label={t('search.filters')}>
            {#each [{ v: 'all', label: t('list.filterAll') }, { v: 'unread', label: t('list.filterUnread') }, { v: 'flagged', label: t('list.filterFlagged') }] as item (item.v)}
              <button
                type="button"
                role="tab"
                aria-selected={filter === item.v}
                class={cn(
                  'inline-flex h-7 items-center rounded-md px-2.5 text-xs font-medium transition-colors',
                  filter === item.v ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground'
                )}
                onclick={() => setFilter(item.v as Filter)}
              >
                {item.label}
              </button>
            {/each}
          </div>
          <span class="text-xs tabular-nums text-muted-foreground">{t('list.count', { count: messages.length })}</span>
        </div>

        {#if selectedIds.size > 0}
          <div class="flex flex-wrap items-center gap-1 border-t border-border bg-muted/45 px-2.5 py-1.5" role="toolbar" aria-label={t('list.selectedCount', { count: selectedIds.size })}>
            <span class="text-xs font-medium">{t('list.selectedCount', { count: selectedIds.size })}</span>
            <div class="ml-auto flex flex-wrap items-center gap-0.5">
              <IconButton label={selectedIds.size === 1 ? t('list.batchRead') : t('list.batchRead')} size="sm" disabled={batchBusy} onclick={() => runBatch('read')}>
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
              <Button variant="ghost" size="sm" disabled={batchBusy} onclick={clearSelection}>{t('list.clearSelection')}</Button>
            </div>
          </div>
        {/if}
      </div>

      {#if notice === 'message_unavailable' && !noticeDismissed}
        <div class="mx-2.5 mt-2 flex items-start gap-2 rounded-md border border-warning-border bg-warning-bg p-2 text-xs text-warning-fg" role="status">
          <TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
          <span class="min-w-0 flex-1">{t('main.noticeUnavailable')}</span>
          <IconButton label={t('common.dismiss')} size="sm" onclick={dismissNotice}><X class="size-3.5" aria-hidden="true" /></IconButton>
        </div>
      {/if}

      {#if listError && messages.length > 0}
        <div class="mx-2.5 mt-2 flex items-center gap-2 rounded-md border border-destructive/40 bg-destructive/5 px-2.5 py-1.5 text-xs text-destructive" role="alert">
          <CircleAlert class="size-3.5 shrink-0" aria-hidden="true" />
          <span class="min-w-0 flex-1">{listError}</span>
          <Button variant="outline" size="sm" onclick={() => loadMessages(false)}>{t('list.retry')}</Button>
        </div>
      {/if}

      <ScrollArea className="min-h-0 flex-1" bind:viewport={listViewport} onscroll={onListScroll}>
        {#if listLoading && messages.length === 0}
          <div class="flex flex-col gap-3 p-3" aria-label={t('common.loading')}>
            {#each Array(7) as _, i (i)}
              <div class="flex flex-col gap-1.5 border-b border-border pb-3">
                <div class="flex items-center justify-between gap-3"><Skeleton className="h-3.5 w-28" /><Skeleton className="h-3 w-16" /></div>
                <Skeleton className="h-4 w-3/4" />
                <Skeleton className="h-3 w-1/2" />
              </div>
            {/each}
          </div>
        {:else if listError && messages.length === 0}
          <div class="flex flex-col items-center gap-3 px-6 py-12 text-center">
            <div class="flex size-10 items-center justify-center rounded-full bg-destructive/10 text-destructive"><WifiOff class="size-5" aria-hidden="true" /></div>
            <div>
              <p class="text-sm font-semibold">{t('list.errorTitle')}</p>
              <p class="mt-1 text-xs text-muted-foreground">{listError}</p>
            </div>
            <Button variant="secondary" onclick={() => loadMessages(false)}>{t('list.retry')}</Button>
          </div>
        {:else if messages.length === 0}
          <div class="flex flex-col items-center gap-3 px-6 py-12 text-center">
            <div class="flex size-11 items-center justify-center rounded-full bg-muted"><Inbox class="size-5 text-muted-foreground" aria-hidden="true" /></div>
            <div>
              <p class="text-sm font-semibold">{filter !== 'all' ? t('list.emptyFilterTitle') : t('list.emptyTitle')}</p>
              <p class="mt-1 max-w-xs text-xs leading-relaxed text-muted-foreground">{filter !== 'all' ? t('list.emptyFilterBody') : t('list.emptyBody')}</p>
            </div>
            {#if filter !== 'all'}
              <Button variant="outline" size="sm" onclick={() => setFilter('all')}>{t('search.clear')}</Button>
            {/if}
          </div>
        {:else}
          <div class="divide-y divide-border">
            {#each messages as msg (msg.id)}
              <div
                class={cn(
                  'flex items-stretch gap-0.5 pr-2 transition-colors',
                  selectedId === msg.id ? 'bg-accent' : 'hover:bg-muted/45'
                )}
              >
                <div class="flex shrink-0 items-start pl-2.5 pt-2.5">
                  <Checkbox
                    checked={selectedIds.has(msg.id)}
                    ariaLabel={t('list.selectMessage', { subject: msg.subject || t('list.noSubject') })}
                    onCheckedChange={(v) => toggleSelect(msg.id, v)}
                  />
                </div>
                <button
                  type="button"
                  data-message-row={msg.id}
                  class="flex min-w-0 flex-1 flex-col gap-0.5 px-1.5 py-2 text-left focus-visible:outline-1.5 focus-visible:outline-offset-[-2px] focus-visible:outline-ring"
                  aria-current={selectedId === msg.id ? 'true' : undefined}
                  onclick={() => openMessage(msg.id)}
                >
                  <span class="flex min-w-0 items-center gap-1.5">
                    <span class="shrink-0">
                      {#if msg.unread}
                        <Mail class="size-3.5 text-foreground" aria-hidden="true" />
                        <span class="sr-only">{t('list.unread')}</span>
                      {:else}
                        <MailOpen class="size-3.5 text-muted-foreground" aria-hidden="true" />
                      {/if}
                    </span>
                    <span class={cn('min-w-0 truncate text-xs', msg.unread ? 'font-semibold text-foreground' : 'text-muted-foreground')}>
                      {msg.fromName || msg.fromAddress}
                    </span>
                    {#if msg.flagged}
                      <Star class="size-3.5 shrink-0 fill-current text-foreground" role="img" aria-label={t('list.flagged')} />
                    {/if}
                    {#if msg.hasAttachments}
                      <Paperclip class="size-3.5 shrink-0 text-muted-foreground" role="img" aria-label={t('list.hasAttachment')} />
                    {/if}
                    <span class="ml-auto shrink-0 text-xs tabular-nums text-muted-foreground">{formatDate(msg.receivedAt, dateFormat, timeZone)}</span>
                  </span>
                  <span class="flex min-w-0 items-center gap-1.5">
                    <span class={cn('min-w-0 flex-1 truncate text-sm', msg.unread ? 'font-semibold text-foreground' : 'text-foreground/90')}>
                      {msg.subject || t('list.noSubject')}
                    </span>
                    {#if msg.phishing}
                      <Badge variant="destructive" className="shrink-0">{t('list.phishing')}</Badge>
                    {:else if msg.junk}
                      <Badge variant="warning" className="shrink-0">{t('list.junk')}</Badge>
                    {/if}
                  </span>
                  <span class="flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
                    <span class="min-w-0 flex-1 truncate">{msg.snippet || ''}</span>
                    <span class="max-w-[45%] shrink-0 truncate text-xs" title={t('list.mailboxTag', { mailbox: msg.mailboxName || msg.mailboxEmail })}>
                      {msg.mailboxName || msg.mailboxEmail}
                    </span>
                  </span>
                </button>
              </div>
            {/each}
          </div>

          <!-- Boundary actions -->
          <div class="flex flex-col gap-2 px-3 py-3">
            {#if nextCursor && !folderId}
              <Button variant="outline" size="sm" loading={loadingMore} onclick={loadMoreCached}>
                {loadingMore ? t('list.loadingMore') : t('list.loadMoreCached')}
              </Button>
            {/if}
            {#if folderId && mailboxId}
              {#if olderError}<p class="text-center text-xs text-destructive" role="alert">{olderError}</p>{/if}
              {#if !olderDone}
                <Button variant="outline" size="sm" loading={loadingOlder} onclick={loadOlder}>
                  {loadingOlder ? t('list.loadingOlder') : t('list.loadOlder')}
                </Button>
              {/if}
            {:else}
              <div class="rounded-lg border border-dashed border-border bg-muted/25 p-3 text-center">
                <p class="text-xs text-muted-foreground">{t('list.searchOlderHint')}</p>
                <Button variant="secondary" size="sm" className="mt-2" onclick={openOlderSearch}>
                  <FolderSearch class="size-3.5" aria-hidden="true" /> {t('list.searchOlder')}
                </Button>
              </div>
            {/if}
          </div>
        {/if}
      </ScrollArea>
    </section>
  {/if}

  <!-- Reader pane -->
  {#if showReader}
    <section
      class={cn('flex h-full min-h-0 min-w-0 flex-1 flex-col', singlePane && 'w-full')}
      data-reader-pane
      aria-label={selectedId ? t('reader.messageActions') : t('common.appName')}
    >
      <ReaderPane
        messageId={selectedId}
        showBack={singlePane && Boolean(selectedId)}
        onback={closeMessage}
        onchanged={handleReaderChanged}
        onclose={closeMessage}
      />
    </section>
  {/if}
</div>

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
