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
  import BackgroundSection from '$lib/components/settings/BackgroundSection.svelte';
  import PrivacySection from '$lib/components/settings/PrivacySection.svelte';
  import CompositionSection from '$lib/components/settings/CompositionSection.svelte';
  import IdentitySection from '$lib/components/settings/IdentitySection.svelte';
  import NotificationsSection from '$lib/components/settings/NotificationsSection.svelte';
  import RoutingSection from '$lib/components/settings/RoutingSection.svelte';
  import SecuritySection from '$lib/components/settings/SecuritySection.svelte';
  import ServerSection from '$lib/components/settings/ServerSection.svelte';
  import DatabaseSection from '$lib/components/settings/DatabaseSection.svelte';
  import ConnectionsSection from '$lib/components/settings/ConnectionsSection.svelte';
  import MCPSection from '$lib/components/settings/MCPSection.svelte';
  import MaintenanceSection from '$lib/components/settings/MaintenanceSection.svelte';
  import AISection from '$lib/components/settings/AISection.svelte';
  import AboutSection from '$lib/components/settings/AboutSection.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import {
    ArrowLeft, SlidersHorizontal, RefreshCw, BookOpen, Shield, PencilLine, AtSign, BellRing,
    ListOrdered, Gauge, LockKeyhole, Server, Database, Plug, Activity, Info, KeyRound, Sparkles
  } from '@lucide/svelte';

  type SectionKey =
    | 'appearance' | 'background' | 'reading' | 'privacy' | 'composition' | 'identity'
    | 'notifications' | 'routing' | 'limits' | 'security' | 'server' | 'database'
    | 'connections' | 'mcp' | 'maintenance' | 'ai' | 'about';

  const SECTIONS: { key: SectionKey; icon: any }[] = [
    { key: 'appearance', icon: SlidersHorizontal },
    { key: 'background', icon: RefreshCw },
    { key: 'reading', icon: BookOpen },
    { key: 'privacy', icon: Shield },
    { key: 'composition', icon: PencilLine },
    { key: 'identity', icon: AtSign },
    { key: 'notifications', icon: BellRing },
    { key: 'routing', icon: ListOrdered },
    { key: 'limits', icon: Gauge },
    { key: 'security', icon: LockKeyhole },
    { key: 'server', icon: Server },
    { key: 'database', icon: Database },
    { key: 'connections', icon: Plug },
    { key: 'mcp', icon: KeyRound },
    { key: 'maintenance', icon: Activity },
    { key: 'ai', icon: Sparkles },
    { key: 'about', icon: Info }
  ];

  const NEEDS_SETTINGS: SectionKey[] = ['appearance', 'background', 'reading', 'privacy', 'composition', 'notifications', 'limits', 'security'];

  const mailboxes = $derived(resources.mailboxes || []);
  let response = $state<SettingsResponse | null>(null);
  let loading = $state(true);
  let loadError = $state('');
  let sectionDirty = $state(false);

  let unsavedOpen = $state(false);
  let pendingAction = $state<{ kind: 'section'; value: string } | { kind: 'scope'; value: string } | { kind: 'back' } | null>(null);
  let seq = 0;

  const rawSection = $derived(router.route.path.split('/')[2] || '');
  const pathSection = $derived(router.route.path === '/settings' ? 'appearance' : rawSection);
  const section = $derived<SectionKey>(SECTIONS.some((s) => s.key === pathSection) ? (pathSection as SectionKey) : 'appearance');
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
    if (!SECTIONS.some((s) => s.key === raw)) {
      router.navigate('/settings/appearance', { replace: true });
    }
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
    if (section !== 'connections') untrack(() => { void loadMailboxes(); });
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

  onMount(() => {
    window.addEventListener('beforeunload', onBeforeUnload);
    return resources.subscribe((event) => {
      if (document.hidden) return;
      if ((event.kind === 'settings' || event.kind === 'resume') && !sectionDirty && needsSettings &&
          (!event.mailboxId || event.mailboxId === selectedMailboxId) && event.op !== 'privacy') {
        void loadSettings(selectedMailboxId);
      }
      if (event.kind === 'resume' || event.kind === 'mailboxes' || (event.kind === 'purge' && event.op === 'remove')) {
        if (section !== 'connections') void loadMailboxes();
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
    if (section === 'appearance') {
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

  function openServerFromMaintenance(next: string) {
    if (sectionDirty) {
      pendingAction = { kind: 'section', value: next };
      unsavedOpen = true;
      return;
    }
    goSection(next);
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
              {#if section === 'appearance'}
                <RegistryFields
                  keys={['appearance.language', 'appearance.theme', 'appearance.density', 'appearance.layout', 'appearance.pageSize', 'appearance.dateFormat', 'appearance.relativeDates', 'appearance.timeZone']}
                  {response}
                  mailboxId={selectedMailboxId}
                  {mailboxes}
                  bind:dirty={sectionDirty}
                  onSaved={onSaved}
                />
              {:else if section === 'background'}
                <BackgroundSection {response} mailboxId={selectedMailboxId} {mailboxes} onSaved={onSaved} bind:dirty={sectionDirty} />
              {:else if section === 'reading'}
                <RegistryFields
                  keys={['reading.mode', 'reading.markReadDelaySeconds', 'reading.markReadPolicy', 'reader.showUnsubscribe', 'reader.showCodeCopy', 'reader.showSenderActions', 'reader.oneClickUnsubscribe', 'reader.codeDetection']}
                  {response}
                  mailboxId={selectedMailboxId}
                  {mailboxes}
                  bind:dirty={sectionDirty}
                  onSaved={onSaved}
                />
              {:else if section === 'limits'}
                <RegistryFields
                  keys={['limits.maxConcurrentRequests', 'limits.maxPerHost', 'limits.requestTimeoutSeconds', 'limits.uploadBudgetMB', 'limits.retryBudget', 'limits.historyRetentionDays']}
                  {response}
                  mailboxId={selectedMailboxId}
                  {mailboxes}
                  bind:dirty={sectionDirty}
                  onSaved={onSaved}
                />
              {:else if section === 'privacy'}
                <PrivacySection {response} mailboxId={selectedMailboxId} {mailboxes} onSaved={onSaved} bind:dirty={sectionDirty} />
              {:else if section === 'composition'}
                <CompositionSection {response} mailboxId={selectedMailboxId} {mailboxes} onSaved={onSaved} bind:dirty={sectionDirty} />
              {:else if section === 'notifications'}
                <NotificationsSection {response} mailboxId={selectedMailboxId} onSaved={onSaved} bind:dirty={sectionDirty} />
              {:else if section === 'security'}
                <SecuritySection {response} mailboxId={selectedMailboxId} {mailboxes} onSaved={onSaved} onChanged={onRootChanged} bind:dirty={sectionDirty} />
              {/if}
            {/if}
          {:else if section === 'identity'}
            <IdentitySection {mailboxes} mailboxId={selectedMailboxId} onChanged={onRootChanged} bind:dirty={sectionDirty} />
          {:else if section === 'routing'}
            <RoutingSection {mailboxes} onOpenInbox={() => router.navigate(router.mainHref())} />
          {:else if section === 'server'}
            <ServerSection />
          {:else if section === 'database'}
            <DatabaseSection />
          {:else if section === 'connections'}
            <ConnectionsSection {mailboxes} onChanged={onRootChanged} />
          {:else if section === 'mcp'}
            <MCPSection />
          {:else if section === 'maintenance'}
            <MaintenanceSection {mailboxes} onNavigate={openServerFromMaintenance} />
          {:else if section === 'ai'}
            <AISection bind:dirty={sectionDirty} />
          {:else if section === 'about'}
            <AboutSection />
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
