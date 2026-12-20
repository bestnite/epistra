<script lang="ts">
  import { api, ApiError } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Link from '$lib/components/ui/Link.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import FormField from '$lib/components/FormField.svelte';
  import { Mail, Lock, LoaderCircle, CircleAlert, Info, Sun, Moon, KeyRound } from '@lucide/svelte';

  let password = $state('');
  let busy = $state(false);
  let error = $state('');
  let fieldError = $state('');

  const nextPath = $derived(router.safeNext('/'));

  async function submit() {
    if (busy) return;
    error = '';
    fieldError = '';
    if (!password) {
      fieldError = t('auth.loginError');
      return;
    }
    busy = true;
    try {
      const res = await api.auth.login(password);
      password = '';
      app.applySessionInfo(res);
      app.session.authenticated = true;
      app.session.needsSetup = false;
      app.session.expiredNotice = false;
      if (!res.csrfToken) {
        const fresh = await api.auth.session();
        app.applySessionInfo(fresh);
      }
      router.navigate(nextPath, { replace: true });
    } catch (err) {
      if (err instanceof ApiError) {
        if (err.status === 429) error = t('auth.loginRateLimited');
        else if (err.status === 401) error = t('auth.loginError');
        else error = localizeApiErrorWithCode(err);
        fieldError = err.fieldError('password') || '';
      } else {
        error = localizeError(err);
      }
    } finally {
      busy = false;
    }
  }
</script>

<svelte:head><title>{t('auth.loginTitle')} · {t('common.appName')}</title></svelte:head>

<div class="relative flex h-dvh flex-col overflow-auto bg-muted/40">
  <div class="absolute right-3 top-3">
    <IconButton label={t('app.themeToggle')} onclick={() => app.toggleTheme()} variant="outline">
      {#if app.themePref === 'dark'}
        <Sun class="size-4" aria-hidden="true" />
      {:else}
        <Moon class="size-4" aria-hidden="true" />
      {/if}
    </IconButton>
  </div>
  <div class="flex flex-1 items-center justify-center px-4 py-10">
    <div class="w-full max-w-[25rem]">
      <div class="mb-5 flex flex-col items-center text-center">
        <div class="mb-3 flex size-11 items-center justify-center rounded-xl bg-primary text-primary-foreground shadow-sm">
          <Mail class="size-5" aria-hidden="true" />
        </div>
        <h1 class="text-xl font-semibold tracking-tight">{t('auth.loginTitle')}</h1>
        <p class="mt-1 max-w-sm text-[13px] leading-relaxed text-muted-foreground">{t('auth.loginSubtitle')}</p>
      </div>
      <div class="panel flex flex-col gap-4 p-5 shadow-sm">
        {#if app.session.expiredNotice}
          <div class="banner banner-warning" role="status">
            <CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
            <div><p class="font-semibold">{t('auth.sessionExpiredTitle')}</p><p>{t('auth.sessionExpiredBody')}</p></div>
          </div>
        {/if}
        {#if error}
          <div class="banner banner-destructive" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{error}</span></div>
        {/if}
        <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); submit(); }}>
          <FormField label={t('auth.password')} id="login-password" error={fieldError} required>
            <Input id="login-password" type="password" bind:value={password} autocomplete="current-password" autofocus invalid={Boolean(error || fieldError)} placeholder="••••••••••••" />
          </FormField>
          <Button variant="primary" type="submit" loading={busy} className="w-full">
            {#if !busy}<Lock class="size-4" aria-hidden="true" />{/if}
            {busy ? t('auth.signingIn') : t('auth.signIn')}
          </Button>
        </form>
        {#if app.session.needsSetup}
          <div class="banner">
            <Info class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
            <div class="flex flex-1 flex-wrap items-center justify-between gap-2">
              <span>{t('auth.setupNeeded')}</span>
              <Link href="/setup" className="font-medium underline underline-offset-2">{t('auth.goSetup')}</Link>
            </div>
          </div>
        {:else}
          <div class="flex items-center justify-between gap-2 border-t border-border pt-3 text-xs">
            <Link href="/recovery" className="inline-flex items-center gap-1.5 text-muted-foreground hover:text-foreground">
              <KeyRound class="size-3.5" aria-hidden="true" /> {t('auth.recoveryLink')}
            </Link>
            {#if nextPath !== '/'}
              <Badge variant="outline" title={nextPath}>{t('auth.signIn')} →</Badge>
            {/if}
          </div>
        {/if}
      </div>
      <p class="mt-4 text-center text-[11px] text-muted-foreground">{t('common.appName')} · {t('app.singleOwnerTagline')}</p>
    </div>
  </div>
</div>
