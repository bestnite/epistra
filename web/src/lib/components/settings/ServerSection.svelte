<script lang="ts">
  import { onDestroy, onMount } from 'svelte';
  import { ApiError, api, type AllowlistEntry, type InstanceResponse, type StatusResponse } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { cn, copyText, formatDate as fmtDate } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import {
    Server, Globe, FolderInput, Copy, Check, Plus, Trash2, RefreshCw, Play, CircleAlert,
    CheckCircle2, Clock, TriangleAlert, Info, ArrowRight, Pause, Radio, Network, Link2
  } from '@lucide/svelte';

  let instance = $state<InstanceResponse | null>(null);
  let status = $state<StatusResponse | null>(null);
  let loading = $state(true);
  let loadError = $state('');

  let listenerHost = $state('');
  let listenerPort = $state(3000);
  let listenerTestBusy = $state(false);
  let listenerTestResult = $state<{ ok: boolean; message: string } | null>(null);
  let listenerError = $state('');
  let listenerApplying = $state(false);
  let listenerConfirmOpen = $state(false);
  let listenerConfirmBusy = $state(false);

  let reconnect = $state({ active: false, target: '', deadline: '', remaining: 0 });
  let countdownTimer: ReturnType<typeof setInterval> | null = null;

  let publicUrl = $state('');
  let publicSaving = $state(false);
  let publicError = $state('');
  let publicSavedAt = $state('');

  let allowlist = $state<AllowlistEntry[]>([]);
  let newAllow = $state({ service: 'imap', host: '', port: 993 });
  let allowBusy = $state(false);
  let allowError = $state('');
  let allowSaved = $state(false);

  let dataDir = $state('');
  let dataDirBusy = $state(false);
  let dataDirError = $state('');
  let dataDirConfirmOpen = $state(false);
  let pausing = $state(false);

  let copiedKey = $state('');
  let pendingTick = $state(Date.now());

  const workersPaused = $derived(Boolean(status?.workersPaused));
  const pendingListener = $derived(instance?.pendingListener || status?.pendingListener || null);
  const pendingDeadline = $derived(instance?.listenerDeadline || pendingListener?.deadline || status?.pendingListener?.deadline || '');
  const listenersDeadlineText = $derived(pendingDeadline ? fmtDate(pendingDeadline, 'yyyy-MM-dd HH:mm:ss', '') : '—');
  const connectionLost = $derived(reconnect.active && reconnect.remaining > 0);
  const serviceOptions = $derived([
    { value: 'imap', label: t('settings.server.allowlistServiceImap') },
    { value: 'smtp', label: t('settings.server.allowlistServiceSmtp') },
    { value: 'ntfy', label: t('settings.server.allowlistServiceNtfy') },
    { value: 'webhook', label: t('settings.server.allowlistServiceWebhook') }
  ]);

  onMount(() => {
    countdownTimer = setInterval(() => {
      pendingTick = Date.now();
      if (reconnect.active && reconnect.deadline) {
        const ms = new Date(reconnect.deadline).getTime() - Date.now();
        reconnect = { ...reconnect, remaining: Math.max(0, Math.ceil(ms / 1000)) };
        if (ms <= 0) {
          reconnect = { active: false, target: '', deadline: '', remaining: 0 };
          app.toast({ title: t('settings.server.fallbackNote'), variant: 'warning' });
          void loadInstance();
        }
      }
    }, 1000);
    void init();
    return () => {
      if (countdownTimer) clearInterval(countdownTimer);
    };
  });

  onDestroy(() => {
    if (countdownTimer) clearInterval(countdownTimer);
  });

  async function init() {
    await loadInstance();
    if (router.route.query.get('listenerConfirm') === '1' || router.route.query.get('confirmListener') === '1') {
      try {
        await api.instance.listenerConfirm();
        app.toast({ title: t('settings.server.confirmed'), variant: 'success' });
      } catch (err) {
        app.toast({ title: t('settings.server.confirmFailed', { reason: localizeError(err) }), variant: 'destructive' });
      }
      router.replaceQuery({}, '/settings/server');
      await loadInstance();
    }
  }

  async function loadInstance() {
    loading = true;
    loadError = '';
    try {
      const [inst, st] = await Promise.all([
        api.instance.get(),
        api.status().catch(() => null)
      ]);
      instance = inst;
      status = st;
      listenerHost = inst.listener?.host || '';
      listenerPort = inst.listener?.port || 3000;
      publicUrl = inst.publicBaseUrl || '';
      allowlist = (inst.allowlist || []).map((e) => ({ ...e }));
      dataDir = inst.dataDir || '';
      const p = inst.pendingListener || st?.pendingListener || null;
      if (p && p.deadline && !reconnect.active) {
        const ms = new Date(p.deadline).getTime() - Date.now();
        if (ms > 0) reconnect = { active: true, target: '', deadline: p.deadline, remaining: Math.ceil(ms / 1000) };
      }
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
    }
  }

  async function testListener() {
    if (listenerTestBusy) return;
    listenerError = '';
    listenerTestResult = null;
    const port = Number(listenerPort);
    if (!listenerHost.trim() || !Number.isInteger(port) || port < 1 || port > 65535) {
      listenerError = t('common.invalidValue');
      return;
    }
    listenerTestBusy = true;
    try {
      const res = await api.instance.listenerTest(listenerHost.trim(), port);
      listenerTestResult = { ok: res.ok, message: res.ok ? t('settings.server.testOk') : t('settings.server.testFailed', { reason: res.message || t('common.error') }) };
    } catch (err) {
      listenerTestResult = { ok: false, message: t('settings.server.testFailed', { reason: localizeError(err) }) };
    } finally {
      listenerTestBusy = false;
    }
  }

  function askApplyListener() {
    listenerError = '';
    const port = Number(listenerPort);
    if (!listenerHost.trim() || !Number.isInteger(port) || port < 1 || port > 65535) {
      listenerError = t('common.invalidValue');
      return;
    }
    listenerConfirmOpen = true;
  }

  async function applyListener() {
    if (listenerApplying) return;
    listenerApplying = true;
    listenerError = '';
    try {
      const res = await api.instance.listenerApply(listenerHost.trim(), Number(listenerPort));
      listenerConfirmOpen = false;
      const deadline = res.deadline || new Date(Date.now() + 90000).toISOString();
      const targetUrl = (res as { url?: string }).url || '';
      const sameOrigin = !targetUrl || (() => { try { return new URL(targetUrl).origin === window.location.origin; } catch { return true; } })();
      if (sameOrigin) {
        await confirmListenerFromCurrent();
      } else {
        let target = targetUrl;
        try {
          const u = new URL(targetUrl);
          u.pathname = '/settings/server';
          u.search = '?listenerConfirm=1';
          target = u.toString();
        } catch { /* keep */ }
        const ms = new Date(deadline).getTime() - Date.now();
        reconnect = { active: true, target, deadline, remaining: Math.max(1, Math.ceil(ms / 1000)) };
        listenerConfirmOpen = false;
        app.toast({ title: t('settings.server.reconnectTitle'), description: t('settings.server.reconnectBody', { url: target }), variant: 'warning' });
      }
      await loadInstance();
    } catch (err) {
      listenerConfirmOpen = false;
      if (err instanceof ApiError && err.status === 422) listenerError = localizeApiErrorWithCode(err);
      else listenerError = localizeError(err);
    } finally {
      listenerApplying = false;
    }
  }

  async function confirmListenerFromCurrent() {
    if (listenerConfirmBusy) return false;
    listenerConfirmBusy = true;
    try {
      await api.instance.listenerConfirm();
      reconnect = { active: false, target: '', deadline: '', remaining: 0 };
      app.toast({ title: t('settings.server.confirmed'), variant: 'success' });
      await loadInstance();
      return true;
    } catch (err) {
      if (err instanceof ApiError && (err.status === 0 || err.status >= 500)) {
        // The new listener may not be reachable from this tab yet; keep countdown alive.
        app.toast({ title: t('settings.server.confirmFailed', { reason: localizeError(err) }), variant: 'warning' });
      } else {
        app.toast({ title: t('settings.server.confirmFailed', { reason: localizeError(err) }), variant: 'destructive' });
      }
      return false;
    } finally {
      listenerConfirmBusy = false;
    }
  }

  function openNewListener() {
    if (reconnect.target) window.location.assign(reconnect.target);
  }

  async function savePublicUrl() {
    if (publicSaving) return;
    publicError = '';
    publicSavedAt = '';
    const url = publicUrl.trim();
    if (url) {
      try {
        const u = new URL(url);
        if (u.protocol !== 'http:' && u.protocol !== 'https:') throw new Error('scheme');
      } catch {
        publicError = t('settings.server.publicUrlInvalid');
        return;
      }
    }
    publicSaving = true;
    try {
      const inst = await api.instance.putNetwork({ publicBaseUrl: url });
      instance = inst;
      publicUrl = inst.publicBaseUrl || '';
      publicSavedAt = new Date().toISOString();
      app.toast({ title: t('settings.server.saved'), variant: 'success' });
    } catch (err) {
      publicError = err instanceof ApiError && err.status === 422 ? localizeApiErrorWithCode(err) : localizeError(err);
    } finally {
      publicSaving = false;
    }
  }

  function addAllowEntry() {
    allowError = '';
    if (!newAllow.host.trim()) {
      allowError = t('common.required');
      return;
    }
    const port = Number(newAllow.port);
    if (!Number.isInteger(port) || port < 1 || port > 65535) {
      allowError = t('common.invalidValue');
      return;
    }
    const entry = { service: newAllow.service, host: newAllow.host.trim().toLowerCase(), port };
    if (allowlist.some((e) => e.service === entry.service && e.host === entry.host && e.port === entry.port)) {
      allowError = t('settings.server.allowlistDuplicate');
      return;
    }
    allowlist = [...allowlist, entry];
    newAllow = { ...newAllow, host: '', port: newAllow.service === 'imap' ? 993 : newAllow.service === 'smtp' ? 465 : 443 };
    allowSaved = false;
  }

  function removeAllowEntry(index: number) {
    allowlist = allowlist.filter((_, i) => i !== index);
    allowSaved = false;
  }

  async function saveAllowlist() {
    if (allowBusy) return;
    allowError = '';
    allowBusy = true;
    try {
      const inst = await api.instance.putNetwork({ privateAllowlist: allowlist.map((e) => ({ ...e })) });
      instance = inst;
      allowlist = (inst.allowlist || []).map((e) => ({ ...e }));
      allowSaved = true;
      app.toast({ title: t('settings.server.allowlistSaved'), variant: 'success' });
    } catch (err) {
      allowError = err instanceof ApiError && err.status === 422 ? localizeApiErrorWithCode(err) : localizeError(err);
    } finally {
      allowBusy = false;
    }
  }

  async function pauseForDataDir() {
    if (pausing) return;
    pausing = true;
    try {
      await api.maintenance.pauseWorkers();
      status = status ? { ...status, workersPaused: true } : status;
      app.toast({ title: t('settings.maintenance.workersPaused'), variant: 'success' });
    } catch (err) {
      dataDirError = localizeError(err);
    } finally {
      pausing = false;
    }
  }

  async function moveDataDir() {
    if (dataDirBusy) return;
    dataDirBusy = true;
    dataDirError = '';
    try {
      const res = await api.instance.putDataDir(dataDir.trim());
      dataDirConfirmOpen = false;
      if (instance) instance = { ...instance, dataDir: res.dataDir || dataDir.trim() };
      dataDir = res.dataDir || dataDir.trim();
      app.toast({ title: t('settings.server.dataDirMoved', { count: res.filesCopied ?? 0 }), variant: 'success' });
    } catch (err) {
      dataDirConfirmOpen = false;
      dataDirError = err instanceof ApiError && err.status === 422 ? localizeApiErrorWithCode(err) : localizeError(err);
    } finally {
      dataDirBusy = false;
    }
  }

  function openDataDirConfirm() {
    dataDirError = '';
    if (!dataDir.trim()) {
      dataDirError = t('common.required');
      return;
    }
    if (!workersPaused) {
      dataDirError = t('settings.server.dataDirPauseFirst');
      return;
    }
    dataDirConfirmOpen = true;
  }

  async function copyCallback(kind: 'gmail' | 'graph') {
    const value = instance?.callbacks?.[kind] || '';
    if (!value) return;
    const ok = await copyText(value);
    if (ok) {
      copiedKey = kind;
      app.toast({ title: t('common.copied'), variant: 'success', duration: 1600 });
    }
  }

  function serviceLabel(service: string): string {
    const found = serviceOptions.find((s) => s.value === service);
    return found?.label || service;
  }
