<script lang="ts">
  import { onMount, tick } from 'svelte';
  import {
    api, type Folder, type MailboxView, type MessageRow, type ProviderSearchGroup, type ProviderSearchQuery, type ProviderSearchRequest
  } from '$lib/api';
  import { t, localizeError, hasKey, currentLocale } from '$lib/i18n/index.svelte';
  import { app, saveScroll, readScroll } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { cn, formatDate, formatMessageDate } from '$lib/utils';
  import { clock } from '$lib/clock.svelte';
  import ReaderPane from '$lib/components/ReaderPane.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import ScrollArea from '$lib/components/ui/ScrollArea.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import {
    ArrowLeft, Search, X, LoaderCircle, CircleAlert, Mail, MailOpen, Star, Paperclip, FolderSearch,
    SearchX, RotateCw, Info, TriangleAlert, CheckCircle2, Clock
  } from '@lucide/svelte';

  let mailboxes = $state<MailboxView[]>([]);
  let mailboxesLoaded = $state(false);
  let pageSize = $state(50);
  let dateFormat = $state('yyyy-MM-dd HH:mm');
  let relativeDates = $state(true);
  let timeZone = $state('');

  let isNarrow = $state(false);
  let tab = $state<'local' | 'providers'>('local');
  let q = $state('');
  let from = $state('');
  let to = $state('');
  let cc = $state('');
  let subject = $state('');
  let since = $state('');
  let before = $state('');
  let unreadOnly = $state(false);
  let flaggedOnly = $state(false);
  let hasAttachment = $state(false);
  let matchMode = $state<'all' | 'any'>('all');
  let bodySearch = $state(false);
  let localMailboxId = $state('');
  let localFolderId = $state('');
  let selectedMailboxes = $state<Set<string>>(new Set());

  let localResults = $state<MessageRow[]>([]);
  let localTotal = $state<number | undefined>(undefined);
  let localNextCursor = $state<{ beforeTime: string; beforeId: string } | null>(null);
  let localLoading = $state(false);
  let localLoadingMore = $state(false);
  let localMoreError = $state('');
  let localLoaded = $state(false);
  let localError = $state('');
  type LocalSearchQuery = Parameters<typeof api.search.local>[0];
  let lastLocalQuery = $state<LocalSearchQuery | null>(null);

  let providerGroups = $state<ProviderSearchGroup[]>([]);
  let providerLoading = $state(false);
  let providerLoaded = $state(false);
  let providerError = $state('');
  let providerMoreBusy = $state('');
  let providerMoreError = $state<Record<string, string>>({});
  let lastProviderQuery = $state<ProviderSearchQuery | null>(null);
  let lastProviderMailboxes: string[] = [];

  let searchViewport = $state<HTMLDivElement | null>(null);
  let restorePending: number | null = null;
  let lastUrl = '';
  let lastRunRequestKey = '';
  let activeKey = $state('');
  let localSeq = 0;
  let providerSeq = 0;
  let prevSelected: string | null = null;
  let mediaQuery: MediaQueryList | null = null;
  let selectionTouched = false;

  const selectedId = $derived(router.route.query.get('message') || null);
  const singlePane = $derived(isNarrow);
  const showSearch = $derived(!singlePane || !selectedId);
  const showReader = $derived(!singlePane || Boolean(selectedId));
  const localFolders = $derived.by<Folder[]>(() => mailboxes.find((m) => m.id === localMailboxId)?.folders || []);
  const localFolderOptions = $derived([{ value: '', label: t('search.allFolders') }, ...localFolders.map((f) => ({ value: f.id, label: f.role && ['inbox', 'sent', 'drafts', 'trash', 'junk', 'archive'].includes(f.role) ? t(`sidebar.${f.role}`) : f.name }))]);
  const matchOptions = $derived([
    { value: 'all', label: t('search.matchAll') },
    { value: 'any', label: t('search.matchAny') }
  ]);

  onMount(() => {
    mediaQuery = window.matchMedia('(max-width: 820px)');
    isNarrow = mediaQuery.matches;
    const onMq = (e: MediaQueryListEvent) => { isNarrow = e.matches; };
    mediaQuery.addEventListener('change', onMq);
    void init();
    return () => mediaQuery?.removeEventListener('change', onMq);
  });

  async function init() {
    try {
      const [list, settings] = await Promise.all([
        api.mailboxes.list().catch(() => [] as MailboxView[]),
        api.settings.get().catch(() => null)
      ]);
      mailboxes = list.sort((a, b) => (a.sortOrder || 0) - (b.sortOrder || 0));
      mailboxesLoaded = true;
      if (selectedMailboxes.size === 0 && !selectionTouched) selectedMailboxes = new Set(list.map((m) => m.id));
      if (settings) {
        const get = (key: string, fallback: unknown) => {
          const item = settings.snapshot?.items?.[key];
          if (item && item.value !== undefined) return item.value;
          const def = settings.definitions?.find((d) => d.key === key);
          return def?.value !== undefined ? def.value : fallback;
        };
        const ps = Number(get('appearance.pageSize', 50));
        pageSize = Number.isFinite(ps) ? Math.max(10, Math.min(200, ps)) : 50;
        dateFormat = String(get('appearance.dateFormat', 'yyyy-MM-dd HH:mm'));
        relativeDates = Boolean(get('appearance.relativeDates', true));
        timeZone = String(get('appearance.timeZone', ''));
      }
    } finally {
      mailboxesLoaded = true;
      // After mailboxes arrive, apply default provider selections if the URL opened provider search.
      const qs = new URLSearchParams(router.route.query.toString());
      if (selectedMailboxes.size === 0 && !selectionTouched) selectedMailboxes = new Set(mailboxes.map((m) => m.id));
      maybeRun(qs);
    }
  }

  function searchKey(qs: URLSearchParams): string {
    const copy = new URLSearchParams(qs);
    copy.delete('message');
    return copy.toString();
  }

  function applyQueryToForm(qs: URLSearchParams) {
    tab = qs.get('tab') === 'providers' ? 'providers' : 'local';
    q = qs.get('q') || '';
    from = qs.get('from') || '';
    to = qs.get('to') || '';
    cc = qs.get('cc') || '';
    subject = qs.get('subject') || '';
    since = qs.get('since') || '';
    before = qs.get('before') || '';
    unreadOnly = qs.get('unread') === '1' || qs.get('unreadOnly') === '1';
    flaggedOnly = qs.get('flagged') === '1' || qs.get('flaggedOnly') === '1';
    hasAttachment = qs.get('attachment') === '1';
    matchMode = qs.get('match') === 'any' ? 'any' : 'all';
    bodySearch = qs.get('body') === '1';
    localMailboxId = qs.get('mailboxId') || '';
    localFolderId = qs.get('folderId') || '';
    if (tab === 'providers') {
      const idsParam = qs.get('mailboxIds');
      if (idsParam !== null) {
        selectedMailboxes = new Set(idsParam.split(',').map((s) => s.trim()).filter(Boolean));
        selectionTouched = true;
      } else if (qs.get('ran') === '1' && mailboxesLoaded) {
        selectedMailboxes = new Set(mailboxes.map((m) => m.id));
      }
    }
    if (tab === 'local') localFolderId = qs.get('folderId') || '';
  }

  function maybeRun(qs: URLSearchParams) {
    if (qs.get('ran') !== '1') {
      if (lastRunRequestKey) {
        localSeq += 1;
        resetLocalState();
      }
      lastRunRequestKey = '';
      activeKey = '';
      return;
    }
    const nextTab = qs.get('tab') === 'providers' ? 'providers' : 'local';
    if (nextTab === 'providers' && !mailboxesLoaded) return;
    const key = searchKey(qs);
    if (key === lastRunRequestKey) return;
    // Popstate to a previously executed query: re-run from URL so Back restores results.
    lastRunRequestKey = key;
    activeKey = key;
    pendingScrollKey = key;
    if (nextTab === 'providers') void executeProviders();
    else void executeLocal();
  }

  let pendingScrollKey = '';

  $effect(() => {
    const raw = router.route.query.toString();
    if (raw === lastUrl) return;
    lastUrl = raw;
    const qs = new URLSearchParams(raw);
    applyQueryToForm(qs);
    maybeRun(qs);
  });

  $effect(() => {
    const id = selectedId;
    if (prevSelected && !id) {
      restorePending = readScroll(scrollKey());
      void tick().then(() => applyPendingScroll());
    }
    prevSelected = id;
  });

  function scrollKey(): string {
    return `search:${activeKey || lastUrl}`;
  }

  function saveSearchScroll() {
    if (searchViewport && activeKey) saveScroll(`search:${activeKey}`, searchViewport.scrollTop);
  }

  function applyPendingScroll() {
    if (restorePending === null || !searchViewport) return;
    searchViewport.scrollTop = restorePending;
    restorePending = null;
  }

  function dateStart(v: string): string | undefined {
    if (!v) return undefined;
    const d = new Date(`${v}T00:00:00`);
    return Number.isNaN(d.getTime()) ? undefined : d.toISOString();
  }

  function dateEnd(v: string): string | undefined {
    if (!v) return undefined;
    const d = new Date(`${v}T23:59:59`);
    return Number.isNaN(d.getTime()) ? undefined : d.toISOString();
  }

  function buildUrlParams(ran: boolean): URLSearchParams {
    const p = new URLSearchParams();
    p.set('tab', tab);
    if (q.trim()) p.set('q', q.trim());
    if (from.trim()) p.set('from', from.trim());
    if (to.trim()) p.set('to', to.trim());
    if (cc.trim()) p.set('cc', cc.trim());
    if (subject.trim()) p.set('subject', subject.trim());
    if (since) p.set('since', since);
    if (before) p.set('before', before);
    if (unreadOnly) p.set('unread', '1');
    if (flaggedOnly) p.set('flagged', '1');
    if (hasAttachment) p.set('attachment', '1');
    if (matchMode === 'any') p.set('match', 'any');
    if (bodySearch) p.set('body', '1');
    if (tab === 'local') {
      if (localMailboxId) p.set('mailboxId', localMailboxId);
      if (localFolderId) p.set('folderId', localFolderId);
    } else {
      if (selectedMailboxes.size) p.set('mailboxIds', [...selectedMailboxes].join(','));
    }
    if (ran) p.set('ran', '1');
    return p;
  }

  function submitSearch() {
    saveSearchScroll();
    const qs = buildUrlParams(true).toString();
    router.navigate(`/search?${qs}`);
  }

  function resetLocalState() {
    localResults = [];
    localTotal = undefined;
    localNextCursor = null;
    localLoading = false;
    localLoadingMore = false;
    localMoreError = '';
    localLoaded = false;
    localError = '';
    lastLocalQuery = null;
  }

  function clearFilters() {
    localSeq += 1;
    providerSeq += 1;
    q = '';
    from = '';
    to = '';
    cc = '';
    subject = '';
    since = '';
    before = '';
    unreadOnly = false;
    flaggedOnly = false;
    hasAttachment = false;
    matchMode = 'all';
    bodySearch = false;
    localMailboxId = '';
    localFolderId = '';
    selectedMailboxes = new Set(mailboxes.map((m) => m.id));
    selectionTouched = false;
    resetLocalState();
    providerGroups = [];
    providerLoaded = false;
    providerError = '';
    providerLoading = false;
    providerMoreBusy = '';
    providerMoreError = {};
    lastProviderQuery = null;
    lastProviderMailboxes = [];
    activeKey = '';
    lastRunRequestKey = '';
    router.navigate(`/search?tab=${tab}`, { replace: true });
  }

  function switchTab(next: 'local' | 'providers') {
    if (tab === next) return;
    localSeq += 1;
    resetLocalState();
    tab = next;
    cc = '';
    hasAttachment = false;
    matchMode = 'all';
    activeKey = '';
    lastRunRequestKey = '';
    router.navigate(`/search?tab=${next}`, { replace: true });
  }

  function localQuerySnapshot(): LocalSearchQuery {
    return {
      q: q.trim() || undefined,
      mailboxId: localMailboxId || undefined,
      folderId: localFolderId || undefined,
      from: from.trim() || undefined,
      to: to.trim() || undefined,
      cc: cc.trim() || undefined,
      subject: subject.trim() || undefined,
      hasAttachment: hasAttachment || undefined,
      match: matchMode === 'any' ? 'any' : undefined,
      since: dateStart(since),
      before: dateEnd(before),
      unread: unreadOnly || undefined,
      flagged: flaggedOnly || undefined,
      limit: pageSize
    };
  }

  async function executeLocal() {
    const token = ++localSeq;
    localResults = [];
    localTotal = undefined;
    localNextCursor = null;
    localLoadingMore = false;
    localMoreError = '';
    localError = '';
    localLoaded = false;
    localLoading = true;
    const query = localQuerySnapshot();
    lastLocalQuery = query;
    try {
      const res = await api.search.local(query);
      if (token !== localSeq) return;
      localResults = res.messages || [];
      localTotal = res.total;
      localNextCursor = res.nextCursor ?? null;
      localLoaded = true;
    } catch (err) {
      if (token !== localSeq) return;
      localError = t('search.localError', { reason: localizeError(err) });
    } finally {
      if (token === localSeq) {
        localLoading = false;
        await tick();
        restorePending = readScroll(`search:${activeKey}`);
        applyPendingScroll();
      }
    }
  }

  async function loadMoreLocal() {
    if (localLoading || localLoadingMore || !localNextCursor || !lastLocalQuery) return;
    const token = localSeq;
    const cursor = localNextCursor;
    const query = lastLocalQuery;
    localLoadingMore = true;
    localMoreError = '';
    try {
      const res = await api.search.local({ ...query, cursor });
      if (token !== localSeq) return;
      const seen = new Set(localResults.map((m) => m.id));
      const nextRows = (res.messages || []).filter((m) => !seen.has(m.id));
      localResults = [...localResults, ...nextRows];
      localNextCursor = res.nextCursor ?? null;
      if (res.total !== undefined) localTotal = res.total;
    } catch (err) {
      if (token !== localSeq) return;
      localMoreError = t('search.localError', { reason: localizeError(err) });
    } finally {
      if (token === localSeq) localLoadingMore = false;
    }
  }

  function providerQuerySnapshot(): ProviderSearchQuery {
    return {
      from: from.trim() || undefined,
      to: to.trim() || undefined,
      cc: cc.trim() || undefined,
      subject: subject.trim() || undefined,
      text: q.trim() || undefined,
      body: bodySearch || undefined,
      hasAttachment: hasAttachment || undefined,
      matchAny: matchMode === 'any' || undefined,
      since: dateStart(since),
      before: dateEnd(before),
      unreadOnly: unreadOnly || undefined,
      flaggedOnly: flaggedOnly || undefined
    };
  }

  async function executeProviders() {
    const token = ++providerSeq;
    providerLoading = true;
    providerError = '';
    providerLoaded = false;
    providerGroups = [];
    providerMoreError = {};
    const ids = [...selectedMailboxes].filter((id) => mailboxes.some((m) => m.id === id));
    if (ids.length === 0) {
      providerLoading = false;
      providerError = t('search.noMailboxSelected');
      lastProviderQuery = null;
      lastProviderMailboxes = [];
      return;
    }
    const query = providerQuerySnapshot();
    lastProviderQuery = query;
    lastProviderMailboxes = ids;
    try {
      const res = await api.search.providers({
        query,
        mailboxes: ids.map((mailboxId) => ({ mailboxId })),
        limit: pageSize
      });
      if (token !== providerSeq) return;
      providerGroups = (res.results || []).map((g) => ({
        ...g,
        mailboxName: g.mailboxName || mailboxes.find((m) => m.id === g.mailboxId)?.name || g.mailboxId
      }));
      providerLoaded = true;
    } catch (err) {
      if (token !== providerSeq) return;
      providerError = t('search.providerError', { reason: localizeError(err) });
    } finally {
      if (token === providerSeq) {
        providerLoading = false;
        await tick();
        restorePending = readScroll(`search:${activeKey}`);
        applyPendingScroll();
      }
    }
  }

  async function retryProviders() {
    if (!lastProviderQuery || !lastProviderMailboxes.length) {
      void executeProviders();
      return;
    }
    const token = ++providerSeq;
    providerLoading = true;
    providerError = '';
    try {
      const res = await api.search.providers({
        query: lastProviderQuery,
        mailboxes: lastProviderMailboxes.map((mailboxId) => ({ mailboxId })),
        limit: pageSize
      });
      if (token !== providerSeq) return;
      providerGroups = (res.results || []).map((g) => ({
        ...g,
        mailboxName: g.mailboxName || mailboxes.find((m) => m.id === g.mailboxId)?.name || g.mailboxId
      }));
      providerLoaded = true;
      providerMoreError = {};
    } catch (err) {
      if (token !== providerSeq) return;
      providerError = t('search.providerError', { reason: localizeError(err) });
    } finally {
      if (token === providerSeq) providerLoading = false;
    }
  }

  async function loadMoreProvider(group: ProviderSearchGroup) {
    if (!group.nextPageToken || !lastProviderQuery || providerMoreBusy) return;
    providerMoreBusy = group.mailboxId;
    providerMoreError = { ...providerMoreError, [group.mailboxId]: '' };
    try {
      const res = await api.search.providers({
        query: lastProviderQuery,
        mailboxes: [{ mailboxId: group.mailboxId, pageToken: group.nextPageToken }],
        limit: pageSize
      });
      const next = res.results?.[0];
      providerGroups = providerGroups.map((g) => {
        if (g.mailboxId !== group.mailboxId) return g;
        if (!next) return { ...g, status: 'error', error: t('error.generic') };
        if (next.status !== 'ok') {
          return { ...g, status: next.status, error: next.error || g.error, unsupported: next.unsupported?.length ? next.unsupported : g.unsupported, partial: next.partial, warning: next.warning };
        }
        const seen = new Set(g.messages.map((m) => m.id));
        return {
          ...g,
          status: 'ok',
          error: undefined,
          messages: [...g.messages, ...(next.messages || []).filter((m) => !seen.has(m.id))],
          nextPageToken: next.nextPageToken,
          unsupported: next.unsupported || [],
          partial: Boolean(next.partial),
          warning: next.warning
        };
      });
    } catch (err) {
      providerMoreError = { ...providerMoreError, [group.mailboxId]: t('search.providerError', { reason: localizeError(err) }) };
    } finally {
      providerMoreBusy = '';
    }
  }

  function toggleMailbox(id: string, checked: boolean) {
    const next = new Set(selectedMailboxes);
    if (checked) next.add(id);
    else next.delete(id);
    selectedMailboxes = next;
    selectionTouched = true;
  }

  function toggleAllMailboxes(checked: boolean) {
    selectedMailboxes = checked ? new Set(mailboxes.map((m) => m.id)) : new Set();
    selectionTouched = true;
  }

  function openMessage(id: string) {
    saveSearchScroll();
    const qs = new URLSearchParams(router.route.query);
    qs.set('message', id);
    router.navigate(`/search?${qs.toString()}`);
  }

  function closeMessage() {
    const pos = readScroll(scrollKey());
    const qs = new URLSearchParams(router.route.query);
    qs.delete('message');
    router.navigate(`/search?${qs.toString()}`, { replace: true });
    restorePending = pos;
    void tick().then(() => applyPendingScroll());
  }

  function handleReaderChanged(ev: { id: string; op: string; folderId?: string }) {
    if (ev.op === 'open') {
      openMessage(ev.id);
      return;
    }
    const updateRow = (m: MessageRow): MessageRow | null => {
      if (m.id !== ev.id) return m;
      if (ev.op === 'read') return { ...m, unread: false };
      if (ev.op === 'unread') return { ...m, unread: true };
      if (ev.op === 'flag') return { ...m, flagged: true };
      if (ev.op === 'unflag') return { ...m, flagged: false };
      if (ev.op === 'archive' || ev.op === 'trash' || ev.op === 'move') return null;
      return m;
    };
    localResults = localResults.map(updateRow).filter((m): m is MessageRow => m !== null);
    providerGroups = providerGroups.map((g) => ({
      ...g,
      messages: g.messages.map(updateRow).filter((m): m is MessageRow => m !== null)
    }));
  }

  function openFromScope() {
    // Provider tab opened from "Search older mail": show guidance; users choose filters and run.
  }

  function providerFilterLabel(key: string): string {
    const k = `search.providerFilter.${key}`;
    return hasKey(k) ? t(k) : key;
  }

  function providerStatusBadge(g: ProviderSearchGroup): { variant: 'success' | 'destructive' | 'warning'; label: string } {
    if (g.status === 'ok') {
      if (g.partial) return { variant: 'warning', label: t('search.partial') };
      return { variant: 'success', label: t('search.statusOk') };
    }
    if (g.status === 'timeout') return { variant: 'warning', label: t('search.statusTimeout') };
    return { variant: 'destructive', label: t('search.statusError') };
  }

  function resultRows(): MessageRow[] {
    return tab === 'local' ? localResults : providerGroups.flatMap((g) => g.status === 'ok' ? g.messages : []);
  }
