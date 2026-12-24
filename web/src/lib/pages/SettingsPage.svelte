<script lang="ts">
  import { onDestroy, onMount, tick, untrack } from 'svelte';
  import type { SettingsResponse } from '$lib/api';
  import { resources } from '$lib/resources.svelte';
  import { t, localizeError, settingLabel } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { cn } from '$lib/utils';
  import { motionDuration } from '$lib/motion';
  import { slide } from 'svelte/transition';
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
    Sparkles, Activity, Server, LockKeyhole, ChevronRight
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
  let sectionEnter = $state(false);
  let previousSection: SectionKey | null = null;

  const section = $derived.by<SectionKey>(() => {
    if (router.route.path === '/settings') return 'interface';
    const raw = router.route.path.split('/')[2] || '';
    const focus = router.route.query.get('focus') || '';
    if (SECTIONS.some((s) => s.key === raw)) return raw as SectionKey;
    return legacyRoute(raw, focus)?.section ?? 'interface';
  });

  // Fade the section content in after a section change. The first render does
  // not animate so a freshly opened settings page stays still.
  $effect(() => {
    const current = section;
    if (previousSection === null) {
      previousSection = current;
      return;
    }
    if (previousSection === current) return;
    previousSection = current;
    sectionEnter = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const raf = requestAnimationFrame(() => {
      sectionEnter = true;
      timer = setTimeout(() => {
        sectionEnter = false;
        timer = undefined;
      }, 240);
    });
    return () => {
      cancelAnimationFrame(raf);
      if (timer) clearTimeout(timer);
    };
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

  type NavTarget = { id: string; label: string };
  let activeSubId = $state('');
  let lastNavSection: SectionKey | null = null;
  let navScrollRaf = 0;

  const subnav = $derived.by<NavTarget[]>(() => {
    const field = (key: string): NavTarget => ({ id: `setting-${key}`, label: settingLabel(key) });
    const item = (id: string, label: string): NavTarget => ({ id, label });
    switch (section) {
      case 'interface':
        return [
          field('appearance.theme'), field('appearance.language'), field('appearance.density'),
          field('appearance.layout'), field('appearance.pageSize'), field('appearance.dateFormat'),
          field('appearance.relativeDates'), field('appearance.timeZone')
        ];
      case 'reading':
        return [
          field('reading.mode'), field('reading.markReadPolicy'), field('reading.markReadDelaySeconds'),
          field('reader.showSummaryAction'), field('reader.showSenderActions'), field('reader.showUnsubscribe'),
          field('reader.showCodeCopy'), field('reader.codeDetection'), field('reader.oneClickUnsubscribe'),
          item('privacy-remote', t('settings.privacy.remoteCardTitle')),
          field('privacy.remoteDefault'), field('privacy.warnSuspiciousLinks'),
          field('privacy.askBeforeExternalLinks'), field('privacy.receiptPolicy'),
          item('privacy-exceptions', t('settings.privacy.exceptionsManagerTitle'))
        ];
      case 'compose':
        return [
          field('compose.mode'), field('compose.defaultMailboxId'), field('compose.quoteReplies'),
          field('compose.autosaveDelaySeconds'),
          item('compose-signature', t('settings.composition.signatureTitle')),
          item('compose-identity', t('settings.compose.senderTitle'))
        ];
      case 'mailboxes':
        return [
          item('mailboxes-connected', t('settings.connections.mailboxesTitle')),
          item('identity-profile', t('settings.identity.title')),
          item('identity-folders', t('settings.identity.folderMapping')),
          ...(selectedMailbox?.provider === 'imap' ? [item('identity-sent', t('settings.identity.sentTitle'))] : []),
          item('mailboxes-oauth', t('settings.connections.oauthTitle'))
        ];
      case 'notifications':
        return [
          field('notifications.enabled'), field('notifications.unreadOnly'), field('notifications.catchUpHours'),
          item('notifications-destinations', t('settings.notifications.destinationsTitle')),
          item('notifications-fallback', t('settings.notifications.fallbackTitle')),
          item('notifications-browser', t('settings.notifications.browserTitle')),
          item('notifications-routing', t('settings.routing.title'))
        ];
      case 'ai':
        return [
          item('field-baseUrl', t('settings.ai.baseUrl.label')),
          item('field-model', t('settings.ai.model.label')),
          item('field-apiKey', t('settings.ai.apiKey.label')),
          item('field-systemPrompt', t('settings.ai.systemPrompt.label')),
          item('mcp-endpoint', t('settings.mcp.endpointTitle')),
          item('mcp-tokens', t('settings.mcp.tokensTitle'))
        ];
      case 'runtime':
        return [
          item('maintenance-status', t('settings.maintenance.statusTitle')),
          item('maintenance-sync', t('settings.maintenance.syncTitle')),
          item('maintenance-jobs', t('settings.maintenance.failedJobsTitle')),
          item('background-settings', t('settings.background.title')),
          item('background-affected', t('settings.affectedMailboxes')),
          item('cache-stats', t('settings.cache.statsTitle')),
          item('header-index', t('settings.headerIndex.title')),
          item('archive-history', t('settings.archive.title')),
          item('runtime-limits', t('settings.runtime.limitsTitle'))
        ];
      case 'system':
        return [
          item('system-public-url', t('settings.server.publicUrlTitle')),
          item('system-listener', t('settings.server.listenerTitle')),
          item('system-allowlist', t('settings.server.allowlistTitle')),
          item('system-data-dir', t('settings.server.dataDirTitle')),
          item('system-database', t('settings.database.title')),
          item('system-about', t('settings.about.title'))
        ];
      case 'security':
        return [
          item('security-auth-methods', t('settings.security.authMethodsTitle')),
          item('security-password', t('settings.security.passwordTitle')),
          item('security-sessions', t('settings.security.sessionsTitle')),
          item('security-session-policy', t('settings.security.sessionLifetimeTitle')),
          item('security-master-key', t('settings.security.masterKeyTitle')),
          item('security-recovery', t('settings.security.recoveryTitle')),
          item('security-export-import', t('settings.exportImport')),
          item('security-setup-disabled', t('settings.security.setupDisabled'))
        ];
    }
    return [];
  });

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

  function resolveFocusTarget(focus: string): string {
    if (!focus) return '';
    const legacy = FOCUS_TARGETS[focus];
    if (legacy) return legacy;
    return subnav.some((item) => item.id === focus) ? focus : '';
  }

  $effect(() => {
    const focus = router.route.query.get('focus') || '';
    const targetId = resolveFocusTarget(focus);
    if (!targetId) {
      focusedKey = '';
      return;
    }
    if (subnav.some((item) => item.id === targetId)) activeSubId = targetId;
    const current = section;
    const ready = !needsSettings || (!loading && Boolean(response));
    const key = `${current}:${selectedMailboxId}:${focus}`;
    if (!ready || focusedKey === key) return;
    focusedKey = key;
    untrack(() => scrollToFocus(targetId));
  });

  $effect(() => {
    const current = section;
    untrack(() => {
      if (lastNavSection === current) return;
      const changed = lastNavSection !== null;
      lastNavSection = current;
      activeSubId = '';
      void tick().then(() => {
        if (!activeSubId) activeSubId = subnav[0]?.id || '';
        if (changed && !router.route.query.get('focus')) {
          document.querySelector<HTMLElement>('.settings-main')?.scrollTo({ top: 0 });
        }
      });
    });
  });

  // Merged pages mount several sections whose content loads asynchronously and
  // changes height. Wait until the target's offset stabilizes, then scroll the
  // settings pane so deep links land on the requested card.
  function scrollToFocus(id: string, behavior: ScrollBehavior = 'auto') {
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
        container.scrollTo({ top: Math.max(0, top - 8), behavior });
        return;
      }
      requestAnimationFrame(step);
    };
    requestAnimationFrame(step);
  }

  function jumpTo(id: string) {
    activeSubId = id;
    const focus = router.route.query.get('focus') || '';
    if (focus !== id) {
      const q = new URLSearchParams(router.route.query);
      q.set('focus', id);
      const qs = q.toString();
      focusedKey = `${section}:${selectedMailboxId}:${id}`;
      router.navigate(`/settings/${section}${qs ? `?${qs}` : ''}`, { replace: true });
    }
    scrollToFocus(id, 'smooth');
  }

  function onMainScroll() {
    if (navScrollRaf) return;
    navScrollRaf = requestAnimationFrame(() => {
      navScrollRaf = 0;
      const container = document.querySelector<HTMLElement>('.settings-main');
      if (!container) return;
      const items = subnav
        .map((item) => ({ id: item.id, el: document.getElementById(item.id) }))
        .filter((item): item is { id: string; el: HTMLElement } => Boolean(item.el));
      if (!items.length) return;
      if (container.scrollTop + container.clientHeight >= container.scrollHeight - 4) {
        activeSubId = items[items.length - 1].id;
        return;
      }
      const threshold = container.getBoundingClientRect().top + 96;
      let current = items[0].id;
      for (const item of items) {
        if (item.el.getBoundingClientRect().top <= threshold) current = item.id;
        else break;
      }
      activeSubId = current;
    });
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
    if (navScrollRaf) cancelAnimationFrame(navScrollRaf);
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
          <div class="settings-nav-group">
            <button
              type="button"
              class={cn('settings-nav-top', section === s.key && 'active')}
              aria-current={section === s.key ? 'page' : undefined}
              aria-expanded={section === s.key}
              onclick={() => navigateSection(s.key)}
            >
              <Icon class="size-4 shrink-0" aria-hidden="true" />
              <span class="settings-nav-label">{t(`settings.section.${s.key}`)}</span>
              <ChevronRight class={cn('settings-nav-caret', section === s.key && 'active')} aria-hidden="true" />
            </button>
            {#if section === s.key}
              <div
                class="settings-nav-sub"
                role="group"
                aria-label={t(`settings.section.${s.key}`)}
                transition:slide={{ duration: motionDuration(160) }}
              >
                {#each subnav as item (item.id)}
                  <button
                    type="button"
                    class={cn(activeSubId === item.id && 'active')}
                    aria-current={activeSubId === item.id ? 'location' : undefined}
                    onclick={() => jumpTo(item.id)}
                  >
                    <span class="settings-nav-label">{item.label}</span>
                  </button>
                {/each}
              </div>
            {/if}
          </div>
        {/each}
      </div>
    </aside>

    <main class="settings-main scroll-area" onscroll={onMainScroll}>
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

        <div class="settings-section-body" class:section-enter={sectionEnter}>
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
                  keys={['appearance.theme', 'appearance.language', 'appearance.density', 'appearance.layout', 'appearance.pageSize', 'appearance.dateFormat', 'appearance.relativeDates', 'appearance.timeZone']}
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