</script>

<div class="flex flex-col gap-4">
  {#if connectionLost}
    <div class="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4" role="alertdialog" aria-modal="true" aria-label={t('settings.server.reconnectTitle')}>
      <div class="w-full max-w-md rounded-xl border border-border bg-background p-4 shadow-xl">
        <h2 class="flex items-center gap-2 text-base font-semibold"><Clock class="size-4" aria-hidden="true" /> {t('settings.server.reconnectTitle')}</h2>
        <p class="mt-2 text-xs leading-relaxed text-muted-foreground">{t('settings.server.reconnectBody', { url: reconnect.target })}</p>
        <div class="mt-3 rounded-lg border border-border bg-muted/30 p-3 text-center">
          <p class="text-xs text-muted-foreground">{t('settings.server.reconnectCountdown', { seconds: reconnect.remaining })}</p>
          <p class="mt-1 font-mono text-2xl font-semibold tabular-nums">{reconnect.remaining}s</p>
          <p class="mt-1 text-xs text-muted-foreground">{t('settings.server.fallbackNote')}</p>
        </div>
        <p class="mt-2 break-all rounded-md border border-border bg-muted/20 px-2 py-1.5 font-mono text-xs">{reconnect.target}</p>
        <div class="mt-3 flex flex-wrap justify-end gap-2">
          <Button variant="outline" loading={listenerConfirmBusy} onclick={confirmListenerFromCurrent}>{t('settings.server.confirmNewAddress')}</Button>
          <Button variant="primary" onclick={openNewListener}><ArrowRight class="size-4" aria-hidden="true" /> {t('settings.server.openNewAddress')}</Button>
        </div>
      </div>
    </div>
  {/if}

  {#if pendingListener}
    <div class="banner banner-warning" role="status">
      <Clock class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <div class="flex flex-1 flex-col gap-0.5 text-xs">
        <span class="font-semibold">{t('settings.server.pendingListenerTitle')}</span>
        <span>{t('settings.server.pendingListenerBody', { host: pendingListener.host, port: pendingListener.port, time: listenersDeadlineText })}</span>
      </div>
      <Button variant="outline" size="sm" loading={listenerConfirmBusy} onclick={confirmListenerFromCurrent}>{t('settings.server.confirmNewAddress')}</Button>
    </div>
  {/if}

  {#if loadError}
    <div class="banner banner-destructive" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span class="flex-1">{loadError}</span><Button variant="outline" size="sm" onclick={loadInstance}>{t('common.retry')}</Button></div>
  {:else if loading && !instance}
    <div class="flex flex-col gap-3"><Skeleton className="h-28 w-full" /><Skeleton className="h-28 w-full" /><Skeleton className="h-40 w-full" /></div>
  {:else if instance}
    <!-- Listener -->
    <section class="panel">
      <div class="flex flex-wrap items-start justify-between gap-2">
        <h2 class="flex items-center gap-1.5 text-sm font-semibold">
          <Server class="size-4" aria-hidden="true" /> {t('settings.server.listenerTitle')}
          <HintTip text={`${t('settings.server.listenerUnchanged')} ${t('settings.server.fallbackNote')}`} ariaLabel={t('common.helpLabel', { label: t('settings.server.listenerTitle') })} />
        </h2>
        <Badge variant="outline" className="font-mono">{instance.listener?.host}:{instance.listener?.port}</Badge>
      </div>
      <div class="mt-3 grid gap-3 sm:grid-cols-[1fr_9rem]">
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.server.host')}</span>
          <Input bind:value={listenerHost} placeholder="0.0.0.0" aria-label={t('settings.server.host')} />
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.server.port')}</span>
          <Input type="number" min={1} max={65535} bind:value={listenerPort} aria-label={t('settings.server.port')} />
        </label>
      </div>
      {#if listenerError}<div class="banner banner-destructive mt-2" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{listenerError}</span></div>{/if}
      {#if listenerTestResult}
        <div class={cn('banner mt-2', listenerTestResult.ok ? 'banner-success' : 'banner-destructive')} role="status">
          {#if listenerTestResult.ok}<CheckCircle2 class="mt-0.5 size-4 shrink-0" aria-hidden="true" />{:else}<CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />{/if}
          <span>{listenerTestResult.message}</span>
        </div>
      {/if}
      <div class="mt-3 flex flex-wrap items-center justify-end gap-2">
        <div class="flex flex-wrap gap-2">
          <Button variant="outline" size="sm" loading={listenerTestBusy} disabled={listenerApplying} onclick={testListener}>
            {#if !listenerTestBusy}<Play class="size-3.5" aria-hidden="true" />{/if}
            {listenerTestBusy ? t('settings.server.testing') : t('settings.server.testListener')}
          </Button>
          <Button variant="primary" size="sm" disabled={listenerTestBusy || listenerApplying} loading={listenerApplying} onclick={askApplyListener}>
            {listenerApplying ? t('settings.server.applying') : t('settings.server.applyListener')}
          </Button>
        </div>
      </div>
    </section>

    <!-- Public URL and callbacks -->
    <section class="panel">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <Globe class="size-4" aria-hidden="true" /> {t('settings.server.publicUrl')}
        <HintTip text={t('settings.server.publicUrlHint')} ariaLabel={t('common.helpLabel', { label: t('settings.server.publicUrl') })} />
      </h2>
      {#if publicError}<div class="banner banner-destructive mt-2" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{publicError}</span></div>{/if}
      <div class="mt-3 flex flex-wrap items-end gap-2">
        <label class="flex min-w-[14rem] flex-1 flex-col gap-1">
          <span class="label-text">{t('settings.server.publicUrl')}</span>
          <Input bind:value={publicUrl} placeholder="https://mail.example.com" invalid={Boolean(publicError)} aria-label={t('settings.server.publicUrl')} />
        </label>
        <Button variant="primary" loading={publicSaving} onclick={savePublicUrl}>{t('settings.server.savePublicUrl')}</Button>
      </div>
      {#if publicSavedAt}
        <p class="mt-2 flex items-center gap-1.5 text-xs text-warning-fg"><TriangleAlert class="size-3.5" aria-hidden="true" /> {t('settings.server.callbackChanged')}</p>
      {/if}
      <div class="mt-3 rounded-lg border border-border bg-muted/20 p-3">
        <h3 class="flex items-center gap-1.5 text-xs font-semibold"><Link2 class="size-3.5" aria-hidden="true" /> {t('settings.server.callbackPreview')}</h3>
        <div class="mt-2 flex flex-col gap-2">
          {#each [{ key: 'gmail' as const, label: t('settings.server.callbackGmail') }, { key: 'graph' as const, label: t('settings.server.callbackGraph') }] as item (item.key)}
            <div class="flex flex-wrap items-center gap-2">
              <span class="w-24 shrink-0 text-xs font-medium text-muted-foreground">{item.label}</span>
              <code class="min-w-0 flex-1 break-all rounded border border-border bg-background px-2 py-1 font-mono text-xs">{instance.callbacks?.[item.key] || '—'}</code>
              <IconButton label={t('common.copy')} size="sm" disabled={!instance.callbacks?.[item.key]} onclick={() => copyCallback(item.key)}>
                {#if copiedKey === item.key}<Check class="size-3.5 text-success-fg" aria-hidden="true" />{:else}<Copy class="size-3.5" aria-hidden="true" />{/if}
              </IconButton>
            </div>
          {/each}
        </div>
      </div>
    </section>

    <!-- Private allowlist -->
    <section class="panel">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <Network class="size-4" aria-hidden="true" /> {t('settings.server.allowlistTitle')}
        <HintTip text={t('settings.server.allowlistIntro')} ariaLabel={t('common.helpLabel', { label: t('settings.server.allowlistTitle') })} />
      </h2>
      {#if allowError}<div class="banner banner-destructive mt-2" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{allowError}</span></div>{/if}
      {#if allowlist.length === 0}
        <p class="mt-3 rounded-md border border-dashed border-border p-4 text-center text-xs text-muted-foreground">{t('settings.server.allowlistEmpty')}</p>
      {:else}
        <div class="mt-3 overflow-hidden rounded-lg border border-border">
          <div class="grid grid-cols-[6rem_1fr_4.5rem_2.5rem] gap-2 border-b border-border bg-muted/30 px-2.5 py-1.5 text-xs font-semibold uppercase tracking-wide text-muted-foreground">
            <span>{t('settings.server.allowlistService')}</span><span>{t('settings.server.allowlistHost')}</span><span>{t('settings.server.allowlistPort')}</span><span aria-hidden="true"></span>
          </div>
          {#each allowlist as entry, i (entry.service + entry.host + entry.port + i)}
            <div class="grid grid-cols-[6rem_1fr_4.5rem_2.5rem] items-center gap-2 border-b border-border px-2.5 py-2 text-xs last:border-b-0">
              <Badge variant="outline" className="w-fit">{serviceLabel(entry.service)}</Badge>
              <span class="min-w-0 truncate font-mono text-xs">{entry.host}</span>
              <span class="font-mono text-xs tabular-nums">{entry.port}</span>
              <IconButton label={t('settings.server.allowlistRemove')} size="sm" onclick={() => removeAllowEntry(i)}><Trash2 class="size-3.5" aria-hidden="true" /></IconButton>
            </div>
          {/each}
        </div>
      {/if}
      <form class="mt-3 grid gap-2 sm:grid-cols-[7rem_1fr_6rem_auto]" onsubmit={(e) => { e.preventDefault(); addAllowEntry(); }}>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.server.allowlistService')}</span>
          <Select value={newAllow.service} options={serviceOptions} ariaLabel={t('settings.server.allowlistService')} onValueChange={(v) => { newAllow = { ...newAllow, service: v }; }} />
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.server.allowlistHost')}</span>
          <Input bind:value={newAllow.host} placeholder="mail.internal.example" aria-label={t('settings.server.allowlistHost')} />
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.server.allowlistPort')}</span>
          <Input type="number" min={1} max={65535} bind:value={newAllow.port} aria-label={t('settings.server.allowlistPort')} />
        </label>
        <Button variant="outline" size="sm" type="submit" className="self-end"><Plus class="size-3.5" aria-hidden="true" /> {t('settings.server.allowlistAdd')}</Button>
      </form>
      <div class="mt-3 flex flex-wrap items-center justify-end gap-2 border-t border-border pt-3">
        {#if allowSaved}<span class="mr-auto text-xs text-success-fg">{t('settings.server.allowlistSaved')}</span>{/if}
        <Button variant="primary" size="sm" loading={allowBusy} onclick={saveAllowlist}>{t('common.save')}</Button>
      </div>
    </section>

    <!-- Data dir -->
    <section class="panel">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <FolderInput class="size-4" aria-hidden="true" /> {t('settings.server.dataDirTitle')}
        <HintTip text={t('settings.server.dataDirHint')} ariaLabel={t('common.helpLabel', { label: t('settings.server.dataDirTitle') })} />
      </h2>
      {#if !workersPaused}
        <div class="banner banner-warning mt-2" role="status">
          <Pause class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
          <span class="flex-1 text-xs">{t('settings.server.dataDirPauseFirst')}</span>
          <Button variant="outline" size="sm" loading={pausing} onclick={pauseForDataDir}>{t('settings.maintenance.pauseWorkers')}</Button>
        </div>
      {:else}
        <div class="banner mt-2" role="status">
          <Pause class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
          <span class="flex-1 text-xs">{t('settings.server.dataDirPaused')}</span>
        </div>
      {/if}
      {#if dataDirError}<div class="banner banner-destructive mt-2" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{dataDirError}</span></div>{/if}
      <div class="mt-3 flex flex-wrap items-end gap-2">
        <label class="flex min-w-[14rem] flex-1 flex-col gap-1">
          <span class="label-text">{t('settings.server.dataDir')}</span>
          <Input bind:value={dataDir} aria-label={t('settings.server.dataDir')} invalid={Boolean(dataDirError)} />
        </label>
        <Button variant="outline" size="sm" loading={dataDirBusy} onclick={openDataDirConfirm}>
          <FolderInput class="size-3.5" aria-hidden="true" /> {t('settings.server.dataDirMove')}
        </Button>
      </div>
    </section>
  {/if}
</div>

<AlertDialog
  bind:open={listenerConfirmOpen}
  title={t('settings.server.applyListenerConfirmTitle')}
  description={t('settings.server.applyListenerConfirmBody', { seconds: 90 })}
  confirmLabel={t('settings.server.applyListener')}
  pending={listenerApplying}
  onConfirm={applyListener}
/>
<AlertDialog
  bind:open={dataDirConfirmOpen}
  title={t('settings.server.dataDirMoveConfirmTitle')}
  description={t('settings.server.dataDirMoveConfirmBody', { path: dataDir })}
  confirmLabel={t('settings.server.dataDirMove')}
  pending={dataDirBusy}
  onConfirm={moveDataDir}
/>
