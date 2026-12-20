<script lang="ts">
  import { onMount, tick } from 'svelte';
  import {
    api, type MailboxView, type MessageRow, type ProviderSearchGroup, type ProviderSearchQuery
  } from '$lib/api';
  import { t, localizeError, hasKey, currentLocale } from '$lib/i18n/index.svelte';
  import { saveScroll, readScroll } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { cn, formatDate, formatMessageDate } from '$lib/utils';
  import { clock } from '$lib/clock.svelte';
  import ReaderPane from '$lib/components/ReaderPane.svelte';
  import AdvancedSearchDialog from '$lib/components/AdvancedSearchDialog.svelte';
  import PaneSplitter from '$lib/components/PaneSplitter.svelte';
  import {
    SEARCH_READER_WIDTH_KEY, SEARCH_READER_MIN, SEARCH_RESULTS_MIN,
    clampWidth, loadStoredWidth, saveStoredWidth, defaultSearchReaderWidth
  } from '$lib/layout-widths';
  import Button from '$lib/components/ui/Button.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import ScrollArea from '$lib/components/ui/ScrollArea.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import Switch from '$lib/components/ui/Switch.svelte';
  import {
    buildSearchParams,
    conditionLabel,
    conditionsFromParams,
    conditionsToDrafts,
    draftsToConditions,
    scopeLabel,
    type ConditionDraft,
    type SearchFormState
  } from '$lib/search-conditions';
  import {
    ArrowLeft, Search, X, LoaderCircle, CircleAlert, Mail, MailOpen, Star, Paperclip,
    SearchX, RotateCw, Info, TriangleAlert, CheckCircle2, Clock, SlidersHorizontal
  } from '@lucide/svelte';

  let mailboxes = $state<MailboxView[]>([]);
  let mailboxesLoaded = $state(false);
  let pageSize = $state(50);
  let dateFormat = $state('yyyy-MM-dd HH:mm');
  let relativeDates = $state(true);
  let timeZone = $state('');
  let searchReaderWidth = $state(defaultSearchReaderWidth());
  let viewportWidth = $state(0);

  let isNarrow = $state(false);
  let upstream = $state(false);
  let q = $state('');
  let matchAny = $state(false);
  let conditions = $state<ConditionDraft[]>([]);
  let localMailboxId = $state('');
  let localFolderId = $state('');
  let selectedMailboxes = $state<Set<string>>(new Set());
  let advancedOpen = $state(false);
  let advancedInitial = $state<SearchFormState>({
    upstream: false,
    q: '',
    matchAny: false,
    conditions: [],
    localMailboxId: '',
    localFolderId: '',
    selectedMailboxes: []
  });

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
  const appliedConditions = $derived(draftsToConditions(conditions).conditions);
  const hasBodyCondition = $derived(appliedConditions.some((c) => c.field === 'body'));
  const localBodyBlocked = $derived(!upstream && hasBodyCondition);
  const localSkippedForBody = $derived(upstream && hasBodyCondition);
  const anyLoading = $derived(localLoading || (upstream && providerLoading));
  const visibleResults = $derived.by<MessageRow[]>(() => {
    const local = localSkippedForBody ? [] : localResults;
    if (!upstream) return local;
    const merged = new Map<string, MessageRow>();
    for (const m of local) merged.set(`${m.mailboxId}:${m.providerId || m.id}`, m);
    for (const group of providerGroups) {
      if (group.status !== 'ok') continue;
      for (const m of group.messages || []) {
        const key = `${m.mailboxId}:${m.providerId || m.id}`;
        if (!merged.has(key)) merged.set(key, m);
      }
    }
    return [...merged.values()].sort((a, b) => {
      const diff = new Date(b.receivedAt).getTime() - new Date(a.receivedAt).getTime();
      return diff !== 0 ? diff : b.id.localeCompare(a.id);
    });
  });
  const providerHasFailure = $derived(providerGroups.some((g) => g.status !== 'ok'));
  const viewportW = $derived(viewportWidth || 1280);
  const maxSearchReaderWidth = $derived(Math.max(SEARCH_READER_MIN, viewportW - SEARCH_RESULTS_MIN));
  const effectiveReaderWidth = $derived(clampWidth(searchReaderWidth, SEARCH_READER_MIN, maxSearchReaderWidth));

  onMount(() => {
    viewportWidth = window.innerWidth;
    searchReaderWidth = loadStoredWidth(
      SEARCH_READER_WIDTH_KEY,
      defaultSearchReaderWidth(),
      SEARCH_READER_MIN,
      4000
    );
    const onWinResize = () => { viewportWidth = window.innerWidth; };
    window.addEventListener('resize', onWinResize);
    mediaQuery = window.matchMedia('(max-width: 820px)');
    isNarrow = mediaQuery.matches;
    const onMq = (e: MediaQueryListEvent) => { isNarrow = e.matches; };
    mediaQuery.addEventListener('change', onMq);
    void init();
    return () => {
      mediaQuery?.removeEventListener('change', onMq);
      window.removeEventListener('resize', onWinResize);
    };
  });

  function setReaderWidth(next: number) {
    searchReaderWidth = next;
    saveStoredWidth(SEARCH_READER_WIDTH_KEY, next);
  }

  function resetReaderWidth() {
    const next = defaultSearchReaderWidth();
    searchReaderWidth = next;
    saveStoredWidth(SEARCH_READER_WIDTH_KEY, next);
  }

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
    upstream = qs.get('upstream') === '1' || qs.get('tab') === 'providers';
    q = qs.get('q') || '';
    matchAny = qs.get('match') === 'any';
    conditions = conditionsToDrafts(conditionsFromParams(qs));
    localMailboxId = qs.get('mailboxId') || '';
    localFolderId = qs.get('folderId') || '';
    if (upstream) {
      const idsParam = qs.get('mailboxIds');
      if (idsParam !== null) {
        selectedMailboxes = new Set(idsParam.split(',').map((s) => s.trim()).filter(Boolean));
        selectionTouched = true;
      } else {
        selectionTouched = false;
        selectedMailboxes = mailboxesLoaded ? new Set(mailboxes.map((m) => m.id)) : new Set();
      }
    }
  }

  function maybeRun(qs: URLSearchParams) {
    if (qs.get('ran') !== '1') {
      if (lastRunRequestKey) {
        localSeq += 1;
        providerSeq += 1;
        resetLocalState();
        resetProviderState();
      }
      lastRunRequestKey = '';
      activeKey = '';
      return;
    }
    const nextUpstream = qs.get('upstream') === '1' || qs.get('tab') === 'providers';
    if (nextUpstream && !mailboxesLoaded) return;
    const key = searchKey(qs);
    if (key === lastRunRequestKey) return;
    // Popstate to a previously executed query: re-run from URL so Back restores results.
    lastRunRequestKey = key;
    activeKey = key;
    pendingScrollKey = key;
    if (!nextUpstream) {
      providerSeq += 1;
      resetProviderState();
    }
    void executeLocal();
    if (nextUpstream) void executeProviders();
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

  function resetProviderState() {
    providerGroups = [];
    providerLoaded = false;
    providerError = '';
    providerLoading = false;
    providerMoreBusy = '';
    providerMoreError = {};
    lastProviderQuery = null;
    lastProviderMailboxes = [];
  }

  function clearFilters() {
    localSeq += 1;
    providerSeq += 1;
    q = '';
    matchAny = false;
    conditions = [];
    localMailboxId = '';
    localFolderId = '';
    selectedMailboxes = new Set(mailboxes.map((m) => m.id));
    selectionTouched = false;
    resetLocalState();
    resetProviderState();
    activeKey = '';
    lastRunRequestKey = '';
    router.navigate(`/search${upstream ? '?upstream=1' : ''}`, { replace: true });
  }

  function setUpstream(next: boolean) {
    if (upstream === next) return;
    const wasRan = router.route.query.get('ran') === '1';
    const state = currentFormState();
    state.upstream = next;
    if (next && state.selectedMailboxes.length === 0) {
      state.selectedMailboxes = mailboxes.map((m) => m.id);
    }
    router.navigate(`/search?${buildSearchParams(state, wasRan).toString()}`);
  }

  function currentFormState(): SearchFormState {
    return {
      upstream,
      q,
      matchAny,
      conditions: conditions.length ? conditions.map((c) => ({ ...c })) : [],
      localMailboxId,
      localFolderId,
      selectedMailboxes: [...selectedMailboxes]
    };
  }

  function openAdvancedSearch() {
    advancedInitial = currentFormState();
    advancedOpen = true;
  }

  function applyAdvancedSearch(state: SearchFormState) {
    saveSearchScroll();
    router.navigate(`/search?${buildSearchParams(state, true).toString()}`);
  }

  function localQuerySnapshot(): LocalSearchQuery {
    const conds = appliedConditions;
    return {
      q: q.trim() || undefined,
      mailboxId: localMailboxId || undefined,
      folderId: localFolderId || undefined,
      conditions: conds.length ? conds : undefined,
      match: matchAny ? 'any' : undefined,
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
    if (localBodyBlocked || localSkippedForBody) {
      localLoading = false;
      localError = '';
      localLoaded = false;
      lastLocalQuery = null;
      return;
    }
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
    const conds = appliedConditions;
    return {
      text: q.trim() || undefined,
      conditions: conds.length ? conds : undefined,
      matchAny: matchAny || undefined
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

  function providerFilterLabel(key: string): string {
    const k = `search.providerFilter.${key}`;
    if (hasKey(k)) return t(k);
    const [field, op] = key.split(':');
    const fieldKey = `search.field.${field}`;
    const opKey = `search.op.${op}`;
    if (op && hasKey(fieldKey) && hasKey(opKey)) {
      return `${t(fieldKey)} · ${t(opKey)}`;
    }
    if (hasKey(fieldKey)) return t(fieldKey);
    return key;
  }

  function providerStatusBadge(g: ProviderSearchGroup): { variant: 'success' | 'destructive' | 'warning'; label: string } {
    if (g.status === 'ok') {
      if (g.partial) return { variant: 'warning', label: t('search.partial') };
      return { variant: 'success', label: t('search.statusOk') };
    }
    if (g.status === 'timeout') return { variant: 'warning', label: t('search.statusTimeout') };
    return { variant: 'destructive', label: t('search.statusError') };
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
        </div>
      </div>

      <ScrollArea className="min-h-0 flex-1" bind:viewport={searchViewport} onscroll={saveSearchScroll}>
        <div class="mx-auto flex w-full max-w-4xl flex-col gap-4 px-3 py-3 md:px-5 md:py-4">
          <!-- Applied search conditions -->
          <section class="panel flex flex-col gap-3" aria-label={t('search.criteria.title')}>
            <div class="flex flex-wrap items-start justify-between gap-2">
              <div class="min-w-0">
                <h2 class="text-sm font-semibold">{t('search.criteria.title')}</h2>
                <p class="mt-0.5 text-xs text-muted-foreground">{scopeLabel(currentFormState(), mailboxes)}</p>
              </div>
              <div class="flex flex-wrap items-center gap-1.5">
                <Button variant="outline" size="sm" onclick={openAdvancedSearch}>
                  <SlidersHorizontal class="size-3.5" aria-hidden="true" />
                  {q.trim() || appliedConditions.length ? t('search.criteria.modify') : t('search.criteria.open')}
                </Button>
                {#if q.trim() || appliedConditions.length}
                  <Button variant="ghost" size="sm" onclick={clearFilters}>
                    <X class="size-3.5" aria-hidden="true" /> {t('search.clear')}
                  </Button>
                {/if}
              </div>
            </div>
            <div class="flex flex-wrap items-center justify-between gap-2 rounded-md border border-border bg-muted/35 px-2.5 py-2">
              <label class="flex items-center gap-2 text-xs">
                <Switch checked={upstream} onCheckedChange={setUpstream} ariaLabel={t('search.upstreamToggle')} />
                <span class="font-medium">{t('search.upstreamToggle')}</span>
              </label>
              <span class="text-xs text-muted-foreground">{t('search.upstreamHint')}</span>
            </div>
            {#if q.trim() || appliedConditions.length}
              <div class="flex flex-wrap items-center gap-1.5">
                {#if q.trim()}<Badge>{t('search.criteria.keyword', { value: q.trim() })}</Badge>{/if}
                {#each appliedConditions as cond, i (`${cond.field}-${cond.op}-${cond.value || ''}-${i}`)}
                  <Badge>{conditionLabel(cond)}</Badge>
                {/each}
                <span class="ml-1 text-xs text-muted-foreground">
                  {matchAny ? t('search.advanced.matchAny') : t('search.advanced.matchAll')}
                </span>
              </div>
            {:else}
              <p class="text-xs text-muted-foreground">{t('search.criteria.empty')}</p>
            {/if}
            {#if localBodyBlocked}
              <Banner variant="warning">{t('search.criteria.localBodyWarning')}</Banner>
            {:else if localSkippedForBody}
              <p class="text-xs text-muted-foreground">{t('search.criteria.localSkippedBody')}</p>
            {/if}
          </section>

          {#if localError}
            <div class="panel flex flex-col items-start gap-2">
              <Banner variant="destructive" className="w-full">{localError}</Banner>
              <Button variant="outline" size="sm" onclick={executeLocal}>{t('common.retry')}</Button>
            </div>
          {/if}

          {#if upstream && providerError}
            <div class="panel flex flex-col items-start gap-2">
              <Banner variant="destructive" className="w-full">{providerError}</Banner>
              <Button variant="outline" size="sm" onclick={retryProviders}>{t('common.retry')}</Button>
            </div>
          {/if}

          {#if upstream && (providerLoading || providerLoaded)}
            <section class="panel flex flex-col gap-2 p-0" aria-label={t('search.upstreamStatusTitle')}>
              <header class="flex flex-wrap items-center gap-2 border-b border-border px-3 py-2">
                <h2 class="text-sm font-semibold">{t('search.upstreamStatusTitle')}</h2>
                {#if providerLoading}
                  <span class="flex items-center gap-1.5 text-xs text-muted-foreground" role="status">
                    <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('search.providerRunning')}
                  </span>
                {/if}
                <span class="flex-1"></span>
                <Button variant="ghost" size="sm" onclick={retryProviders} disabled={providerLoading}>
                  <RotateCw class="size-3.5" aria-hidden="true" /> {t('common.refresh')}
                </Button>
              </header>
              {#if providerGroups.length === 0}
                <div class="flex flex-col gap-2 p-3">
                  {#if providerLoading}
                    {#each Array(2) as _, i (i)}<Skeleton className="h-5 w-2/3" />{/each}
                  {:else}
                    <p class="text-xs text-muted-foreground">{t('search.providerIntro')}</p>
                  {/if}
                </div>
              {:else}
                <div class="flex flex-col gap-2 p-3">
                  {#each providerGroups as g (g.mailboxId)}
                    {@const statusBadge = providerStatusBadge(g)}
                    <div class="flex flex-col gap-1.5 rounded-md border border-border px-2.5 py-2">
                      <div class="flex flex-wrap items-center gap-2">
                        <span class="text-xs font-semibold">{g.mailboxName}</span>
                        {#if g.status === 'ok'}
                          <span class="text-xs text-muted-foreground">{t('search.resultsCount', { count: g.messages.length })}</span>
                        {/if}
                        {#if g.status === 'ok' && g.partial}<Badge variant="warning">{t('search.partial')}</Badge>{/if}
                        <Badge variant={statusBadge.variant}>
                          {#if g.status === 'ok'}<CheckCircle2 class="size-3" aria-hidden="true" />{:else if g.status === 'timeout'}<Clock class="size-3" aria-hidden="true" />{:else}<CircleAlert class="size-3" aria-hidden="true" />{/if}
                          {statusBadge.label}
                        </Badge>
                        <span class="flex-1"></span>
                        {#if g.nextPageToken}
                          <Button variant="outline" size="sm" loading={providerMoreBusy === g.mailboxId} onclick={() => loadMoreProvider(g)}>
                            {providerMoreBusy === g.mailboxId ? t('search.providerLoadingMore') : t('search.providerLoadMore')}
                          </Button>
                        {/if}
                      </div>
                      {#if g.unsupported?.length}
                        <div class="flex flex-wrap items-center gap-1.5 text-xs text-warning-fg" role="status">
                          <TriangleAlert class="size-3.5 shrink-0" aria-hidden="true" />
                          <span>{t('search.providerFilterUnsupported')}</span>
                          {#each g.unsupported as u (u)}<Badge variant="warning">{t('search.unsupportedChip', { filter: providerFilterLabel(u) })}</Badge>{/each}
                        </div>
                      {/if}
                      {#if g.warning}
                        <p class="flex items-start gap-1.5 text-xs text-warning-fg" role="status">
                          <Info class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" /><span>{t('search.providerWarning', { warning: g.warning })}</span>
                        </p>
                      {/if}
                      {#if g.status !== 'ok'}
                        <div class="flex flex-col gap-1 rounded-md border border-warning-border bg-warning-bg p-2 text-xs text-warning-fg" role="alert">
                          <p class="flex items-start gap-1.5"><CircleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" /><span>{g.status === 'timeout' ? t('search.providerTimeout') : t('search.providerFailed')}</span></p>
                          {#if g.error}<p class="pl-5 font-mono text-xs opacity-90">{g.error}</p>{/if}
                        </div>
                      {:else if g.messages.length === 0}
                        <p class="text-xs text-muted-foreground">{t('search.providerEmpty')}</p>
                      {/if}
                      {#if providerMoreError[g.mailboxId]}
                        <p class="rounded-md border border-destructive/40 bg-destructive/5 px-2 py-1.5 text-xs text-destructive" role="alert">{providerMoreError[g.mailboxId]}</p>
                      {/if}
                    </div>
                  {/each}
                </div>
              {/if}
            </section>
          {/if}

          {#if anyLoading && visibleResults.length === 0}
            <div class="flex flex-col gap-2" aria-label={t('search.searching')}>
              <p class="flex items-center gap-1.5 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('search.searching')}</p>
              {#each Array(4) as _, i (i)}<div class="panel flex flex-col gap-2"><Skeleton className="h-3.5 w-1/3" /><Skeleton className="h-4 w-2/3" /><Skeleton className="h-3 w-1/2" /></div>{/each}
            </div>
          {:else if visibleResults.length > 0}
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="flex items-center gap-2">
                <h2 class="text-sm font-semibold">{t('search.resultsTitle')}</h2>
                {#if anyLoading}
                  <span class="flex items-center gap-1.5 text-xs text-muted-foreground" role="status">
                    <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('search.searching')}
                  </span>
                {/if}
              </div>
              <span class="text-xs text-muted-foreground">
                {#if upstream}
                  {t('search.shownCount', { count: visibleResults.length })}
                {:else if localTotal !== undefined}
                  {t('search.resultsCount', { count: localTotal })}
                {:else}
                  {t('search.localShownCount', { count: localResults.length })}
                {/if}
              </span>
            </div>
            <div class="overflow-hidden rounded-lg border border-border bg-card">
              {#each visibleResults as msg (msg.id)}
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
                    <span class="max-w-[45%] shrink-0 truncate text-xs">{msg.mailboxEmail || msg.mailboxName}</span>
                  </span>
                </button>
              {/each}
            </div>
            {#if localMoreError}
              <p class="rounded-md border border-destructive/40 bg-destructive/5 px-2 py-1.5 text-xs text-destructive" role="alert">{localMoreError}</p>
            {/if}
            {#if localNextCursor && !localSkippedForBody && !localBodyBlocked}
              <div class="flex justify-center">
                <Button variant="outline" size="sm" loading={localLoadingMore} onclick={loadMoreLocal}>
                  {localLoadingMore ? t('search.localLoadingMore') : t('search.localLoadMore')}
                </Button>
              </div>
            {/if}
          {:else if !anyLoading}
            {#if localBodyBlocked}
              <div class="panel flex flex-col items-center gap-2 py-8 text-center">
                <SearchX class="size-6 text-muted-foreground" aria-hidden="true" />
                <p class="text-sm font-medium">{t('search.localBodyOnlyUpstream')}</p>
              </div>
            {:else if !localLoaded && !(upstream && providerLoaded)}
              <div class="panel flex flex-col items-center gap-2 py-8 text-center">
                <Search class="size-6 text-muted-foreground" aria-hidden="true" />
                <p class="text-sm font-medium">{t('search.localHint')}</p>
                <p class="text-xs text-muted-foreground">{t('search.noQuery')}</p>
              </div>
            {:else}
              <div class="panel flex flex-col items-center gap-2 py-8 text-center">
                <SearchX class="size-6 text-muted-foreground" aria-hidden="true" />
                {#if upstream && providerHasFailure}
                  <p class="text-sm font-medium">{t('search.emptyPartial')}</p>
                {:else if upstream}
                  <p class="text-sm font-medium">{t('search.emptyUpstream')}</p>
                {:else}
                  <p class="text-sm font-medium">{localNextCursor ? t('search.localEmptyScanned') : t('search.localEmpty')}</p>
                  <p class="text-xs text-muted-foreground">{t('search.localHint')}</p>
                {/if}
              </div>
            {/if}
          {/if}
        </div>
      </ScrollArea>
    </section>
  {/if}

  {#if showSearch && showReader && !singlePane}
    <PaneSplitter
      value={effectiveReaderWidth}
      min={SEARCH_READER_MIN}
      max={maxSearchReaderWidth}
      direction={-1}
      label={t('layout.resizeReader')}
      onsize={setReaderWidth}
      onreset={resetReaderWidth}
    />
  {/if}

  {#if showReader}
    <section
      class={cn('flex h-full min-h-0 min-w-0 flex-col bg-background', singlePane && 'w-full')}
      style={singlePane ? undefined : `width:${effectiveReaderWidth}px;flex:0 0 ${effectiveReaderWidth}px`}
      data-reader-pane
    >
      <ReaderPane
        messageId={selectedId}
        searchScopeMailboxId={localMailboxId}
        showBack={singlePane && Boolean(selectedId)}
        onback={closeMessage}
        onchanged={handleReaderChanged}
        onclose={closeMessage}
      />
    </section>
  {/if}
</div>

<AdvancedSearchDialog
  bind:open={advancedOpen}
  {mailboxes}
  initial={advancedInitial}
  onSearch={applyAdvancedSearch}
/>
