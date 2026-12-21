<script lang="ts">
  import { onMount } from 'svelte';
  import { Tooltip } from 'bits-ui';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { t } from '$lib/i18n/index.svelte';
  import { api } from '$lib/api';
  import { LoaderCircle } from '@lucide/svelte';
  import ToastHost from '$lib/components/ui/ToastHost.svelte';
  import FreshAuthDialog from '$lib/components/FreshAuthDialog.svelte';
  import SetupPage from '$lib/pages/SetupPage.svelte';
  import LoginPage from '$lib/pages/LoginPage.svelte';
  import RecoveryPage from '$lib/pages/RecoveryPage.svelte';
  import UnavailablePage from '$lib/pages/UnavailablePage.svelte';
  import NotFoundPage from '$lib/pages/NotFoundPage.svelte';
  import MainPage from '$lib/pages/MainPage.svelte';
  import SearchPage from '$lib/pages/SearchPage.svelte';
  import ComposePage from '$lib/pages/ComposePage.svelte';
  import DraftsPage from '$lib/pages/DraftsPage.svelte';
  import SettingsPage from '$lib/pages/SettingsPage.svelte';
  import { startBrowserNotificationWatcher, stopBrowserNotificationWatcher } from '$lib/browser-notifications';
  import StatusDock from '$lib/components/StatusDock.svelte';

  let bootstrapped = $state(false);
  let openLoop = $state(false);
  let openAttempted = false;

  const path = $derived(router.route.path);
  const href = $derived(router.route.href);
  const isOpenPath = $derived(path.startsWith('/open/'));
  const isPublic = $derived(path === '/login' || path === '/recovery' || path === '/unavailable' || path === '/setup' || isOpenPath);
  const isSetupPage = $derived(path === '/setup');
  const isLoginPage = $derived(path === '/login');
  const isRecoveryPage = $derived(path === '/recovery');
  const isUnavailablePage = $derived(path === '/unavailable');
  const isMain = $derived(path === '/');
  const isSearch = $derived(path === '/search');
  const isCompose = $derived(path === '/compose');
  const isDrafts = $derived(path === '/drafts');
  const isSettings = $derived(path === '/settings' || path.startsWith('/settings/'));
  const isNotFound = $derived(!isSetupPage && !isLoginPage && !isRecoveryPage && !isUnavailablePage && !isOpenPath && !isMain && !isSearch && !isCompose && !isDrafts && !isSettings);

  onMount(() => {
    void (async () => {
      await app.init();
      try {
        const st = await api.setup.status();
        app.session.needsSetup = Boolean(st.needsSetup);
        app.session.setupDisabled = Boolean(st.setupDisabled);
      } catch {
        // Session payload remains the fallback.
      }
      bootstrapped = true;
    })();
    return () => {
      stopBrowserNotificationWatcher();
    };
  });

  // Foreground browser notifications follow the authenticated app lifetime,
  // not just the mail list page, so they keep working on settings/compose.
  $effect(() => {
    if (bootstrapped && app.session.loaded && app.session.authenticated) {
      startBrowserNotificationWatcher();
    } else {
      stopBrowserNotificationWatcher();
    }
  });

  // Route guard. All decisions derive from the loaded session, setup status, and current path.
  $effect(() => {
    if (!bootstrapped || !app.session.loaded) return;
    const current = router.route.path;
    const s = app.session;
    if (s.needsSetup) {
      if (current !== '/setup' && current !== '/unavailable') router.navigate('/setup', { replace: true });
      return;
    }
    if (current === '/setup' && s.authenticated) {
      router.navigate('/', { replace: true });
      return;
    }
    if (!s.authenticated && !isPublic) {
      const next = router.route.href;
      router.navigate(`/login?next=${encodeURIComponent(next)}`, { replace: true });
      return;
    }
    if (s.authenticated && current === '/login') {
      router.navigate(router.safeNext('/'), { replace: true });
    }
  });

  // Server-side /open/{token} handler handoff with a loop guard.
  $effect(() => {
    if (!bootstrapped || !isOpenPath) return;
    if (openAttempted) return;
    openAttempted = true;
    const token = path.slice('/open/'.length);
    if (!token) {
      router.navigate('/unavailable', { replace: true });
      return;
    }
    try {
      if (sessionStorage.getItem('mail.openLoop') === token) {
        openLoop = true;
        return;
      }
      sessionStorage.setItem('mail.openLoop', token);
    } catch {
      // Storage unavailable — still attempt the server handoff once.
    }
    window.location.replace(`/open/${encodeURIComponent(token)}`);
  });
</script>

<svelte:head><title>{t('common.appName')}</title></svelte:head>

<Tooltip.Provider delayDuration={250}>
  {#if !bootstrapped || !app.session.loaded}
    <div class="flex h-dvh w-full items-center justify-center bg-background text-foreground" role="status" aria-live="polite">
      <div class="flex flex-col items-center gap-3">
        <LoaderCircle class="size-6 animate-spin text-muted-foreground" aria-hidden="true" />
        <p class="text-xs text-muted-foreground">{t('common.loading')}</p>
      </div>
    </div>
  {:else if openLoop}
    <UnavailablePage />
  {:else if app.session.needsSetup || isSetupPage}
    <SetupPage />
  {:else if isLoginPage}
    <LoginPage />
  {:else if isRecoveryPage}
    <RecoveryPage />
  {:else if isUnavailablePage}
    <UnavailablePage />
  {:else if isOpenPath}
    <div class="flex h-dvh w-full items-center justify-center gap-2 bg-background text-xs text-muted-foreground" role="status">
      <LoaderCircle class="size-4 animate-spin" aria-hidden="true" /> {t('common.loading')}
    </div>
  {:else if !app.session.authenticated}
    <div class="flex h-dvh w-full items-center justify-center gap-2 bg-background text-xs text-muted-foreground" role="status" aria-hidden="true">
      <LoaderCircle class="size-4 animate-spin" /> {t('common.loading')}
    </div>
  {:else}
    <div class="flex h-dvh w-full flex-col overflow-hidden bg-background text-foreground">
      <div class="min-h-0 flex-1 overflow-hidden">
        {#if isMain}
          <MainPage />
        {:else if isSearch}
          <SearchPage />
        {:else if isCompose}
          <ComposePage />
        {:else if isDrafts}
          <DraftsPage />
        {:else if isSettings}
          <SettingsPage />
        {:else if isNotFound}
          <NotFoundPage />
        {/if}
      </div>
      <StatusDock />
    </div>
  {/if}

  <FreshAuthDialog />
  <ToastHost />
</Tooltip.Provider>
