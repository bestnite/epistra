<script lang="ts">
  import { onMount } from 'svelte';
  import { ApiError, api, type Destination, type ImportPreview, type MailboxView, type SettingsResponse, type SetupStatus } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { copyText, downloadBlob, formatDate as fmtDate } from '$lib/utils';
  import RegistryFields from '$lib/components/settings/RegistryFields.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Textarea from '$lib/components/ui/Textarea.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import {
    KeyRound, Lock, ShieldCheck, Download, Upload, Copy, CheckCircle2, CircleAlert, LoaderCircle,
    RefreshCw, Trash2, FileJson, TriangleAlert, Info, LogOut, ScrollText, RotateCw, Eye, EyeOff
  } from '@lucide/svelte';

  interface SessionView {
    id: string;
    current: boolean;
    userAgent?: string;
    createdAt?: string;
    lastSeenAt?: string;
    expiresAt?: string;
  }

  let {
    response,
    mailboxId = '',
    mailboxes = [],
    onSaved,
    onChanged,
    dirty = $bindable(false)
  }: {
    response: SettingsResponse;
    mailboxId?: string;
    mailboxes?: MailboxView[];
    onSaved: (resp: SettingsResponse) => void;
    onChanged?: () => void | Promise<void>;
    dirty?: boolean;
  } = $props();

  let regDirty = $state(false);
  let localDirty = $state(false);
  $effect(() => { dirty = regDirty || localDirty; });

  let setupStatus = $state<SetupStatus | null>(null);

  // Password
  let pwOpen = $state(false);
  let currentPw = $state('');
  let newPw = $state('');
  let confirmPw = $state('');
  let changingPw = $state(false);
  let pwError = $state('');
  let pwFieldErrors = $state<Record<string, string>>({});
  let showPw = $state(false);

  // Sessions
  let sessions = $state<SessionView[]>([]);
  let sessionsLoading = $state(true);
  let sessionsError = $state('');
  let revokeTarget = $state<SessionView | null>(null);
  let revokeOpen = $state(false);
  let revoking = $state(false);

  // Master key
  let mkOpen = $state(false);
  let mkMode = $state<'generate' | 'import'>('generate');
  let mkKey = $state('');
  let mkBusy = $state(false);
  let mkError = $state('');
  let mkFingerprint = $state('');

  // Recovery credential
  let renewOpen = $state(false);
  let renewPw = $state('');
  let renewBusy = $state(false);
  let renewError = $state('');
  let recoveryCredential = $state('');
  let recoveryAck = $state(false);
  let recoveryCopied = $state(false);
  let recoveryDialogOpen = $state(false);

  // Export / import
  let exportIncludeExceptions = $state(false);
  let exporting = $state(false);
  let importOpen = $state(false);
  let importDoc = $state<unknown>(null);
  let importFileName = $state('');
  let importFileError = $state('');
  let importIncludeExceptions = $state(false);
  let importPreview = $state<ImportPreview | null>(null);
  let importPreviewBusy = $state(false);
  let importError = $state('');
  let importApplyBusy = $state(false);
  let importApplyOpen = $state(false);
  let mailboxMap = $state<Record<string, string>>({});
  let destinationMap = $state<Record<string, string>>({});
  let destinations = $state<Destination[]>([]);
  let destinationMapOpen = $state(false);
  let destinationMapTarget = $state('');
  let previewedKey = $state('');

  $effect(() => {
    localDirty = Boolean(importOpen && importDoc && !importPreview) || Boolean(recoveryCredential && !recoveryAck);
  });

  onMount(() => {
    void loadSetupStatus();
    void loadSessions();
    void loadDestinations();
  });

  async function loadSetupStatus() {
    try { setupStatus = await api.setup.status(); } catch { /* optional */ }
  }

  async function loadSessions() {
    sessionsLoading = true;
    sessionsError = '';
    try {
      const res = await api.auth.sessions();
      sessions = res.sessions || [];
    } catch (err) {
      sessionsError = localizeError(err);
    } finally {
      sessionsLoading = false;
    }
  }

  async function loadDestinations() {
    try {
      const res = await api.notifications.destinations();
      destinations = res.destinations || [];
    } catch { /* optional */ }
  }

  function openPassword() {
    currentPw = '';
    newPw = '';
    confirmPw = '';
    pwError = '';
    pwFieldErrors = {};
    pwOpen = true;
  }

  async function changePassword() {
    if (changingPw) return;
    pwError = '';
    pwFieldErrors = {};
    const errs: Record<string, string> = {};
    if (!currentPw) errs.currentPassword = t('common.required');
    if (!newPw) errs.newPassword = t('common.required');
    else if (newPw.length < 12) errs.newPassword = t('auth.passwordMin');
    if (newPw !== confirmPw) errs.confirmPassword = t('auth.passwordMismatch');
    pwFieldErrors = errs;
    if (Object.keys(errs).length) return;
    changingPw = true;
    try {
      await api.auth.changePassword(currentPw, newPw);
      pwOpen = false;
      currentPw = '';
      newPw = '';
      confirmPw = '';
      app.toast({ title: t('auth.passwordChanged'), variant: 'success' });
      void loadSessions();
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        pwFieldErrors = err.fieldErrors();
        pwError = localizeApiErrorWithCode(err);
      } else {
        pwError = localizeError(err);
      }
    } finally {
      changingPw = false;
    }
  }

  async function revokeSession() {
    const s = revokeTarget;
    if (!s || revoking) return;
    revoking = true;
    try {
      await api.auth.revokeSession(s.id);
      revokeOpen = false;
      revokeTarget = null;
      app.toast({ title: t('settings.security.revoked'), variant: 'success' });
      await loadSessions();
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      revoking = false;
    }
  }

  function openMasterKey() {
    mkMode = 'generate';
    mkKey = '';
    mkError = '';
    mkOpen = true;
  }

  async function rotateMasterKey() {
    if (mkBusy) return;
    mkError = '';
    if (mkMode === 'import' && !mkKey.trim()) {
      mkError = t('settings.security.masterKeyInvalid');
      return;
    }
    mkBusy = true;
    try {
      const res = await api.security.rotateMasterKey({ mode: mkMode, masterKey: mkMode === 'import' ? mkKey.trim() : undefined });
      mkFingerprint = res.fingerprint || '';
      mkOpen = false;
      mkKey = '';
      app.toast({ title: t('settings.security.masterKeyRotated'), variant: 'success' });
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) mkError = localizeApiErrorWithCode(err) + ' · ' + t('settings.security.masterKeyInvalid');
      else mkError = localizeError(err);
    } finally {
      mkBusy = false;
    }
  }

  function openRenew() {
    renewPw = '';
    renewError = '';
    recoveryAck = false;
    recoveryCopied = false;
    renewOpen = true;
  }

  async function renewRecovery() {
    if (renewBusy) return;
    renewError = '';
    if (!renewPw) {
      renewError = t('common.required');
      return;
    }
    renewBusy = true;
    try {
      const res = await api.auth.renewRecoveryCredential(renewPw);
      renewOpen = false;
      renewPw = '';
      recoveryCredential = res.recoveryCredential;
      recoveryAck = false;
      recoveryCopied = false;
      recoveryDialogOpen = true;
    } catch (err) {
      renewError = localizeError(err);
    } finally {
      renewBusy = false;
    }
  }

  async function copyRecovery() {
    const ok = await copyText(recoveryCredential);
    if (ok) {
      recoveryCopied = true;
      app.toast({ title: t('common.copied'), variant: 'success', duration: 1600 });
    }
  }

  function closeRecoveryDialog() {
    if (!recoveryAck) return;
    recoveryDialogOpen = false;
    recoveryCredential = '';
    recoveryAck = false;
    recoveryCopied = false;
  }

  async function exportPreferences() {
    if (exporting) return;
    exporting = true;
    try {
      const doc = await api.settings.exportData(exportIncludeExceptions);
      const blob = new Blob([JSON.stringify(doc, null, 2)], { type: 'application/json' });
      const date = new Date().toISOString().slice(0, 10);
      downloadBlob(blob, `mail-preferences-${date}.json`);
      app.toast({ title: t('settings.security.exportDone'), variant: 'success' });
    } catch (err) {
      app.toast({ title: t('settings.security.exportFailed', { reason: localizeError(err) }), variant: 'destructive' });
    } finally {
      exporting = false;
    }
  }

  function openImport() {
    importDoc = null;
    importFileName = '';
    importFileError = '';
    importIncludeExceptions = false;
    importPreview = null;
    importError = '';
    mailboxMap = {};
    destinationMap = {};
    previewedKey = '';
    importOpen = true;
  }

  async function onImportFile(e: Event) {
    const input = e.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    input.value = '';
    if (!file) return;
    importFileError = '';
    importPreview = null;
    importError = '';
    previewedKey = '';
    try {
      const text = await file.text();
      let parsed: unknown;
      try { parsed = JSON.parse(text); } catch { throw new Error('json'); }
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw new Error('json');
      importDoc = parsed;
      importFileName = file.name;
      mailboxMap = {};
      destinationMap = {};
    } catch {
      importDoc = null;
      importFileName = '';
      importFileError = t('settings.security.importInvalid');
    }
  }

  const importOptions = $derived.by(() => {
    const m: Record<string, string> = {};
    for (const [k, v] of Object.entries(mailboxMap)) if (v) m[k] = v;
    const d: Record<string, string> = {};
    for (const [k, v] of Object.entries(destinationMap)) if (v) d[k] = v;
    return {
      includeExceptions: importIncludeExceptions,
      mailboxMap: Object.keys(m).length ? m : undefined,
      destinationMap: Object.keys(d).length ? d : undefined
    };
  });
  const currentPreviewKey = $derived(JSON.stringify([importIncludeExceptions, mailboxMap, destinationMap]));

  async function previewImport() {
    if (!importDoc || importPreviewBusy) return;
    importPreviewBusy = true;
    importError = '';
    try {
      const res = await api.settings.importPreview(importDoc, importOptions);
      importPreview = res;
      previewedKey = currentPreviewKey;
      const unresolvedMailboxes = unresolvedMailboxIds();
      const unresolvedDests = unresolvedDestinationIds();
      const nextMb: Record<string, string> = { ...mailboxMap };
      for (const id of unresolvedMailboxes) if (!(id in nextMb)) nextMb[id] = '';
      mailboxMap = nextMb;
      const nextDest: Record<string, string> = { ...destinationMap };
      for (const id of unresolvedDests) if (!(id in nextDest)) nextDest[id] = '';
      destinationMap = nextDest;
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        importError = localizeApiErrorWithCode(err);
      } else {
        importError = t('settings.security.importPreviewFailed', { reason: localizeError(err) });
      }
    } finally {
      importPreviewBusy = false;
    }
  }

  function unresolvedMailboxIds(): string[] {
    const p = importPreview;
    if (!p) return [];
    if (p.unresolvedMailboxIds?.length) return p.unresolvedMailboxIds;
    return (p.unresolvedReferences || []).filter((r) => (r.kind || '').toLowerCase().includes('mailbox') && r.value).map((r) => r.value as string);
  }

  function unresolvedDestinationIds(): string[] {
    const p = importPreview;
    if (!p) return [];
    if (p.unresolvedDestinationIds?.length) return p.unresolvedDestinationIds;
    return (p.unresolvedReferences || []).filter((r) => (r.kind || '').toLowerCase().includes('destination') && r.value).map((r) => r.value as string);
  }

  const importChanges = $derived.by(() => {
    const p = importPreview;
    if (!p) return [];
    if (p.settingsChanged?.length) return p.settingsChanged.map((c) => ({ key: `${c.scope || ''}/${c.ownerId || ''}/${c.key}`, from: c.old ?? c.from, to: c.new ?? c.to }));
    return (p.changes || []).map((c) => ({ key: c.key, from: c.from, to: c.to }));
  });
  const importNewHosts = $derived(importPreview?.newAutomaticImageHosts || importPreview?.newImageHosts || []);
  const importRulesDisabled = $derived.by(() => {
    const p = importPreview;
    if (!p) return 0;
    if (typeof p.rulesDisabled === 'number') return p.rulesDisabled;
    if (typeof p.disabledRules === 'number') return p.disabledRules;
    return p.disabledRules?.length || 0;
  });
  const importRulesErrors = $derived.by(() => importPreview?.unresolvedRules || []);
  const importValid = $derived.by(() => Boolean(importPreview) && importPreview?.valid !== false && !importPreview?.errors?.length);
  const canApplyImport = $derived.by(() => Boolean(importDoc && importPreview && importValid && previewedKey === currentPreviewKey && !importApplyBusy));

  function unresolvedReason(): string {
    const p = importPreview;
    if (!p) return '';
    const parts: string[] = [];
    if (unresolvedMailboxIds().length) parts.push(t('settings.security.importUnresolvedMailbox', { ids: unresolvedMailboxIds().join(', ') }));
    if (unresolvedDestinationIds().length) parts.push(t('settings.security.importUnresolvedDestination', { ids: unresolvedDestinationIds().join(', ') }));
    return parts.join(' · ');
  }

  function destinationOptions(): { value: string; label: string }[] {
    return [{ value: '', label: t('settings.security.importMapKeep') }, ...destinations.map((d) => ({ value: d.id, label: `${d.name} (${d.kind})` }))];
  }

  function mailboxTargetOptions(): { value: string; label: string }[] {
    return [{ value: '', label: t('settings.security.importMapKeep') }, ...mailboxes.map((m) => ({ value: m.id, label: `${m.name} · ${m.email}` }))];
  }

  async function applyImport() {
    if (!importDoc || importApplyBusy) return;
    importApplyBusy = true;
    importError = '';
    try {
      await api.settings.importApply(importDoc, importOptions);
      importApplyOpen = false;
      importOpen = false;
      importDoc = null;
      importPreview = null;
      importFileName = '';
      app.toast({ title: t('settings.security.importSuccess'), variant: 'success' });
      await onChanged?.();
    } catch (err) {
      importApplyOpen = false;
      if (err instanceof ApiError && err.status === 422) {
        importError = localizeApiErrorWithCode(err) + (err.errors?.length ? ' · ' + err.errors.map((e) => `${e.field}: ${e.message}`).join('; ') : '');
        importPreview = { ...(importPreview || {}), valid: false, errors: err.errors };
      } else {
        importError = t('settings.security.importApplyFailed', { reason: localizeError(err) });
      }
    } finally {
      importApplyBusy = false;
    }
  }

  function fmt(iso?: string): string {
    if (!iso) return '—';
    try { return fmtDate(iso, 'yyyy-MM-dd HH:mm', ''); } catch { return iso; }
  }

  function shortAgent(ua?: string): string {
    if (!ua) return '—';
    return ua.length > 64 ? ua.slice(0, 61) + '…' : ua;
  }
