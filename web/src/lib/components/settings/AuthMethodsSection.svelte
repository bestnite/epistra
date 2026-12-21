<script lang="ts">
  import { onMount } from 'svelte';
  import { ApiError, api, type MFAStatus, type PasskeyInfo } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { copyText, formatDate as fmtDate } from '$lib/utils';
  import { browserSupportsWebAuthn, startRegistration } from '@simplewebauthn/browser';
  import { renderSVG } from 'uqr';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import {
    KeyRound, ShieldCheck, Smartphone, Plus, Trash2, Copy, CheckCircle2, CircleAlert, RefreshCw
  } from '@lucide/svelte';

  let status = $state<MFAStatus | null>(null);
  let loading = $state(true);
  let loadError = $state('');

  // TOTP setup
  let setupOpen = $state(false);
  let setupBusy = $state(false);
  let setupError = $state('');
  let setupSecret = $state('');
  let setupUri = $state('');
  let setupCode = $state('');
  let setupFieldError = $state('');
  let secretCopied = $state(false);
  let uriCopied = $state(false);
  let enableBusy = $state(false);

  // TOTP disable
  let disableOpen = $state(false);
  let disableBusy = $state(false);

  // Passkeys
  let registerBusy = $state(false);
  let deleteOpen = $state(false);
  let deleteTarget = $state<PasskeyInfo | null>(null);
  let deleting = $state(false);

  const passkeysSupported = (() => {
    try {
      return browserSupportsWebAuthn();
    } catch {
      return false;
    }
  })();

  function totpQrSrc(uri: string): string {
    if (!uri) return '';
    try {
      const svg = renderSVG(uri, {
        ecc: 'M',
        border: 4,
        pixelSize: 8,
        whiteColor: '#ffffff',
        blackColor: '#000000'
      });
      return `data:image/svg+xml;charset=utf-8,${encodeURIComponent(svg)}`;
    } catch {
      return '';
    }
  }

  const setupQrSrc = $derived(totpQrSrc(setupUri));

  onMount(() => {
    void loadStatus();
  });

  async function loadStatus() {
    loading = true;
    loadError = '';
    try {
      const res = await api.auth.mfa();
      status = { totpEnabled: Boolean(res.totpEnabled), passkeys: res.passkeys || [] };
      app.session.authMethods = { totpEnabled: status.totpEnabled, passkeyCount: status.passkeys.length };
    } catch (err) {
      loadError = t('settings.security.authMethodsLoadFailed', { reason: localizeError(err) });
    } finally {
      loading = false;
    }
  }

  function resetTotpSetup() {
    setupOpen = false;
    setupError = '';
    setupSecret = '';
    setupUri = '';
    setupCode = '';
    setupFieldError = '';
    secretCopied = false;
    uriCopied = false;
  }

  async function startTotpSetup() {
    if (setupBusy) return;
    setupBusy = true;
    setupError = '';
    try {
      const res = await api.auth.totpSetup();
      setupSecret = res.secret || '';
      setupUri = res.otpauthUri || '';
      setupCode = '';
      setupFieldError = '';
      secretCopied = false;
      uriCopied = false;
      setupOpen = true;
    } catch (err) {
      app.toast({
        title: t('settings.security.totpSetupFailed', {
          reason: err instanceof ApiError ? localizeApiErrorWithCode(err) : localizeError(err)
        }),
        variant: 'destructive'
      });
    } finally {
      setupBusy = false;
    }
  }

  async function enableTotp() {
    if (enableBusy) return;
    setupError = '';
    setupFieldError = '';
    const code = setupCode.trim();
    if (!/^\d{6}$/.test(code)) {
      setupFieldError = t('settings.security.totpCodeRequired');
      return;
    }
    enableBusy = true;
    try {
      await api.auth.totpEnable(setupSecret, code);
      resetTotpSetup();
      app.toast({ title: t('settings.security.totpEnabledToast'), variant: 'success' });
      await loadStatus();
    } catch (err) {
      if (err instanceof ApiError && (err.status === 401 || err.status === 422)) {
        setupFieldError = err.fieldError('code') || err.fieldError('totpCode') || t('settings.security.totpInvalidCode');
      }
      setupError = t('settings.security.totpEnableFailed', {
        reason: err instanceof ApiError ? localizeApiErrorWithCode(err) : localizeError(err)
      });
    } finally {
      enableBusy = false;
    }
  }

  async function disableTotp() {
    if (disableBusy) return;
    disableBusy = true;
    try {
      await api.auth.totpDisable();
      disableOpen = false;
      app.toast({ title: t('settings.security.totpDisabledToast'), variant: 'success' });
      await loadStatus();
    } catch (err) {
      disableOpen = false;
      app.toast({
        title: t('settings.security.totpDisableFailed', { reason: localizeError(err) }),
        variant: 'destructive'
      });
    } finally {
      disableBusy = false;
    }
  }

  function isPasskeyCancelled(err: unknown): boolean {
    if (!err || typeof err !== 'object') return false;
    const name = (err as { name?: string }).name || '';
    const code = (err as { code?: string }).code || '';
    return name === 'AbortError' || name === 'NotAllowedError' || code === 'ERROR_CEREMONY_ABORTED';
  }

  async function addPasskey() {
    if (registerBusy) return;
    if (!passkeysSupported) {
      app.toast({ title: t('settings.security.passkeyUnsupported'), variant: 'destructive' });
      return;
    }
    registerBusy = true;
    try {
      const begin = await api.auth.passkeyRegisterBegin();
      let credential;
      try {
        credential = await startRegistration({ optionsJSON: begin.options });
      } catch (err) {
        if (isPasskeyCancelled(err)) {
          app.toast({ title: t('settings.security.passkeyCancelled'), variant: 'warning' });
        } else {
          app.toast({
            title: t('settings.security.passkeyAddFailed', { reason: t('settings.security.passkeyFailed') }),
            variant: 'destructive'
          });
        }
        return;
      }
      await api.auth.passkeyRegisterFinish(begin.challengeId, credential);
      app.toast({ title: t('settings.security.passkeyAddedToast'), variant: 'success' });
      await loadStatus();
    } catch (err) {
      app.toast({
        title: t('settings.security.passkeyAddFailed', { reason: localizeError(err) }),
        variant: 'destructive'
      });
    } finally {
      registerBusy = false;
    }
  }

  async function removePasskey() {
    const target = deleteTarget;
    if (!target || deleting) return;
    deleting = true;
    try {
      await api.auth.deletePasskey(target.id);
      deleteOpen = false;
      deleteTarget = null;
      app.toast({ title: t('settings.security.passkeyDeletedToast'), variant: 'success' });
      await loadStatus();
    } catch (err) {
      deleteOpen = false;
      deleteTarget = null;
      app.toast({
        title: t('settings.security.passkeyDeleteFailed', { reason: localizeError(err) }),
        variant: 'destructive'
      });
    } finally {
      deleting = false;
    }
  }

  async function copyValue(text: string, kind: 'secret' | 'uri') {
    if (!text) return;
    const ok = await copyText(text);
    if (!ok) {
      app.toast({ title: t('common.copyFailed'), variant: 'destructive' });
      return;
    }
    if (kind === 'secret') secretCopied = true;
    else uriCopied = true;
    app.toast({ title: t('common.copied'), variant: 'success', duration: 1600 });
  }

  function fmt(iso?: string): string {
    if (!iso) return '—';
    try { return fmtDate(iso, 'yyyy-MM-dd HH:mm', ''); } catch { return iso; }
  }
