<script lang="ts">
  import { api, ApiError } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { browserSupportsWebAuthn, startAuthentication } from '@simplewebauthn/browser';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Link from '$lib/components/ui/Link.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import Separator from '$lib/components/ui/Separator.svelte';
  import FormField from '$lib/components/FormField.svelte';
  import { Mail, Lock, LoaderCircle, CircleAlert, Sun, Moon, KeyRound } from '@lucide/svelte';

  let password = $state('');
  let totpCode = $state('');
  let busy = $state(false);
  let passkeyBusy = $state(false);
  let error = $state('');
  let fieldError = $state('');
  let totpFieldError = $state('');
  let totpRequired = $state(false);

  const nextPath = $derived(router.safeNext('/'));
  const authMethods = $derived(app.session.authMethods);
  const totpFromSession = $derived(Boolean(authMethods?.totpEnabled));
  const showTotp = $derived(!app.session.needsSetup && (totpFromSession || totpRequired));
  const passkeyAvailable = $derived.by(() => {
    if (app.session.needsSetup) return false;
    if ((authMethods?.passkeyCount ?? 0) <= 0) return false;
    try {
      return browserSupportsWebAuthn();
    } catch {
      return false;
    }
  });

  function focusTotp() {
    setTimeout(() => (document.getElementById('login-totp') as HTMLInputElement | null)?.focus(), 40);
  }

  function isPasskeyCancelled(err: unknown): boolean {
    if (!err || typeof err !== 'object') return false;
    const name = (err as { name?: string }).name || '';
    const code = (err as { code?: string }).code || '';
    return name === 'AbortError' || name === 'NotAllowedError' || code === 'ERROR_CEREMONY_ABORTED';
  }

  function acceptSession(res: Awaited<ReturnType<typeof api.auth.login>>): void {
    app.applySessionInfo(res);
    app.session.authenticated = true;
    app.session.needsSetup = false;
    app.session.expiredNotice = false;
  }

  async function submit() {
    if (busy || passkeyBusy) return;
    error = '';
    fieldError = '';
    totpFieldError = '';
    if (!password) {
      fieldError = t('auth.loginError');
      return;
    }
    const code = totpCode.trim();
    if (showTotp && !code) {
      totpFieldError = t('auth.totpCodeRequired');
      focusTotp();
      return;
    }
    busy = true;
    try {
      const res = await api.auth.login(password, showTotp ? code : undefined);
      password = '';
      totpCode = '';
      totpRequired = false;
      acceptSession(res);
      if (!res.csrfToken) {
        const fresh = await api.auth.session();
        app.applySessionInfo(fresh);
      }
      router.navigate(nextPath, { replace: true });
    } catch (err) {
      if (err instanceof ApiError) {
        const title = (err.title || '').toLowerCase();
        if (err.status === 429) error = t('auth.loginRateLimited');
        else if (err.status === 401 && title === 'totp_required') {
          totpRequired = true;
          focusTotp();
        } else if (err.status === 401 && title === 'totp_invalid') {
          error = t('auth.totpInvalid');
          totpFieldError = err.fieldError('totpCode') || '';
          totpCode = '';
          focusTotp();
        } else if (err.status === 401) {
          error = t('auth.loginError');
        }
        else error = localizeApiErrorWithCode(err);
        fieldError = err.fieldError('password') || '';
      } else {
        error = localizeError(err);
      }
    } finally {
      busy = false;
    }
  }

  async function passkeyLogin() {
    if (busy || passkeyBusy) return;
    error = '';
    fieldError = '';
    totpFieldError = '';
    passkeyBusy = true;
    try {
      const begin = await api.auth.passkeyLoginBegin();
      let credential;
      try {
        credential = await startAuthentication({ optionsJSON: begin.options });
      } catch (err) {
        error = isPasskeyCancelled(err) ? t('auth.passkeyCancelled') : t('auth.passkeyFailed');
        return;
      }
      const res = await api.auth.passkeyLoginFinish(begin.challengeId, credential);
      password = '';
      totpCode = '';
      totpRequired = false;
      acceptSession(res);
      if (!res.csrfToken) {
        const fresh = await api.auth.session();
        app.applySessionInfo(fresh);
      }
      router.navigate(nextPath, { replace: true });
    } catch (err) {
      if (err instanceof ApiError) {
        const title = (err.title || '').toLowerCase();
        if (err.status === 429) error = t('auth.loginRateLimited');
        else if (err.status === 409 && title === 'passkey_unavailable') error = t('auth.passkeyUnavailable');
        else if (err.status === 401) error = t('auth.passkeyFailed');
        else error = localizeApiErrorWithCode(err);
      } else {
        error = localizeError(err);
      }
    } finally {
      passkeyBusy = false;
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
        <p class="mt-1 max-w-sm text-sm leading-relaxed text-muted-foreground">{t('auth.loginSubtitle')}</p>
      </div>
      <div class="panel flex flex-col gap-4 p-5 shadow-sm">
        {#if app.session.expiredNotice}
          <Banner variant="warning">
            {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
            <div><p class="font-semibold">{t('auth.sessionExpiredTitle')}</p><p>{t('auth.sessionExpiredBody')}</p></div>
          </Banner>
        {/if}
        {#if error}
          <Banner variant="destructive">{error}</Banner>
        {:else if showTotp && totpRequired && !totpFromSession}
          <Banner>{t('auth.totpPrompt')}</Banner>
        {/if}
        <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); submit(); }}>
          <FormField label={t('auth.password')} id="login-password" error={fieldError} required>
            <Input id="login-password" type="password" bind:value={password} autocomplete="current-password" autofocus disabled={busy || passkeyBusy} invalid={Boolean(fieldError)} placeholder="••••••••••••" />
          </FormField>
          {#if showTotp}
            <FormField label={t('auth.totpLabel')} id="login-totp" error={totpFieldError} hint={t('auth.totpHint')} required>
              <Input
                id="login-totp"
                type="text"
                inputmode="numeric"
                autocomplete="one-time-code"
                maxlength="6"
                bind:value={totpCode}
                disabled={busy || passkeyBusy}
                invalid={Boolean(totpFieldError)}
                placeholder="000000"
                oninput={(e) => { totpCode = e.currentTarget.value.replace(/\D/g, '').slice(0, 6); }}
              />
            </FormField>
          {/if}
          <Button variant="primary" type="submit" loading={busy} disabled={passkeyBusy} className="w-full">
            {#if !busy}<Lock class="size-4" aria-hidden="true" />{/if}
            {busy ? t('auth.signingIn') : t('auth.signIn')}
          </Button>
        </form>
        {#if passkeyAvailable}
          <div class="flex items-center gap-2 text-xs text-muted-foreground">
            <Separator className="flex-1" />
            <span>{t('auth.or')}</span>
            <Separator className="flex-1" />
          </div>
          <Button variant="outline" type="button" loading={passkeyBusy} disabled={busy} className="w-full" onclick={passkeyLogin}>
            {#if !passkeyBusy}<KeyRound class="size-4" aria-hidden="true" />{/if}
            {passkeyBusy ? t('auth.passkeySigningIn') : t('auth.passkeySignIn')}
          </Button>
        {/if}
        {#if app.session.needsSetup}
          <Banner>
            <div class="flex flex-1 flex-wrap items-center justify-between gap-2">
              <span>{t('auth.setupNeeded')}</span>
              <Link href="/setup" className="font-medium underline underline-offset-2">{t('auth.goSetup')}</Link>
            </div>
          </Banner>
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
      <p class="mt-4 text-center text-xs text-muted-foreground">{t('common.appName')} · {t('app.singleOwnerTagline')}</p>
    </div>
  </div>
</div>