</script>

<svelte:head><title>{t('search.title')} · {t('common.appName')}</title></svelte:head>

<div class="flex h-full w-full overflow-hidden bg-background text-foreground">
  {#if showSearch}
    <section class={cn('flex h-full min-h-0 min-w-0 flex-col bg-background', singlePane ? 'w-full' : 'flex-1 border-r border-border')}>
      <div class="shrink-0 border-b border-border bg-background px-3 py-2.5">
        <div class="flex items-center gap-2">
          <Button variant="ghost" size="sm" className="-ml-1" onclick={() => router.navigate(router.mainHref())} aria-label={t('search.backToInbox')}>
            <ArrowLeft class="size-4" aria-hidden="true" /> <span class="hidden sm:inline">{t('nav.backToMail')}</span>
          </Button>
          <div class="min-w-0 flex-1">
            <h1 class="truncate text-base font-semibold leading-tight tracking-tight">{t('search.title')}</h1>
            <p class="truncate text-xs text-muted-foreground">{t('search.subtitle')}</p>
          </div>
          <div class="inline-flex items-center rounded-lg bg-muted p-0.5" role="tablist" aria-label={t('search.filters')}>
            <button
              type="button"
              role="tab"
              aria-selected={tab === 'local'}
              class={cn('inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-xs font-medium', tab === 'local' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground')}
              onclick={() => switchTab('local')}
            >
              <Search class="size-3.5" aria-hidden="true" /> <span class="hidden sm:inline">{t('search.tabLocal')}</span><span class="sm:hidden">{t('search.tabLocal')}</span>
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={tab === 'providers'}
              class={cn('inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-xs font-medium', tab === 'providers' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground')}
              onclick={() => switchTab('providers')}
            >
              <FolderSearch class="size-3.5" aria-hidden="true" /> {t('search.tabProviders')}
            </button>
          </div>
        </div>
      </div>

      <ScrollArea className="min-h-0 flex-1" bind:viewport={searchViewport} onscroll={saveSearchScroll}>
        <div class="mx-auto flex w-full max-w-4xl flex-col gap-4 px-3 py-3 md:px-5 md:py-4">
          <!-- Filters -->
          <form class="panel flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); submitSearch(); }}>
            {#if tab === 'local'}
              <div>
                <h2 class="text-sm font-semibold">{t('search.tabLocal')}</h2>
                <p class="mt-0.5 text-xs text-muted-foreground">{t('search.localContentNote')}</p>
              </div>
              <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
                <label class="flex flex-col gap-1 sm:col-span-2 lg:col-span-3">
                  <span class="label-text">{t('search.query')}</span>
                  <Input type="search" bind:value={q} placeholder={t('search.queryPlaceholder')} aria-label={t('search.query')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.mailbox')}</span>
                  <Select
                    value={localMailboxId}
                    onValueChange={(v) => { localMailboxId = v; localFolderId = ''; }}
                    options={[{ value: '', label: t('search.allMailboxes') }, ...mailboxes.map((m) => ({ value: m.id, label: m.name }))]}
                    ariaLabel={t('search.mailbox')}
                  />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.folder')}</span>
                  <Select value={localFolderId} onValueChange={(v) => { localFolderId = v; }} options={localFolderOptions} disabled={!localMailboxId} ariaLabel={t('search.folder')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.from')}</span>
                  <Input bind:value={from} placeholder={t('search.from')} aria-label={t('search.from')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.to')}</span>
                  <Input bind:value={to} placeholder={t('search.to')} aria-label={t('search.to')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.cc')}</span>
                  <Input bind:value={cc} placeholder={t('search.cc')} aria-label={t('search.cc')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.subject')}</span>
                  <Input bind:value={subject} aria-label={t('search.subject')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.since')}</span>
                  <Input type="date" bind:value={since} aria-label={t('search.since')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.before')}</span>
                  <Input type="date" bind:value={before} aria-label={t('search.before')} />
                </label>
                <div class="flex flex-col gap-1 sm:col-span-2 lg:col-span-3">
                  <label class="flex flex-col gap-1 sm:max-w-xs">
                    <span class="label-text">{t('search.matchMode')}</span>
                    <Select
                      value={matchMode}
                      onValueChange={(v) => { matchMode = v === 'any' ? 'any' : 'all'; }}
                      options={matchOptions}
                      ariaLabel={t('search.matchMode')}
                    />
                  </label>
                  <p class="text-xs text-muted-foreground">{t('search.matchHint')}</p>
                </div>
                <div class="flex flex-wrap items-center gap-4 sm:col-span-2 lg:col-span-3">
                  <label class="flex items-center gap-2 text-xs"><Checkbox bind:checked={unreadOnly} ariaLabel={t('search.unreadOnly')} /><span>{t('search.unreadOnly')}</span></label>
                  <label class="flex items-center gap-2 text-xs"><Checkbox bind:checked={flaggedOnly} ariaLabel={t('search.flaggedOnly')} /><span>{t('search.flaggedOnly')}</span></label>
                  <label class="flex items-center gap-2 text-xs"><Checkbox bind:checked={hasAttachment} ariaLabel={t('search.hasAttachment')} /><span>{t('search.hasAttachment')}</span></label>
                </div>
              </div>
            {:else}
              <div>
                <h2 class="text-sm font-semibold">{t('search.tabProviders')}</h2>
                <p class="mt-0.5 text-xs text-muted-foreground">{t('search.providerIntro')}</p>
              </div>
              <div>
                <div class="mb-1.5 flex flex-wrap items-center justify-between gap-2">
                  <span class="label-text">{t('search.selectMailboxes')}</span>
                  <label class="flex items-center gap-2 text-xs">
                    <Checkbox
                      checked={selectedMailboxes.size === mailboxes.length && mailboxes.length > 0}
                      indeterminate={selectedMailboxes.size > 0 && selectedMailboxes.size < mailboxes.length}
                      ariaLabel={t('search.selectAllMailboxes')}
                      onCheckedChange={toggleAllMailboxes}
                    />
                    <span>{t('search.selectAllMailboxes')}</span>
                  </label>
                </div>
                <div class="flex flex-wrap gap-2">
                  {#each mailboxes as m (m.id)}
                    <label class={cn('flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-xs', selectedMailboxes.has(m.id) ? 'border-primary/50 bg-accent' : 'border-border')}>
                      <Checkbox checked={selectedMailboxes.has(m.id)} ariaLabel={m.name} onCheckedChange={(v) => toggleMailbox(m.id, v)} />
                      <span class="font-medium">{m.name}</span>
                      <span class="text-xs text-muted-foreground">{m.email}</span>
                    </label>
                  {/each}
                  {#if mailboxes.length === 0 && mailboxesLoaded}<span class="text-xs text-muted-foreground">{t('sidebar.noMailboxes')}</span>{/if}
                </div>
              </div>
              <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
                <label class="flex flex-col gap-1 sm:col-span-2 lg:col-span-3">
                  <span class="label-text">{t('search.providerFilter.text')}</span>
                  <Input type="search" bind:value={q} placeholder={t('search.queryPlaceholder')} aria-label={t('search.providerFilter.text')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.from')}</span>
                  <Input bind:value={from} aria-label={t('search.from')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.to')}</span>
                  <Input bind:value={to} aria-label={t('search.to')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.cc')}</span>
                  <Input bind:value={cc} aria-label={t('search.cc')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.subject')}</span>
                  <Input bind:value={subject} aria-label={t('search.subject')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.since')}</span>
                  <Input type="date" bind:value={since} aria-label={t('search.since')} />
                </label>
                <label class="flex flex-col gap-1">
                  <span class="label-text">{t('search.before')}</span>
                  <Input type="date" bind:value={before} aria-label={t('search.before')} />
                </label>
                <div class="flex flex-col gap-1 sm:col-span-2 lg:col-span-3">
                  <label class="flex flex-col gap-1 sm:max-w-xs">
                    <span class="label-text">{t('search.matchMode')}</span>
                    <Select
                      value={matchMode}
                      onValueChange={(v) => { matchMode = v === 'any' ? 'any' : 'all'; }}
                      options={matchOptions}
                      ariaLabel={t('search.matchMode')}
                    />
                  </label>
                  <p class="text-xs text-muted-foreground">{t('search.matchHint')}</p>
                </div>
              </div>
              <div class="flex flex-wrap items-center gap-4">
                <label class="flex items-center gap-2 text-xs"><Checkbox bind:checked={bodySearch} ariaLabel={t('search.body')} /><span>{t('search.body')}</span></label>
                <label class="flex items-center gap-2 text-xs"><Checkbox bind:checked={unreadOnly} ariaLabel={t('search.unreadOnly')} /><span>{t('search.unreadOnly')}</span></label>
                <label class="flex items-center gap-2 text-xs"><Checkbox bind:checked={flaggedOnly} ariaLabel={t('search.flaggedOnly')} /><span>{t('search.flaggedOnly')}</span></label>
                <label class="flex items-center gap-2 text-xs"><Checkbox bind:checked={hasAttachment} ariaLabel={t('search.hasAttachment')} /><span>{t('search.hasAttachment')}</span></label>
              </div>
              <p class="text-xs text-muted-foreground">{t('search.providersNote')}</p>
            {/if}
            <div class="flex flex-wrap items-center gap-2">
              <Button variant="primary" type="submit" loading={tab === 'local' ? localLoading : providerLoading}>
                {#if !(tab === 'local' ? localLoading : providerLoading)}<Search class="size-4" aria-hidden="true" />{/if}
                {tab === 'local' ? t('search.run') : t('search.providerRun')}
              </Button>
              <Button variant="ghost" type="button" onclick={clearFilters}><X class="size-3.5" aria-hidden="true" /> {t('search.clear')}</Button>
              <span class="ml-auto hidden text-xs text-muted-foreground sm:inline">{t('search.noQuery')}</span>
            </div>
          </form>

          <!-- Local results -->
          {#if tab === 'local'}
            {#if localLoading}
              <div class="flex flex-col gap-2" aria-label={t('search.searching')}>
                <p class="flex items-center gap-1.5 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('search.searching')}</p>
                {#each Array(4) as _, i (i)}<div class="panel flex flex-col gap-2"><Skeleton className="h-3.5 w-1/3" /><Skeleton className="h-4 w-2/3" /><Skeleton className="h-3 w-1/2" /></div>{/each}
              </div>
            {:else if localError}
              <div class="panel flex flex-col items-start gap-2">
                <Banner variant="destructive" className="w-full">{localError}</Banner>
                <Button variant="outline" size="sm" onclick={executeLocal}>{t('common.retry')}</Button>
              </div>
            {:else if localLoaded}
              <div class="flex items-center justify-between gap-2">
                <h2 class="text-sm font-semibold">{t('search.resultsTitle')}</h2>
                <span class="text-xs text-muted-foreground">
                  {localTotal !== undefined ? t('search.resultsCount', { count: localTotal }) : t('search.localShownCount', { count: localResults.length })}
                </span>
              </div>
              {#if localResults.length === 0}
                <div class="panel flex flex-col items-center gap-2 py-8 text-center">
                  <SearchX class="size-6 text-muted-foreground" aria-hidden="true" />
                  <p class="text-sm font-medium">{localNextCursor ? t('search.localEmptyScanned') : t('search.localEmpty')}</p>
                  <p class="text-xs text-muted-foreground">{t('search.localHint')}</p>
                </div>
              {:else}
                <div class="overflow-hidden rounded-lg border border-border bg-card">
                  {#each localResults as msg (msg.id)}
                    <button type="button" class="flex w-full flex-col gap-0.5 border-b border-border px-3 py-2 text-left transition-colors last:border-b-0 hover:bg-muted/45" onclick={() => openMessage(msg.id)}>
                      <span class="flex min-w-0 items-center gap-1.5">
                        <span class="shrink-0">{#if msg.unread}<Mail class="size-3.5" aria-hidden="true" /><span class="sr-only">{t('list.unread')}</span>{:else}<MailOpen class="size-3.5 text-muted-foreground" aria-hidden="true" />{/if}</span>
                        <span class={cn('min-w-0 truncate text-xs', msg.unread && 'font-semibold')}>{msg.fromName || msg.fromAddress}</span>
                        {#if msg.flagged}<Star class="size-3.5 shrink-0 fill-current" role="img" aria-label={t('list.flagged')} />{/if}
                        {#if msg.hasAttachments}<Paperclip class="size-3.5 shrink-0 text-muted-foreground" role="img" aria-label={t('list.hasAttachment')} />{/if}
                        <span class="ml-auto shrink-0 text-xs text-muted-foreground" title={formatDate(msg.receivedAt, dateFormat, timeZone)}>{formatMessageDate(msg.receivedAt, relativeDates, dateFormat, timeZone, clock.now, currentLocale())}</span>
                      </span>
                      <span class="truncate text-sm font-medium">{msg.subject || t('list.noSubject')}</span>
                      <span class="flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
                        <span class="min-w-0 flex-1 truncate">{msg.snippet || ''}</span>
                        <span class="max-w-[45%] shrink-0 truncate text-xs">{msg.mailboxName || msg.mailboxEmail}</span>
                      </span>
                    </button>
                  {/each}
                </div>
              {/if}
              {#if localMoreError}
                <p class="rounded-md border border-destructive/40 bg-destructive/5 px-2 py-1.5 text-xs text-destructive" role="alert">{localMoreError}</p>
              {/if}
              {#if localNextCursor}
                <div class="flex justify-center">
                  <Button variant="outline" size="sm" loading={localLoadingMore} onclick={loadMoreLocal}>
                    {localLoadingMore ? t('search.localLoadingMore') : t('search.localLoadMore')}
                  </Button>
                </div>
              {/if}
            {:else}
              <div class="panel flex flex-col items-center gap-2 py-8 text-center">
                <Search class="size-6 text-muted-foreground" aria-hidden="true" />
                <p class="text-sm font-medium">{t('search.localHint')}</p>
                <p class="text-xs text-muted-foreground">{t('search.noQuery')}</p>
              </div>
            {/if}

          <!-- Provider results -->
          {:else}
            {#if providerLoading}
              <div class="flex flex-col gap-2" aria-label={t('search.providerRunning')}>
                <p class="flex items-center gap-1.5 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('search.providerRunning')}</p>
                {#each Array(3) as _, i (i)}<div class="panel flex flex-col gap-2"><Skeleton className="h-3.5 w-1/4" /><Skeleton className="h-4 w-2/3" /><Skeleton className="h-3 w-1/2" /></div>{/each}
              </div>
            {:else if providerError}
              <div class="panel flex flex-col items-start gap-2">
                <Banner variant="destructive" className="w-full">{providerError}</Banner>
                <Button variant="outline" size="sm" onclick={retryProviders}>{t('common.retry')}</Button>
              </div>
            {:else if providerLoaded}
              <div class="flex flex-wrap items-center justify-between gap-2">
                <h2 class="text-sm font-semibold">{t('search.resultsTitle')}</h2>
                <Button variant="ghost" size="sm" onclick={retryProviders}><RotateCw class="size-3.5" aria-hidden="true" /> {t('common.refresh')}</Button>
              </div>
              {#each providerGroups as g (g.mailboxId)}
                {@const statusBadge = providerStatusBadge(g)}
                <section class="panel flex flex-col gap-2 p-0" aria-label={g.mailboxName}>
                  <header class="flex flex-wrap items-center gap-2 border-b border-border px-3 py-2">
                    <div class="min-w-0 flex-1">
                      <h3 class="truncate text-sm font-semibold">{g.mailboxName}</h3>
                      {#if g.status === 'ok'}<p class="text-xs text-muted-foreground">{t('search.resultsCount', { count: g.messages.length })}</p>{/if}
                    </div>
                    {#if g.status === 'ok' && g.partial}<Badge variant="warning">{t('search.partial')}</Badge>{/if}
                    <Badge variant={statusBadge.variant}>
                      {#if g.status === 'ok'}<CheckCircle2 class="size-3" aria-hidden="true" />{:else if g.status === 'timeout'}<Clock class="size-3" aria-hidden="true" />{:else}<CircleAlert class="size-3" aria-hidden="true" />{/if}
                      {statusBadge.label}
                    </Badge>
                  </header>
                  {#if g.unsupported?.length}
                    <div class="mx-3 flex flex-wrap items-center gap-1.5 rounded-md border border-warning-border bg-warning-bg px-2 py-1.5 text-xs text-warning-fg" role="status">
                      <TriangleAlert class="size-3.5 shrink-0" aria-hidden="true" />
                      <span>{t('search.providerFilterUnsupported')}</span>
                      {#each g.unsupported as u (u)}<Badge variant="warning">{t('search.unsupportedChip', { filter: providerFilterLabel(u) })}</Badge>{/each}
                    </div>
                  {/if}
                  {#if g.warning}
                    <div class="mx-3 flex items-start gap-1.5 rounded-md border border-warning-border bg-warning-bg px-2 py-1.5 text-xs text-warning-fg" role="status">
                      <Info class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" /><span>{t('search.providerWarning', { warning: g.warning })}</span>
                    </div>
                  {/if}
                  {#if g.status !== 'ok'}
                    <div class="mx-3 mb-3 flex flex-col items-start gap-2 rounded-md border border-warning-border bg-warning-bg p-2.5 text-xs text-warning-fg" role="alert">
                      <p class="flex items-start gap-1.5"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{g.status === 'timeout' ? t('search.providerTimeout') : t('search.providerFailed')}</span></p>
                      {#if g.error}<p class="pl-5 font-mono text-xs opacity-90">{g.error}</p>{/if}
                    </div>
                  {:else if g.messages.length === 0}
                    <p class="px-3 pb-3 text-xs text-muted-foreground">{t('search.providerEmpty')}</p>
                  {:else}
                    <div>
                      {#each g.messages as msg (msg.id)}
                        <button type="button" class="flex w-full flex-col gap-0.5 border-b border-border px-3 py-2 text-left transition-colors last:border-b-0 hover:bg-muted/45" onclick={() => openMessage(msg.id)}>
                          <span class="flex min-w-0 items-center gap-1.5">
                            <span class="shrink-0">{#if msg.unread}<Mail class="size-3.5" aria-hidden="true" /><span class="sr-only">{t('list.unread')}</span>{:else}<MailOpen class="size-3.5 text-muted-foreground" aria-hidden="true" />{/if}</span>
                            <span class={cn('min-w-0 truncate text-xs', msg.unread && 'font-semibold')}>{msg.fromName || msg.fromAddress}</span>
                            {#if msg.flagged}<Star class="size-3.5 shrink-0 fill-current" role="img" aria-label={t('list.flagged')} />{/if}
                            <span class="ml-auto shrink-0 text-xs text-muted-foreground" title={formatDate(msg.receivedAt, dateFormat, timeZone)}>{formatMessageDate(msg.receivedAt, relativeDates, dateFormat, timeZone, clock.now, currentLocale())}</span>
                          </span>
                          <span class="truncate text-sm font-medium">{msg.subject || t('list.noSubject')}</span>
                          <span class="truncate text-xs text-muted-foreground">{msg.snippet || ''}</span>
                        </button>
                      {/each}
                    </div>
                    {#if providerMoreError[g.mailboxId]}
                      <p class="mx-3 mb-2 rounded-md border border-destructive/40 bg-destructive/5 px-2 py-1.5 text-xs text-destructive" role="alert">{providerMoreError[g.mailboxId]}</p>
                    {/if}
                    {#if g.nextPageToken}
                      <div class="px-3 pb-3">
                        <Button variant="outline" size="sm" loading={providerMoreBusy === g.mailboxId} onclick={() => loadMoreProvider(g)}>
                          {providerMoreBusy === g.mailboxId ? t('search.providerLoadingMore') : t('search.providerLoadMore')}
                        </Button>
                      </div>
                    {/if}
                  {/if}
                </section>
              {/each}
            {:else}
              <div class="panel flex flex-col items-center gap-2 py-8 text-center">
                <FolderSearch class="size-6 text-muted-foreground" aria-hidden="true" />
                <p class="text-sm font-medium">{t('search.providerIntro')}</p>
                <p class="max-w-md text-xs leading-relaxed text-muted-foreground">{t('search.providersNote')}</p>
              </div>
            {/if}
          {/if}
        </div>
      </ScrollArea>
    </section>
  {/if}

  {#if showReader}
    <section class={cn('flex h-full min-h-0 min-w-0 flex-col bg-background', singlePane ? 'w-full' : 'w-[26rem] shrink-0 xl:w-[32rem]')} data-reader-pane>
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
