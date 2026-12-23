<script lang="ts">
  import { onDestroy, onMount, tick, untrack } from 'svelte';
  import type { SettingsResponse } from '$lib/api';
  import { resources } from '$lib/resources.svelte';
  import { t, localizeError } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { cn } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import RegistryFields from '$lib/components/settings/RegistryFields.svelte';
  import ReadingSettings from '$lib/components/settings/ReadingSettings.svelte';
  import ComposeSettings from '$lib/components/settings/ComposeSettings.svelte';
  import MailboxesSettings from '$lib/components/settings/MailboxesSettings.svelte';
  import NotificationSettings from '$lib/components/settings/NotificationSettings.svelte';
  import AISettings from '$lib/components/settings/AISettings.svelte';
  import RuntimeSettings from '$lib/components/settings/RuntimeSettings.svelte';
  import SystemSettings from '$lib/components/settings/SystemSettings.svelte';
  import SecuritySection from '$lib/components/settings/SecuritySection.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import {
    ArrowLeft, RefreshCw, SlidersHorizontal, BookOpen, PencilLine, AtSign, BellRing,
    Sparkles, Activity, Server, LockKeyhole
  } from '@lucide/svelte';

  type SectionKey =
    | 'interface' | 'reading' | 'compose' | 'mailboxes' | 'notifications'
    | 'ai' | 'runtime' | 'system' | 'security';

  const SECTIONS: { key: SectionKey; icon: any }[] = [
    { key: 'interface', icon: SlidersHorizontal },
    { key: 'reading', icon: BookOpen },
    { key: 'compose', icon: PencilLine },
    { key: 'mailboxes', icon: AtSign },
    { key: 'notifications', icon: BellRing },
    { key: 'ai', icon: Sparkles },
    { key: 'runtime', icon: Activity },
    { key: 'system', icon: Server },
    { key: 'security', icon: LockKeyhole }
  ];

  const NEEDS_SETTINGS: SectionKey[] = ['interface', 'reading', 'compose', 'notifications', 'runtime', 'security'];

  const LEGACY_SECTIONS: Record<string, { section: SectionKey; focus?: string }> = {
    appearance: { section: 'interface' },
    background: { section: 'runtime' },
    cache: { section: 'runtime' },
    privacy: { section: 'reading', focus: 'privacy' },
    composition: { section: 'compose' },
    identity: { section: 'mailboxes' },
    routing: { section: 'notifications', focus: 'routing' },
    limits: { section: 'runtime', focus: 'limits' },
    server: { section: 'system', focus: 'server' },
    database: { section: 'system', focus: 'database' },
    connections: { section: 'mailboxes' },
    mcp: { section: 'ai', focus: 'mcp' },
    maintenance: { section: 'runtime', focus: 'maintenance' },
    about: { section: 'system', focus: 'about' }
  };

  const FOCUS_TARGETS: Record<string, string> = {
    privacy: 'privacy',
    routing: 'routing',
    mcp: 'mcp',
    limits: 'limits',
    server: 'server',
    database: 'database',
    about: 'about',
    maintenance: 'maintenance',
    identity: 'identity',
    folders: 'identity-folders'
  };

  function legacyRoute(raw: string, focus: string): { section: SectionKey; focus: string } | null {
    if (raw === 'identity') {
      if (focus === 'identity') return { section: 'compose', focus: 'identity' };
      if (focus === 'folders') return { section: 'mailboxes', focus: 'folders' };
      return { section: 'mailboxes', focus: '' };
    }
    const hit = LEGACY_SECTIONS[raw];
    if (!hit) return null;
    return { section: hit.section, focus: hit.focus || '' };
  }

  const mailboxes = $derived(resources.mailboxes || []);
  let response = $state<SettingsResponse | null>(null);
  let loading = $state(true);
  let loadError = $state('');
  let sectionDirty = $state(false);

  let unsavedOpen = $state(false);
  let pendingAction = $state<{ kind: 'section'; value: string } | { kind: 'scope'; value: string } | { kind: 'back' } | null>(null);
  let seq = 0;
  let focusedKey = '';

  const section = $derived.by<SectionKey>(() => {
    if (router.route.path === '/settings') return 'interface';
    const raw = router.route.path.split('/')[2] || '';
    const focus = router.route.query.get('focus') || '';
    if (SECTIONS.some((s) => s.key === raw)) return raw as SectionKey;
    return legacyRoute(raw, focus)?.section ?? 'interface';
  });

  const selectedMailboxId = $derived.by(() => {
    const q = router.route.query.get('mailboxId') || '';
    // Start a directly linked mailbox request alongside the mailbox list.
    return !resources.mailboxes || mailboxes.some((m) => m.id === q) ? q : '';
  });
  const selectedMailbox = $derived(mailboxes.find((m) => m.id === selectedMailboxId) || null);
  const scopeOptions = $derived([
    { value: '', label: t('settings.scopeGlobalOption') },
    ...mailboxes.map((m) => ({ value: m.id, label: t('settings.scopeMailboxOption', { mailbox: m.name }) }))
  ]);
  const needsSettings = $derived(NEEDS_SETTINGS.includes(section));

  $effect(() => {
    const path = router.route.path;
    if (path === '/settings') return;
    const raw = path.split('/')[2] || '';
    if (SECTIONS.some((s) => s.key === raw)) return;
    const focus = router.route.query.get('focus') || '';
    const target = legacyRoute(raw, focus) ?? { section: 'interface' as SectionKey, focus: '' };
    const q = new URLSearchParams(router.route.query);
    if (target.focus) q.set('focus', target.focus);
    else q.delete('focus');
    const qs = q.toString();
    router.navigate(`/settings/${target.section}${qs ? `?${qs}` : ''}`, { replace: true });
  });

  $effect(() => {
    const scope = selectedMailboxId;
    const needed = needsSettings;
    untrack(() => {
      seq++;
      sectionDirty = false;
      response = null;
      loading = false;
      loadError = '';
      if (needed) void loadSettings(scope);
    });
  });

  $effect(() => {
    const current = section;
    untrack(() => {
      if (current) void loadMailboxes();
    });
  });

  $effect(() => {
    const current = section;
    void tick().then(() => {
      const active = document.querySelector<HTMLElement>('.settings-mobile-nav button.active');
      if (active && window.matchMedia('(max-width: 900px)').matches) {
        active.scrollIntoView({ inline: 'center', block: 'nearest' });
      }
    });
    void current;
  });

  $effect(() => {
    const focus = router.route.query.get('focus') || '';
    const targetId = FOCUS_TARGETS[focus];
    if (!targetId) {
      focusedKey = '';
      return;
    }
    const current = section;
    const ready = !needsSettings || (!loading && Boolean(response));
    const key = `${current}:${selectedMailboxId}:${focus}`;
    if (!ready || focusedKey === key) return;
    focusedKey = key;
    untrack(() => scrollToFocus(targetId));
  });

  // Merged pages mount several sections whose content loads asynchronously and
  // changes height. Wait until the target's offset stabilizes, then scroll the
  // settings pane so deep links land on the requested card.
  function scrollToFocus(id: string) {
    const started = performance.now();
    let lastTop = Number.NaN;
    let lastChange = started;
    const step = () => {
      const target = document.getElementById(id);
      const container = document.querySelector<HTMLElement>('.settings-main');
      if (!target || !container) {
        if (performance.now() - started < 3000) requestAnimationFrame(step);
        return;
      }
      const top = target.getBoundingClientRect().top - container.getBoundingClientRect().top + container.scrollTop;
      const now = performance.now();
      if (Number.isNaN(lastTop) || Math.abs(top - lastTop) >= 1) {
        lastTop = top;
        lastChange = now;
      }
      if (now - lastChange >= 180 || now - started > 3000) {
        container.scrollTo({ top: Math.max(0, top - 8) });
        return;
      }
      requestAnimationFrame(step);
    };
    requestAnimationFrame(step);
  }

  onMount(() => {
    window.addEventListener('beforeunload', onBeforeUnload);
    return resources.subscribe((event) => {
      if (document.hidden) return;
      if ((event.kind === 'settings' || event.kind === 'resume') && !sectionDirty && needsSettings &&
          (!event.mailboxId || event.mailboxId === selectedMailboxId) && event.op !== 'privacy') {
        void loadSettings(selectedMailboxId);
      }
      if (event.kind === 'resume' || event.kind === 'mailboxes' || (event.kind === 'purge' && event.op === 'remove')) {
        void loadMailboxes();
      }
    });
  });

  onDestroy(() => {
    window.removeEventListener('beforeunload', onBeforeUnload);
    seq += 1;
  });

  function onBeforeUnload(e: BeforeUnloadEvent) {
    if (sectionDirty) {
      e.preventDefault();
      e.returnValue = '';
    }
  }

  async function loadMailboxes(force = false) {
    try {
      await resources.getMailboxes(force);
      if (router.route.path.startsWith('/settings') && router.route.query.get('mailboxId') && !selectedMailboxId) {
        router.replaceQuery({}, `/settings/${section}`);
      }
    } catch {
      // Leave the current scope intact when validation is unavailable.
    }
  }

  async function loadSettings(scope: string, force = false) {
    const token = ++seq;
    if (!force) response = resources.peekSettings(scope) ?? null;
    loading = force || !response;
    loadError = '';
    try {
      const resp = await resources.getSettings(scope, force);
      if (token !== seq || sectionDirty) return;
      response = resp;
    } catch (err) {
      if (token !== seq) return;
      loadError = localizeError(err);
    } finally {
      if (token === seq) loading = false;
    }
  }

  function valueOf(resp: SettingsResponse, key: string): unknown {
    const item = resp.snapshot?.items?.[key];
    if (item && item.value !== undefined) return item.value;
    const def = resp.definitions?.find((d) => d.key === key);
    return def?.default;
  }

  async function onSaved(resp: SettingsResponse) {
    response = resp;
    if (section === 'interface') {
      const language = String(valueOf(resp, 'appearance.language') ?? 'zh-CN');
      const theme = String(valueOf(resp, 'appearance.theme') ?? 'system');
      const density = String(valueOf(resp, 'appearance.density') ?? 'comfortable');
      await app.applyAppearance({ language, theme, density });
    }
  }

  async function onRootChanged() {
    await Promise.allSettled([loadMailboxes(), needsSettings && loadSettings(selectedMailboxId)]);
  }

  function goSection(next: string) {
    if (next === section) return;
    const suffix = selectedMailboxId ? `?mailboxId=${encodeURIComponent(selectedMailboxId)}` : '';
    router.navigate(`/settings/${next}${suffix}`);
    sectionDirty = false;
  }

  function navigateSection(next: string) {
    if (next === section) return;
    if (sectionDirty) {
      pendingAction = { kind: 'section', value: next };
      unsavedOpen = true;
      return;
    }
    goSection(next);
  }

  function applyScope(value: string) {
    const suffix = value ? `?mailboxId=${encodeURIComponent(value)}` : '';
    router.navigate(`/settings/${section}${suffix}`, { replace: true });
  }

  function requestScope(value: string) {
    if (value === selectedMailboxId) return;
    if (sectionDirty) {
      pendingAction = { kind: 'scope', value };
      unsavedOpen = true;
      return;
    }
    applyScope(value);
  }

  function requestBack() {
    if (sectionDirty) {
      pendingAction = { kind: 'back' };
      unsavedOpen = true;
      return;
    }
    router.navigate(router.mainHref());
  }

  function discardAndContinue() {
    unsavedOpen = false;
    const action = pendingAction;
    pendingAction = null;
    sectionDirty = false;
    if (!action) return;
    if (action.kind === 'section') goSection(action.value);
    else if (action.kind === 'scope') applyScope(action.value);
    else router.navigate(router.mainHref());
  }

  function stayEditing() {
    unsavedOpen = false;
    pendingAction = null;
  }

  function refresh() {
    void loadMailboxes(true);
    if (needsSettings) void loadSettings(selectedMailboxId, true);
  }
