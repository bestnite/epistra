<script lang="ts">
  import { onDestroy, onMount } from 'svelte';
  import { api, type MailboxView, type SettingsResponse } from '$lib/api';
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
  import MaintenanceSection from '$lib/components/settings/MaintenanceSection.svelte';
  import {
    ArrowLeft, SlidersHorizontal, RefreshCw, BookOpen, Shield, PencilLine, AtSign, BellRing,
    ListOrdered, Gauge, LockKeyhole, Server, Database, Plug, Activity, CircleAlert, Globe,
    Mail, Info, TriangleAlert
  } from '@lucide/svelte';

  type SectionKey =
    | 'appearance' | 'background' | 'reading' | 'privacy' | 'composition' | 'identity'
    | 'notifications' | 'routing' | 'limits' | 'security' | 'server' | 'database'
    | 'connections' | 'maintenance';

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
    { key: 'maintenance', icon: Activity }
  ];

  const NEEDS_SETTINGS: SectionKey[] = ['appearance', 'background', 'reading', 'privacy', 'composition', 'notifications', 'security'];

  let mailboxes = $state<MailboxView[]>([]);
  let mailboxesLoaded = $state(false);
  let response = $state<SettingsResponse | null>(null);
  let loading = $state(true);
  let loadError = $state('');
  let sectionDirty = $state(false);

  let unsavedOpen = $state(false);
  let pendingAction = $state<{ kind: 'section'; value: string } | { kind: 'scope'; value: string } | { kind: 'back' } | null>(null);
  let lastMailboxKey = '<unset>';
  let seq = 0;

  const rawSection = $derived(router.route.path.split('/')[2] || '');
  const pathSection = $derived(router.route.path === '/settings' ? 'appearance' : rawSection);
  const section = $derived<SectionKey>(SECTIONS.some((s) => s.key === pathSection) ? (pathSection as SectionKey) : 'appearance');
  const selectedMailboxId = $derived.by(() => {
    const q = router.route.query.get('mailboxId') || '';
    return mailboxes.some((m) => m.id === q) ? q : '';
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
    const key = selectedMailboxId || 'global';
    if (key === lastMailboxKey) return;
    lastMailboxKey = key;
    sectionDirty = false;
    lastMailboxKey = key;
    void loadSettings();
  });

  onMount(() => {
    void loadMailboxes();
    window.addEventListener('beforeunload', onBeforeUnload);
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

  async function loadMailboxes() {
    try {
      mailboxes = (await api.mailboxes.list()).sort((a, b) => (a.sortOrder || 0) - (b.sortOrder || 0));
    } catch {
      mailboxes = [];
    } finally {
      mailboxesLoaded = true;
      const q = router.route.query.get('mailboxId') || '';
      if (q && !mailboxes.some((m) => m.id === q) && mailboxesLoaded) {
        router.replaceQuery({}, `/settings/${section}`);
      }
    }
  }

  async function loadSettings() {
    const token = ++seq;
    loading = true;
    loadError = '';
    try {
      const resp = await api.settings.get(selectedMailboxId || undefined);
      if (token !== seq) return;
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

  function onSaved(resp: SettingsResponse) {
    response = resp;
    if (section === 'appearance') {
      const language = String(valueOf(resp, 'appearance.language') ?? 'zh-CN');
      const theme = String(valueOf(resp, 'appearance.theme') ?? 'system');
      const density = String(valueOf(resp, 'appearance.density') ?? 'comfortable');
      app.applyAppearance({ language, theme, density });
    }
  }

  async function onRootChanged() {
    await Promise.allSettled([loadMailboxes(), loadSettings()]);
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
    router.navigate('/');
  }

  function discardAndContinue() {
    unsavedOpen = false;
    const action = pendingAction;
    pendingAction = null;
    sectionDirty = false;
    if (!action) return;
    if (action.kind === 'section') goSection(action.value);
    else if (action.kind === 'scope') applyScope(action.value);
    else router.navigate('/');
  }

  function stayEditing() {
    unsavedOpen = false;
    pendingAction = null;
  }

  function onSidebarChanged() {
    void loadMailboxes();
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

<div class="flex h-dvh w-full flex-col overflow-hidden bg-background text-foreground">
  <header class="shrink-0 border-b border-border bg-background">
    <div class="flex flex-wrap items-center gap-2 px-2.5 py-2 md:px-4">
      <IconButton label={t('settings.backToMail')} onclick={requestBack}>
        <ArrowLeft class="size-4" aria-hidden="true" />
      </IconButton>
      <div class="min-w-0 flex-1">
        <h1 class="truncate text-[15px] font-semibold leading-tight tracking-tight">{t('settings.title')}</h1>
        <p class="truncate text-[11px] text-muted-foreground">
          {selectedMailbox ? t('settings.mailboxScope', { mailbox: `${selectedMailbox.name} · ${selectedMailbox.email}` }) : t('settings.subtitle')}
        </p>
      </div>
      <div class="flex flex-wrap items-center gap-1.5">
        <span class="hidden text-[11px] text-muted-foreground sm:inline">{t('settings.scopeSelector')}</span>
        <div class="w-[12rem] max-w-[52vw] sm:w-[15rem]">
          <Select value={selectedMailboxId} options={scopeOptions} ariaLabel={t('settings.scopeSelector')} onValueChange={requestScope} />
        </div>
        <Button variant="ghost" size="sm" loading={loading} onclick={loadSettings} aria-label={t('common.refresh')}><RefreshCw class="size-3.5" aria-hidden="true" /></Button>
      </div>
    </div>
  </header>

  <div class="flex min-h-0 flex-1">
    <!-- Desktop nav -->
    <nav class="hidden w-56 shrink-0 flex-col overflow-y-auto border-r border-border bg-sidebar/40 p-2 md:flex" aria-label={t('settings.navLabel')}>
      {#each SECTIONS as s (s.key)}
        {@const Icon = s.icon}
        <button
          type="button"
          class={cn(
            'flex items-start gap-2 rounded-md px-2.5 py-2 text-left transition-colors hover:bg-accent',
            section === s.key ? 'bg-accent text-accent-foreground' : 'text-muted-foreground hover:text-foreground'
          )}
          aria-current={section === s.key ? 'page' : undefined}
          onclick={() => navigateSection(s.key)}
        >
          <Icon class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
          <span class="min-w-0">
            <span class={cn('block truncate text-xs font-medium', section === s.key && 'text-foreground')}>{t(`settings.section.${s.key}`)}</span>
            <span class="mt-0.5 block text-[10.5px] leading-snug text-muted-foreground">{t(`settings.section.${s.key}.desc`)}</span>
          </span>
        </button>
      {/each}
      <div class="mt-auto px-2 pt-3">
        <p class="rounded-md border border-border bg-background/60 p-2 text-[10.5px] leading-relaxed text-muted-foreground">
          <Globe class="mb-1 inline size-3" aria-hidden="true" /> {t('settings.scopeInheritHint')}
        </p>
      </div>
    </nav>

    <div class="flex min-h-0 min-w-0 flex-1 flex-col">
      <!-- Mobile section nav -->
      <div class="flex shrink-0 gap-1 overflow-x-auto border-b border-border p-2 md:hidden" aria-label={t('settings.navLabel')} role="tablist">
        {#each SECTIONS as s (s.key)}
          {@const Icon = s.icon}
          <button
            type="button"
            role="tab"
            aria-selected={section === s.key}
            class={cn('inline-flex shrink-0 items-center gap-1.5 rounded-md border px-2.5 py-1.5 text-xs font-medium', section === s.key ? 'border-primary/40 bg-accent text-accent-foreground' : 'border-border text-muted-foreground')}
            onclick={() => navigateSection(s.key)}
          >
            <Icon class="size-3.5" aria-hidden="true" /> {t(`settings.section.${s.key}`)}
          </button>
        {/each}
      </div>

      <main class="scroll-area min-h-0 flex-1 overflow-y-auto">
        <div class="mx-auto w-full max-w-4xl px-3 py-3 md:px-5 md:py-5">
          <div class="mb-3 flex flex-wrap items-start justify-between gap-2">
            <div>
              <h2 class="text-base font-semibold tracking-tight">{t(`settings.section.${section}`)}</h2>
              <p class="mt-0.5 text-xs text-muted-foreground">{t(`settings.section.${section}.desc`)}</p>
            </div>
            {#if selectedMailbox}
              <span class="badge badge-primary">{t('settings.mailboxScope', { mailbox: selectedMailbox.name })}</span>
            {:else}
              <span class="badge badge-outline">{t('settings.globalScope')}</span>
            {/if}
          </div>

          {#if sectionDirty}
            <div class="banner banner-warning mb-3" role="status">
              <TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
              <span class="flex-1 text-xs">{t('settings.unsavedNotice', { count: 0 })}</span>
              <Button variant="outline" size="sm" onclick={loadSettings}>{t('settings.discardChanges')}</Button>
            </div>
          {/if}

          {#if needsSettings}
            {#if loadError}
              <div class="banner banner-destructive" role="alert">
                <CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
                <span class="flex-1">{loadError}</span>
                <Button variant="outline" size="sm" onclick={loadSettings}>{t('common.retry')}</Button>
              </div>
            {:else if loading && !response}
              <div class="flex flex-col gap-3">
                <Skeleton className="h-20 w-full" /><Skeleton className="h-20 w-full" /><Skeleton className="h-20 w-full" />
              </div>
            {:else if response}
              {#if section === 'appearance'}
                <div class="banner mb-3">
                  <Info class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
                  <span class="text-xs">{t('settings.listHint')} · {t('settings.mailboxOverridesHint')}</span>
                </div>
                <RegistryFields
                  keys={['appearance.language', 'appearance.theme', 'appearance.density', 'appearance.layout', 'appearance.pageSize', 'appearance.dateFormat', 'appearance.timeZone']}
                  {response}
                  mailboxId={selectedMailboxId}
                  {mailboxes}
                  bind:dirty={sectionDirty}
                  onSaved={onSaved}
                />
              {:else if section === 'background'}
                <BackgroundSection {response} mailboxId={selectedMailboxId} {mailboxes} onSaved={onSaved} bind:dirty={sectionDirty} />
              {:else if section === 'reading'}
                <div class="mb-3 flex flex-col gap-2">
                  <div class="banner"><Info class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span class="text-xs">{t('settings.reading.modeHint')} {t('settings.reading.readerShortcutsHint')}</span></div>
                  <div class="banner"><BookOpen class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span class="text-xs"><strong>{t('settings.reading.readerShortcutsTitle')}</strong> · {t('settings.reader.oneClickUnsubscribe.description')}</span></div>
                </div>
                <RegistryFields
                  keys={['reading.mode', 'reading.markReadDelaySeconds', 'reading.markReadPolicy', 'reader.showUnsubscribe', 'reader.showCodeCopy', 'reader.showSenderActions', 'reader.oneClickUnsubscribe', 'reader.codeDetection']}
                  {response}
                  mailboxId={selectedMailboxId}
                  {mailboxes}
                  bind:dirty={sectionDirty}
                  onSaved={onSaved}
                />
              {:else if section === 'limits'}
                <div class="banner mb-3"><Gauge class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span class="text-xs">{t('settings.limits.intro')}</span></div>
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
            <RoutingSection {mailboxes} onOpenInbox={() => router.navigate('/')} />
          {:else if section === 'server'}
            <ServerSection />
          {:else if section === 'database'}
            <DatabaseSection />
          {:else if section === 'connections'}
            <ConnectionsSection {mailboxes} onChanged={onRootChanged} />
          {:else if section === 'maintenance'}
            <MaintenanceSection {mailboxes} onNavigate={openServerFromMaintenance} />
          {/if}
        </div>
      </main>
    </div>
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