</script>

<div class="flex flex-col gap-4">
  <section>
    <h2 class="mb-2 flex items-center gap-1.5 text-sm font-semibold">
      {t('settings.security.sessionLifetimeTitle')}
      <HintTip text={`${t('settings.security.freshAuthTitle')} · ${t('settings.security.freshAuthNote')}`} ariaLabel={t('common.helpLabel', { label: t('settings.security.sessionLifetimeTitle') })} />
    </h2>
    <RegistryFields
      keys={['security.sessionLifetimeHours', 'security.requireReauthForSensitive']}
      {response}
      {mailboxId}
      {mailboxes}
      bind:dirty={regDirty}
      {onSaved}
    />
  </section>

  <!-- Password -->
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <Lock class="size-4" aria-hidden="true" /> {t('settings.security.passwordTitle')}
        <HintTip text={t('auth.passwordHint')} ariaLabel={t('common.helpLabel', { label: t('settings.security.passwordTitle') })} />
      </h2>
      <Button variant="outline" size="sm" onclick={openPassword}>{t('settings.security.changePassword')}</Button>
    </div>
  </section>

  <!-- Sessions -->
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        {t('settings.security.sessionsTitle')}
        <HintTip text={`${t('settings.security.freshAuthTitle')} · ${t('settings.security.sessionLifetimeTitle')}`} ariaLabel={t('common.helpLabel', { label: t('settings.security.sessionsTitle') })} />
      </h2>
      <Button variant="ghost" size="sm" loading={sessionsLoading} onclick={loadSessions}><RefreshCw class="size-3.5" aria-hidden="true" /> {t('common.refresh')}</Button>
    </div>
    {#if sessionsError}
      <div class="banner banner-destructive mt-3" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span class="flex-1">{sessionsError}</span><Button variant="outline" size="sm" onclick={loadSessions}>{t('common.retry')}</Button></div>
    {:else if sessionsLoading && sessions.length === 0}
      <div class="mt-3 flex flex-col gap-2"><Skeleton className="h-10 w-full" /><Skeleton className="h-10 w-full" /></div>
    {:else if sessions.length === 0}
      <p class="mt-3 text-xs text-muted-foreground">{t('settings.security.noSessions')}</p>
    {:else}
      <ul class="mt-3 flex flex-col gap-2">
        {#each sessions as s (s.id)}
          <li class="flex flex-wrap items-center gap-2 rounded-md border border-border bg-muted/15 p-2.5 text-xs">
            <div class="min-w-0 flex-1">
              <div class="flex flex-wrap items-center gap-1.5">
                <span class="font-medium">{shortAgent(s.userAgent)}</span>
                {#if s.current}<Badge variant="success">{t('settings.security.currentSession')}</Badge>{/if}
              </div>
              <p class="mt-0.5 flex flex-wrap gap-x-3 gap-y-0.5 text-xs text-muted-foreground">
                <span>{t('settings.security.createdAt', { time: fmt(s.createdAt) })}</span>
                <span>{t('settings.security.lastSeen', { time: fmt(s.lastSeenAt) })}</span>
                <span>{t('settings.security.expiresAt', { time: fmt(s.expiresAt) })}</span>
              </p>
            </div>
            <Button variant="ghost" size="sm" disabled={s.current} onclick={() => { revokeTarget = s; revokeOpen = true; }}>
              <LogOut class="size-3.5" aria-hidden="true" /> {t('settings.security.revokeSession')}
            </Button>
          </li>
        {/each}
      </ul>
    {/if}
  </section>

  <!-- Master key -->
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <KeyRound class="size-4" aria-hidden="true" /> {t('settings.security.masterKeyTitle')}
        <HintTip text={t('settings.security.masterKeyIntro')} ariaLabel={t('common.helpLabel', { label: t('settings.security.masterKeyTitle') })} />
      </h2>
      <Button variant="outline" size="sm" onclick={openMasterKey}><RotateCw class="size-3.5" aria-hidden="true" /> {t('settings.security.masterKeyRotate')}</Button>
    </div>
    {#if mkFingerprint}
      <p class="mt-2 rounded-md border border-success-border bg-success-bg px-2.5 py-1.5 text-xs text-success-fg">{t('settings.security.masterKeyRotated')} · <span class="font-mono break-all">{mkFingerprint}</span></p>
    {/if}
  </section>

  <!-- Recovery credential -->
  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        {t('settings.security.recoveryTitle')}
        <HintTip text={t('settings.security.recoveryIntro')} ariaLabel={t('common.helpLabel', { label: t('settings.security.recoveryTitle') })} />
      </h2>
      <Button variant="outline" size="sm" onclick={openRenew}>{t('settings.security.renewRecovery')}</Button>
    </div>
  </section>

  <!-- Setup state -->
  <section class="panel">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        {t('settings.security.setupDisabled')}
        <HintTip text={t('settings.security.setupDisabledNote')} ariaLabel={t('common.helpLabel', { label: t('settings.security.setupDisabled') })} />
      </h2>
      {#if setupStatus}
        <Badge variant={setupStatus.setupDisabled ? 'success' : 'warning'}>{setupStatus.setupDisabled ? t('common.enabled') : t('common.disabled')}</Badge>
      {:else}
        <Badge variant="outline">{t('common.unknown')}</Badge>
      {/if}
    </div>
  </section>

  <!-- Export / import -->
  <section class="panel">
    <h2 class="flex items-center gap-1.5 text-sm font-semibold">
      {t('settings.exportImport')}
      <HintTip text={t('settings.security.exportIntro')} ariaLabel={t('common.helpLabel', { label: t('settings.exportImport') })} />
    </h2>
    <div class="mt-3 grid gap-3 sm:grid-cols-2">
      <div class="rounded-lg border border-border p-3">
        <h3 class="flex items-center gap-1.5 text-xs font-semibold"><Download class="size-3.5" aria-hidden="true" /> {t('settings.security.exportTitle')}</h3>
        <label class="mt-2 flex items-start gap-2 text-xs">
          <Checkbox checked={exportIncludeExceptions} onCheckedChange={(v) => { exportIncludeExceptions = v; }} ariaLabel={t('settings.security.exportIncludeExceptions')} />
          <span>{t('settings.security.exportIncludeExceptions')}</span>
        </label>
        <Button variant="outline" size="sm" className="mt-3" loading={exporting} onclick={exportPreferences}>
          {#if !exporting}<Download class="size-3.5" aria-hidden="true" />{/if}
          {exporting ? t('settings.security.exporting') : t('settings.security.exportDownload')}
        </Button>
      </div>
      <div class="rounded-lg border border-border p-3">
        <h3 class="flex items-center gap-1.5 text-xs font-semibold">
          <Upload class="size-3.5" aria-hidden="true" /> {t('settings.security.importTitle')}
          <HintTip text={t('settings.security.importIntro')} ariaLabel={t('common.helpLabel', { label: t('settings.security.importTitle') })} />
        </h3>
        <Button variant="outline" size="sm" className="mt-3" onclick={openImport}><FileJson class="size-3.5" aria-hidden="true" /> {t('settings.security.importPreview')}</Button>
      </div>
    </div>
  </section>
</div>

<!-- Password dialog -->
<Dialog bind:open={pwOpen} title={t('settings.security.changePassword')} description={t('settings.security.passwordTitle')} size="sm">
  <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void changePassword(); }}>
    {#if pwError}<div class="banner banner-destructive" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{pwError}</span></div>{/if}
    <label class="flex flex-col gap-1">
      <span class="label-text">{t('auth.currentPassword')}</span>
      <Input type={showPw ? 'text' : 'password'} autocomplete="current-password" bind:value={currentPw} invalid={Boolean(pwFieldErrors.currentPassword)} aria-label={t('auth.currentPassword')} />
      {#if pwFieldErrors.currentPassword}<p class="field-error">{pwFieldErrors.currentPassword}</p>{/if}
    </label>
    <label class="flex flex-col gap-1">
      <span class="label-text">{t('auth.newPassword')}</span>
      <Input type={showPw ? 'text' : 'password'} autocomplete="new-password" bind:value={newPw} invalid={Boolean(pwFieldErrors.newPassword)} aria-label={t('auth.newPassword')} />
      {#if pwFieldErrors.newPassword}<p class="field-error">{pwFieldErrors.newPassword}</p>{:else}<p class="text-xs text-muted-foreground">{t('auth.passwordHint')}</p>{/if}
    </label>
    <label class="flex flex-col gap-1">
      <span class="label-text">{t('auth.confirmNewPassword')}</span>
      <Input type={showPw ? 'text' : 'password'} autocomplete="new-password" bind:value={confirmPw} invalid={Boolean(pwFieldErrors.confirmPassword)} aria-label={t('auth.confirmNewPassword')} />
      {#if pwFieldErrors.confirmPassword}<p class="field-error">{pwFieldErrors.confirmPassword}</p>{/if}
    </label>
    <label class="flex items-center gap-2 text-xs"><Checkbox checked={showPw} onCheckedChange={(v) => { showPw = v; }} ariaLabel={t('common.showAdvanced')} /><span>{showPw ? t('common.hideAdvanced') : t('common.showAdvanced')}</span></label>
    <div class="flex justify-end gap-2"><Button variant="ghost" type="button" disabled={changingPw} onclick={() => { pwOpen = false; }}>{t('common.cancel')}</Button><Button variant="primary" type="submit" loading={changingPw}>{t('settings.security.changePassword')}</Button></div>
  </form>
</Dialog>

<!-- Master key dialog -->
<Dialog bind:open={mkOpen} title={t('settings.security.masterKeyTitle')} description={t('settings.security.masterKeyIntro')} size="md">
  <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void rotateMasterKey(); }}>
    {#if mkError}<div class="banner banner-destructive" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{mkError}</span></div>{/if}
    <div class="banner banner-warning"><TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('settings.security.masterKeyConfirmBody')}</span></div>
    <div class="inline-flex w-fit rounded-lg bg-muted p-0.5" role="group" aria-label={t('settings.security.masterKeyTitle')}>
      <button type="button" class="rounded-md px-3 py-1.5 text-xs font-medium" aria-pressed={mkMode === 'generate'} class:bg-background={mkMode === 'generate'} class:shadow-xs={mkMode === 'generate'} onclick={() => { mkMode = 'generate'; mkError = ''; }}>{t('settings.security.masterKeyGenerate')}</button>
      <button type="button" class="rounded-md px-3 py-1.5 text-xs font-medium" aria-pressed={mkMode === 'import'} class:bg-background={mkMode === 'import'} class:shadow-xs={mkMode === 'import'} onclick={() => { mkMode = 'import'; mkError = ''; }}>{t('settings.security.masterKeyImport')}</button>
    </div>
    {#if mkMode === 'import'}
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.security.masterKeyInput')}</span>
        <Textarea rows={3} bind:value={mkKey} placeholder="base64…" aria-label={t('settings.security.masterKeyInput')} />
      </label>
    {:else}
      <p class="rounded-md border border-border bg-muted/25 p-2.5 text-xs text-muted-foreground">{t('settings.security.masterKeyGenerate')} · {t('settings.security.masterKeyConfirmBody')}</p>
    {/if}
    <div class="flex justify-end gap-2">
      <Button variant="ghost" type="button" disabled={mkBusy} onclick={() => { mkOpen = false; }}>{t('common.cancel')}</Button>
      <Button variant="primary" type="submit" loading={mkBusy}>{t('settings.security.masterKeyRotate')}</Button>
    </div>
  </form>
</Dialog>

<!-- Recovery renew password dialog -->
<Dialog bind:open={renewOpen} title={t('settings.security.renewRecovery')} description={t('settings.security.renewConfirmBody')} size="sm">
  <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void renewRecovery(); }}>
    {#if renewError}<div class="banner banner-destructive" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{renewError}</span></div>{/if}
    <div class="banner banner-warning"><TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('settings.security.renewConfirmBody')}</span></div>
    <label class="flex flex-col gap-1">
      <span class="label-text">{t('auth.currentPassword')}</span>
      <Input type="password" autocomplete="current-password" bind:value={renewPw} aria-label={t('auth.currentPassword')} />
    </label>
    <div class="flex justify-end gap-2">
      <Button variant="ghost" type="button" disabled={renewBusy} onclick={() => { renewOpen = false; }}>{t('common.cancel')}</Button>
      <Button variant="primary" type="submit" loading={renewBusy}>{renewBusy ? t('settings.security.renewingRecovery') : t('settings.security.renewRecovery')}</Button>
    </div>
  </form>
</Dialog>

<!-- New recovery credential shown once -->
<Dialog bind:open={recoveryDialogOpen} title={t('settings.security.newRecoveryCredential')} description={t('settings.security.recoveryIntro')} size="md" onOpenChange={(o) => { if (!o && !recoveryAck) recoveryDialogOpen = true; }}>
  <div class="flex flex-col gap-3">
    <div class="banner banner-warning"><TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('setup.recoveryShownOnce')}</span></div>
    <pre class="scroll-area break-all rounded-md border border-border bg-muted/30 p-3 font-mono text-xs">{recoveryCredential}</pre>
    <Button variant="outline" size="sm" className="self-start" onclick={copyRecovery}>
      {#if recoveryCopied}<CheckCircle2 class="size-3.5" aria-hidden="true" />{:else}<Copy class="size-3.5" aria-hidden="true" />{/if}
      {recoveryCopied ? t('common.copied') : t('setup.copyCredential')}
    </Button>
    <label class="flex items-start gap-2 rounded-md border border-border p-2.5 text-xs">
      <Checkbox bind:checked={recoveryAck} ariaLabel={t('setup.recoverySaved')} />
      <span>{t('setup.recoverySaved')}</span>
    </label>
    <div class="flex justify-end">
      <Button variant="primary" disabled={!recoveryAck} onclick={closeRecoveryDialog}>{t('common.done')}</Button>
    </div>
  </div>
</Dialog>

<!-- Import dialog -->
<Dialog bind:open={importOpen} title={t('settings.security.importTitle')} description={t('settings.security.importIntro')} size="lg">
  <div class="flex flex-col gap-3">
    {#if importError}<div class="banner banner-destructive" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{importError}</span></div>{/if}
    <div class="flex flex-wrap items-end gap-2">
      <label class="flex flex-1 flex-col gap-1">
        <span class="label-text">{t('settings.security.importFile')}</span>
        <input type="file" accept="application/json,.json" class="input cursor-pointer py-1.5 text-xs" onchange={onImportFile} aria-label={t('settings.security.importFile')} />
      </label>
      {#if importFileName}<Badge variant="outline" className="mb-1.5 max-w-full truncate">{importFileName}</Badge>{/if}
    </div>
    {#if importFileError}<p class="field-error" role="alert">{importFileError}</p>{/if}
    <label class="flex items-start gap-2 text-xs">
      <Checkbox checked={importIncludeExceptions} onCheckedChange={(v) => { importIncludeExceptions = v; }} ariaLabel={t('settings.security.importIncludeExceptions')} />
      <span>{t('settings.security.importIncludeExceptions')}</span>
    </label>
    <div class="flex flex-wrap items-center gap-2">
      <Button variant="outline" size="sm" loading={importPreviewBusy} disabled={!importDoc} onclick={previewImport}>
        <Eye class="size-3.5" aria-hidden="true" /> {importPreviewBusy ? t('settings.security.importingPreview') : t('settings.security.importPreview')}
      </Button>
      {#if importFileName}<span class="text-xs text-muted-foreground">{t('settings.security.importChooseFile')}: {importFileName}</span>{/if}
    </div>

    {#if importPreview}
      {#if !importValid && importPreview.errors?.length}
        <div class="banner banner-destructive" role="alert">
          <CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
          <ul class="flex flex-col gap-0.5 text-xs">
            {#each importPreview.errors as e, i (e.field + i)}
              <li><span class="font-mono">{e.field}</span>: {e.message}</li>
            {/each}
          </ul>
        </div>
      {/if}
      <div class={importPreview.valid === false ? 'banner banner-destructive' : 'banner banner-success'} role="status">
        {#if importPreview.valid === false}<CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('settings.security.importInvalid')}</span>
        {:else}<CheckCircle2 class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('settings.security.importPreview')}: {importChanges.length}</span>{/if}
      </div>

      {#if importNewHosts.length > 0}
        <div class="rounded-md border border-warning-border bg-warning-bg p-2.5 text-xs text-warning-fg" role="status">
          <p class="flex items-center gap-1.5 font-semibold"><TriangleAlert class="size-3.5 shrink-0" aria-hidden="true" /> {t('settings.security.importNewHosts')}</p>
          <ul class="mt-1 flex flex-wrap gap-1">{#each importNewHosts as h (h)}<li class="rounded-full border border-warning-border bg-background/60 px-2 py-0.5 font-mono text-xs">{h}</li>{/each}</ul>
        </div>
      {:else}
        <p class="text-xs text-muted-foreground">{t('settings.security.importNoNewHosts')}</p>
      {/if}

      {#if importChanges.length > 0}
        <details class="rounded-md border border-border p-2.5 text-xs">
          <summary class="cursor-pointer font-medium">{t('settings.security.importPreview')} · {importChanges.length}</summary>
          <ul class="mt-2 flex max-h-44 flex-col gap-1 overflow-y-auto">
            {#each importChanges.slice(0, 60) as c, i (c.key + i)}
              <li class="rounded border border-border px-2 py-1 font-mono text-xs break-all">{c.key}{#if c.from !== undefined || c.to !== undefined}: <span class="text-muted-foreground">{JSON.stringify(c.from)}</span> → {JSON.stringify(c.to)}{/if}</li>
            {/each}
          </ul>
        </details>
      {/if}

      {#if unresolvedMailboxIds().length > 0}
        <div class="rounded-md border border-warning-border bg-warning-bg/40 p-2.5">
          <p class="mb-1.5 text-xs font-semibold text-warning-fg">{t('settings.security.importMapMailbox')}</p>
          <div class="flex flex-col gap-2">
            {#each unresolvedMailboxIds() as id (id)}
              <label class="grid gap-1 sm:grid-cols-[1fr_1fr] sm:items-center">
                <span class="font-mono text-xs break-all">{id}</span>
                <Select value={mailboxMap[id] || ''} options={mailboxTargetOptions()} ariaLabel={`${t('settings.security.importMapMailbox')} ${id}`} onValueChange={(v) => { mailboxMap = { ...mailboxMap, [id]: v }; }} />
              </label>
            {/each}
          </div>
        </div>
      {/if}

      {#if unresolvedDestinationIds().length > 0}
        <div class="rounded-md border border-warning-border bg-warning-bg/40 p-2.5">
          <p class="mb-1.5 text-xs font-semibold text-warning-fg">{t('settings.security.importMapDestination')}</p>
          {#if destinations.length === 0}
            <p class="text-xs text-muted-foreground">{t('settings.notifications.noDestinations')}</p>
          {:else}
            <div class="flex flex-col gap-2">
              {#each unresolvedDestinationIds() as id (id)}
                <label class="grid gap-1 sm:grid-cols-[1fr_1fr] sm:items-center">
                  <span class="font-mono text-xs break-all">{id}</span>
                  <Select value={destinationMap[id] || ''} options={destinationOptions()} ariaLabel={`${t('settings.security.importMapDestination')} ${id}`} onValueChange={(v) => { destinationMap = { ...destinationMap, [id]: v }; }} />
                </label>
              {/each}
            </div>
          {/if}
        </div>
      {/if}

      {#if importRulesDisabled > 0}
        <div class="banner banner-warning" role="status"><TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('settings.security.importDisabledRules', { count: importRulesDisabled })}</span></div>
      {/if}
      {#if importRulesErrors.length > 0}
        <ul class="flex flex-col gap-1 text-xs text-warning-fg">
          {#each importRulesErrors as r, i ((r.id || '') + i)}<li>{r.name || r.id}: {r.reason}</li>{/each}
        </ul>
      {/if}
      {#if previewedKey !== currentPreviewKey}
        <p class="text-xs text-warning-fg">{t('settings.security.importRePreview')}</p>
      {/if}
      {#if previewedKey === currentPreviewKey && importValid && unresolvedMailboxIds().length + unresolvedDestinationIds().length > 0}
        <p class="text-xs text-muted-foreground">{t('settings.security.importUnresolved')} · {unresolvedReason()}</p>
      {/if}
    {/if}

    <div class="flex flex-wrap justify-end gap-2 border-t border-border pt-3">
      <Button variant="ghost" disabled={importApplyBusy} onclick={() => { importOpen = false; }}>{t('common.cancel')}</Button>
      <Button variant="primary" loading={importApplyBusy} disabled={!canApplyImport} onclick={() => { importApplyOpen = true; }}>
        {t('settings.security.importApply')}
      </Button>
    </div>
  </div>
</Dialog>

<AlertDialog
  bind:open={importApplyOpen}
  title={t('settings.security.importConfirmTitle')}
  description={t('settings.security.importConfirmBody')}
  confirmLabel={t('settings.security.importConfirm')}
  pending={importApplyBusy}
  onConfirm={applyImport}
  onCancel={() => { importApplyOpen = false; }}
/>

<AlertDialog
  bind:open={revokeOpen}
  title={t('settings.security.revokeConfirmTitle')}
  description={t('settings.security.revokeConfirmBody')}
  confirmLabel={t('settings.security.revokeSession')}
  destructive
  pending={revoking}
  onConfirm={revokeSession}
  onCancel={() => { revokeTarget = null; revokeOpen = false; }}
/>