</script>

<svelte:head><title>{t('settings.title')} · {t('common.appName')}</title></svelte:head>

<div class="settings-shell">
  <header class="settings-top">
    <IconButton label={t('settings.backToMail')} onclick={requestBack}>
      <ArrowLeft class="size-4" aria-hidden="true" />
    </IconButton>
    <h1>{t('settings.title')}</h1>
    <span class="head-spacer"></span>
    <div class="scope-wrap">
      <Select value={selectedMailboxId} options={scopeOptions} ariaLabel={t('settings.scopeSelector')} onValueChange={requestScope} />
    </div>
    <IconButton label={t('common.refresh')} disabled={loading || sectionDirty} onclick={refresh}>
      <RefreshCw class={loading ? 'size-4 animate-spin' : 'size-4'} aria-hidden="true" />
    </IconButton>
  </header>

  <nav class="settings-mobile-nav" aria-label={t('settings.navLabel')}>
    {#each SECTIONS as s (s.key)}
      {@const Icon = s.icon}
      <button
        type="button"
        role="tab"
        aria-selected={section === s.key}
        class={cn(section === s.key && 'active')}
        onclick={() => navigateSection(s.key)}
      >
        <Icon class="size-3.5" aria-hidden="true" /> {t(`settings.section.${s.key}`)}
      </button>
    {/each}
  </nav>

  <div class="settings-layout">
    <aside class="settings-nav" aria-label={t('settings.navLabel')}>
      <div class="settings-nav-inner">
        {#each SECTIONS as s (s.key)}
          {@const Icon = s.icon}
          <button
            type="button"
            class={cn(section === s.key && 'active')}
            aria-current={section === s.key ? 'page' : undefined}
            onclick={() => navigateSection(s.key)}
          >
            <Icon class="size-4 shrink-0" aria-hidden="true" />
            <span class="min-w-0 truncate">{t(`settings.section.${s.key}`)}</span>
          </button>
        {/each}
      </div>
    </aside>

    <main class="settings-main scroll-area">
      <div class="settings-content">
        <header class="section-head">
          <h2 class="flex items-center gap-1.5">
            {t(`settings.section.${section}`)}
            <HintTip
              text={t(`settings.section.${section}.desc`)}
              ariaLabel={t('common.helpLabel', { label: t(`settings.section.${section}`) })}
            />
          </h2>
        </header>

        <div class="settings-section-body">
          {#if loadError}
            <Banner variant="destructive">
              {#snippet actions()}<Button variant="outline" size="sm" onclick={refresh}>{t('common.retry')}</Button>{/snippet}
              <span class="flex-1">{loadError}</span>
            </Banner>
          {/if}

          {#if needsSettings}
            {#if loading && !response}
              <div class="flex flex-col gap-3">
                <Skeleton className="h-28 w-full" /><Skeleton className="h-28 w-full" /><Skeleton className="h-20 w-full" />
              </div>
            {:else if response}
              {#if section === 'interface'}
                <RegistryFields
                  keys={['appearance.language', 'appearance.theme', 'appearance.density', 'appearance.layout', 'appearance.pageSize', 'appearance.dateFormat', 'appearance.relativeDates', 'appearance.timeZone']}
                  {response}
                  mailboxId={selectedMailboxId}
                  {mailboxes}
                  bind:dirty={sectionDirty}
                  onSaved={onSaved}
                />
              {:else if section === 'reading'}
                <ReadingSettings {response} mailboxId={selectedMailboxId} {mailboxes} onSaved={onSaved} bind:dirty={sectionDirty} />
              {:else if section === 'compose'}
                <ComposeSettings {response} mailboxId={selectedMailboxId} {mailboxes} onSaved={onSaved} onMailboxChanged={onRootChanged} bind:dirty={sectionDirty} />
              {:else if section === 'notifications'}
                <NotificationSettings {response} mailboxId={selectedMailboxId} {mailboxes} onSaved={onSaved} bind:dirty={sectionDirty} />
              {:else if section === 'runtime'}
                <RuntimeSettings {response} mailboxId={selectedMailboxId} {mailboxes} onSaved={onSaved} onNavigate={navigateSection} bind:dirty={sectionDirty} />
              {:else if section === 'security'}
                <SecuritySection {response} mailboxId={selectedMailboxId} {mailboxes} onSaved={onSaved} onChanged={onRootChanged} bind:dirty={sectionDirty} />
              {/if}
            {/if}
          {:else if section === 'mailboxes'}
            <MailboxesSettings {mailboxes} mailboxId={selectedMailboxId} onChanged={onRootChanged} bind:dirty={sectionDirty} />
          {:else if section === 'ai'}
            <AISettings bind:dirty={sectionDirty} />
          {:else if section === 'system'}
            <SystemSettings />
          {/if}
        </div>
      </div>
    </main>
  </div>
</div>

<AlertDialog
  bind:open={unsavedOpen}
  title={t('settings.unsavedConfirmTitle')}
  description={t('settings.unsavedConfirmBody')}
  confirmLabel={t('settings.unsavedLeave')}
  cancelLabel={t('settings.unsavedStay')}
  destructive
  onConfirm={discardAndContinue}
  onCancel={stayEditing}
/>