</script>

<section class="panel">
  <div class="flex flex-wrap items-start justify-between gap-2">
    <h2 class="flex items-center gap-1.5 text-sm font-semibold">
      <ShieldCheck class="size-4" aria-hidden="true" /> {t('settings.security.authMethodsTitle')}
      <HintTip text={t('settings.security.authMethodsIntro')} ariaLabel={t('common.helpLabel', { label: t('settings.security.authMethodsTitle') })} />
    </h2>
    <Button variant="ghost" size="sm" loading={loading} onclick={loadStatus}>
      {#if !loading}<RefreshCw class="size-3.5" aria-hidden="true" />{/if} {t('common.refresh')}
    </Button>
  </div>

  {#if loadError}
    <div class="banner banner-destructive mt-3" role="alert">
      <CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <span class="flex-1">{loadError}</span>
      <Button variant="outline" size="sm" onclick={loadStatus}>{t('common.retry')}</Button>
    </div>
  {:else if loading && !status}
    <div class="mt-3 flex flex-col gap-2">
      <Skeleton className="h-14 w-full" />
      <Skeleton className="h-14 w-full" />
    </div>
  {:else if status}
    <!-- TOTP -->
    <div class="mt-3 rounded-lg border border-border p-3">
      <div class="flex flex-wrap items-start justify-between gap-2">
        <div class="min-w-0 flex-1">
          <h3 class="flex flex-wrap items-center gap-1.5 text-xs font-semibold">
            <Smartphone class="size-3.5" aria-hidden="true" /> {t('settings.security.totpTitle')}
            <Badge variant={status.totpEnabled ? 'success' : 'outline'}>
              {status.totpEnabled ? t('common.enabled') : t('common.disabled')}
            </Badge>
          </h3>
          <p class="mt-1 text-xs text-muted-foreground">{t('settings.security.totpIntro')}</p>
        </div>
        {#if status.totpEnabled}
          <Button variant="outline" size="sm" disabled={setupBusy} onclick={() => { disableOpen = true; }}>
            <Trash2 class="size-3.5" aria-hidden="true" /> {t('settings.security.totpDisable')}
          </Button>
        {:else}
          <Button variant="outline" size="sm" loading={setupBusy} onclick={startTotpSetup}>
            {#if !setupBusy}<Plus class="size-3.5" aria-hidden="true" />{/if}
            {t('settings.security.totpEnable')}
          </Button>
        {/if}
      </div>
    </div>

    <!-- Passkeys -->
    <div class="mt-3 rounded-lg border border-border p-3">
      <div class="flex flex-wrap items-start justify-between gap-2">
        <div class="min-w-0 flex-1">
          <h3 class="flex flex-wrap items-center gap-1.5 text-xs font-semibold">
            <KeyRound class="size-3.5" aria-hidden="true" /> {t('settings.security.passkeysTitle')}
            <Badge variant="outline">{status.passkeys.length}</Badge>
          </h3>
          <p class="mt-1 text-xs text-muted-foreground">{t('settings.security.passkeysIntro')}</p>
        </div>
        <Button
          variant="outline"
          size="sm"
          loading={registerBusy}
          disabled={!passkeysSupported || !status}
          title={!passkeysSupported ? t('settings.security.passkeyUnsupported') : undefined}
          onclick={addPasskey}
        >
          {#if !registerBusy}<Plus class="size-3.5" aria-hidden="true" />{/if}
          {registerBusy ? t('settings.security.passkeyAdding') : t('settings.security.passkeyAdd')}
        </Button>
      </div>
      {#if !passkeysSupported}
        <p class="mt-2 text-xs text-warning-fg" role="status">{t('settings.security.passkeyUnsupported')}</p>
      {/if}
      {#if status.passkeys.length === 0}
        <p class="mt-3 text-xs text-muted-foreground">{t('settings.security.passkeyEmpty')}</p>
      {:else}
        <ul class="mt-3 flex flex-col gap-2">
          {#each status.passkeys as pk (pk.id)}
            <li class="flex flex-wrap items-center gap-2 rounded-md border border-border bg-muted/15 p-2.5 text-xs">
              <div class="min-w-0 flex-1">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span class="font-medium break-all">{pk.name || '—'}</span>
                </div>
                <p class="mt-0.5 flex flex-wrap gap-x-3 gap-y-0.5 text-xs text-muted-foreground">
                  <span>{t('settings.security.createdAt', { time: fmt(pk.createdAt) })}</span>
                  {#if pk.lastUsedAt}
                    <span>{t('settings.security.passkeyLastUsed', { time: fmt(pk.lastUsedAt) })}</span>
                  {/if}
                </p>
              </div>
              <Button variant="ghost" size="sm" disabled={deleting} onclick={() => { deleteTarget = pk; deleteOpen = true; }}>
                <Trash2 class="size-3.5" aria-hidden="true" /> {t('settings.security.passkeyDelete')}
              </Button>
            </li>
          {/each}
        </ul>
      {/if}
    </div>
  {/if}
</section>

<!-- TOTP setup dialog -->
<Dialog
  bind:open={setupOpen}
  title={t('settings.security.totpSetupTitle')}
  description={t('settings.security.totpSetupIntro')}
  size="md"
  closeOnOutsideClick={false}
  onOpenChange={(open) => {
    if (!open) {
      if (enableBusy) setupOpen = true;
      else resetTotpSetup();
    }
  }}
>
  <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void enableTotp(); }}>
    {#if setupError}
      <div class="banner banner-destructive" role="alert">
        <CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{setupError}</span>
      </div>
    {/if}
    <p class="text-xs text-muted-foreground">{t('settings.security.totpSetupIntro')}</p>
    {#if setupQrSrc}
      <div class="flex justify-center">
        <img
          src={setupQrSrc}
          alt={t('settings.security.totpQrAlt')}
          class="size-60 max-w-full rounded-md border border-border bg-white p-2"
        />
      </div>
    {/if}
    <div class="rounded-md border border-border bg-muted/25 p-3">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <span class="label-text">{t('settings.security.totpSecretLabel')}</span>
        <Button variant="outline" size="sm" type="button" disabled={!setupSecret} onclick={() => copyValue(setupSecret, 'secret')}>
          {#if secretCopied}<CheckCircle2 class="size-3.5" aria-hidden="true" />{:else}<Copy class="size-3.5" aria-hidden="true" />{/if}
          {secretCopied ? t('common.copied') : t('common.copy')}
        </Button>
      </div>
      <pre class="scroll-area mt-2 break-all rounded border border-border bg-background p-2 font-mono text-xs">{setupSecret || '—'}</pre>
    </div>
    <div class="rounded-md border border-border bg-muted/25 p-3">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <span class="label-text">{t('settings.security.totpUriLabel')}</span>
        <Button variant="outline" size="sm" type="button" disabled={!setupUri} onclick={() => copyValue(setupUri, 'uri')}>
          {#if uriCopied}<CheckCircle2 class="size-3.5" aria-hidden="true" />{:else}<Copy class="size-3.5" aria-hidden="true" />{/if}
          {uriCopied ? t('common.copied') : t('common.copy')}
        </Button>
      </div>
      <pre class="scroll-area mt-2 break-all rounded border border-border bg-background p-2 font-mono text-xs">{setupUri || '—'}</pre>
    </div>
    <label class="flex flex-col gap-1">
      <span class="label-text">{t('settings.security.totpCodeLabel')}</span>
      <Input
        type="text"
        inputmode="numeric"
        autocomplete="one-time-code"
        maxlength="6"
        bind:value={setupCode}
        disabled={enableBusy}
        invalid={Boolean(setupFieldError)}
        placeholder="000000"
        aria-label={t('settings.security.totpCodeLabel')}
        oninput={(e) => { setupCode = e.currentTarget.value.replace(/\D/g, '').slice(0, 6); }}
      />
      {#if setupFieldError}<p class="field-error" role="alert">{setupFieldError}</p>{/if}
    </label>
    <div class="flex justify-end gap-2">
      <Button variant="ghost" type="button" disabled={enableBusy} onclick={resetTotpSetup}>{t('common.cancel')}</Button>
      <Button variant="primary" type="submit" loading={enableBusy}>
        {enableBusy ? t('settings.security.totpEnabling') : t('settings.security.totpEnableSubmit')}
      </Button>
    </div>
  </form>
</Dialog>

<AlertDialog
  bind:open={disableOpen}
  title={t('settings.security.totpDisableConfirmTitle')}
  description={t('settings.security.totpDisableConfirmBody')}
  confirmLabel={t('settings.security.totpDisableConfirm')}
  destructive
  pending={disableBusy}
  onConfirm={disableTotp}
  onCancel={() => { disableOpen = false; }}
/>

<AlertDialog
  bind:open={deleteOpen}
  title={t('settings.security.passkeyDeleteConfirmTitle')}
  description={t('settings.security.passkeyDeleteConfirmBody', { name: deleteTarget?.name || t('settings.security.passkeysTitle') })}
  confirmLabel={t('settings.security.passkeyDeleteConfirm')}
  destructive
  pending={deleting}
  onConfirm={removePasskey}
  onCancel={() => { deleteTarget = null; deleteOpen = false; }}
/>
