<script lang="ts">
  import { onMount } from 'svelte';
  import { ApiError, api, type InstanceResponse, type StatusResponse, type ValidationCheck } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { statusStore } from '$lib/status.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import SettingsCard from '$lib/components/settings/SettingsCard.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import {
    Database, Play, CheckCircle2, CircleAlert, LoaderCircle, RefreshCw, Lock, ServerCog
  } from '@lucide/svelte';

  let instance = $state<InstanceResponse | null>(null);
  let status = $state<StatusResponse | null>(null);
  let loading = $state(true);
  let loadError = $state('');

  let sqlitePath = $state('');

  let testing = $state(false);
  let applying = $state(false);
  let actionError = $state('');
  let fieldErrors = $state<Record<string, string>>({});
  let checks = $state<ValidationCheck[]>([]);
  let lastAction = $state<'' | 'test' | 'apply'>('');
  let applyOpen = $state(false);
  let appliedAt = $state('');

  const workersPaused = $derived(Boolean(status?.workersPaused));

  onMount(() => { void load(); });

  async function load() {
    loading = true;
    loadError = '';
    try {
      const [inst, st] = await Promise.all([api.instance.get(), statusStore.refresh().catch(() => null)]);
      instance = inst;
      status = st;
      const db = inst.database;
      sqlitePath = db.sqlitePath || '';
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
    }
  }

  function buildInput() {
    return { sqlitePath: sqlitePath.trim() };
  }

  function validate(): boolean {
    const errs: Record<string, string> = {};
    if (!sqlitePath.trim()) errs.sqlitePath = t('common.required');
    fieldErrors = errs;
    return Object.keys(errs).length === 0;
  }

  async function testDatabase() {
    if (testing) return;
    actionError = '';
    checks = [];
    lastAction = '';
    if (!validate()) return;
    testing = true;
    try {
      const res = await api.database.test(buildInput());
      checks = res.checks || [];
      lastAction = 'test';
      if (!res.ok) actionError = t('settings.database.testFailed');
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        fieldErrors = err.fieldErrors();
        actionError = localizeApiErrorWithCode(err);
      } else {
        actionError = t('settings.database.testFailed') + ': ' + localizeError(err);
      }
    } finally {
      testing = false;
    }
  }

  function askApply() {
    actionError = '';
    if (!validate()) return;
    applyOpen = true;
  }

  async function applyDatabase() {
    if (applying) return;
    applying = true;
    actionError = '';
    try {
      const res = await api.database.apply(buildInput());
      if (res.checks) checks = res.checks;
      lastAction = 'apply';
      applyOpen = false;
      appliedAt = new Date().toISOString();
      app.toast({ title: t('settings.database.applied'), variant: 'success' });
      await load();
    } catch (err) {
      applyOpen = false;
      if (err instanceof ApiError && err.status === 422) {
        fieldErrors = err.fieldErrors();
        actionError = localizeApiErrorWithCode(err);
      } else {
        actionError = t('settings.database.applyFailed', { reason: localizeError(err) });
      }
    } finally {
      applying = false;
    }
  }

  const allChecksOk = $derived(checks.length > 0 && checks.every((c) => c.ok));
</script>

<div class="flex flex-col gap-4">
  {#if loadError}
    <Banner variant="destructive">
      {#snippet actions()}<Button variant="outline" size="sm" onclick={load}>{t('common.retry')}</Button>{/snippet}
      <span class="flex-1">{loadError}</span>
    </Banner>
  {:else if loading && !instance}
    <div class="flex flex-col gap-3"><Skeleton className="h-24 w-full" /><Skeleton className="h-48 w-full" /></div>
  {:else if instance}
    <Banner variant="warning" role="note">
      <div class="flex flex-col gap-0.5 text-xs">
        <span class="font-medium">{t('settings.database.maintenanceNotice')}</span>
        <span>{t('settings.database.pauseWorkersFirst')}</span>
      </div>
    </Banner>

    <SettingsCard id="system-database" title={t('settings.database.title')}>
      {#snippet icon()}<Database class="size-4" aria-hidden="true" />{/snippet}
      {#snippet actions()}
        <Badge variant="primary" className="font-mono">SQLite</Badge>
        {#if workersPaused}<Badge variant="warning">{t('settings.maintenance.workersPaused')}</Badge>{/if}
        <Button variant="ghost" size="sm" loading={loading} onclick={load}><RefreshCw class="size-3.5" aria-hidden="true" /> {t('common.refresh')}</Button>
      {/snippet}

      {#if actionError}
        <Banner variant="destructive">{actionError}</Banner>
      {/if}
      {#if appliedAt}
        <Banner variant="success">{t('settings.database.applied')}</Banner>
      {/if}

      <div class="mt-3 flex flex-col gap-2">
        <h3 class="flex items-center gap-1.5 text-xs font-semibold"><ServerCog class="size-3.5" aria-hidden="true" /> {t('settings.database.sqliteTitle')}</h3>
        <div class="flex flex-col gap-1">
          <div class="flex items-center gap-1.5">
            <label class="label-text" for="database-sqlite-path">{t('settings.database.sqlitePath')}</label>
            <HintTip text={t('settings.database.sqlitePathHint')} ariaLabel={t('common.helpLabel', { label: t('settings.database.sqlitePath') })} />
          </div>
          <Input id="database-sqlite-path" bind:value={sqlitePath} invalid={Boolean(fieldErrors.sqlitePath)} placeholder="/var/lib/mail/mail.db" className="font-mono" aria-label={t('settings.database.sqlitePath')} />
          {#if fieldErrors.sqlitePath}<p class="field-error">{fieldErrors.sqlitePath}</p>{/if}
        </div>
      </div>
      {#snippet footer()}
        <Button variant="outline" loading={testing} disabled={applying} onclick={testDatabase}>
          {#if !testing}<Play class="size-3.5" aria-hidden="true" />{/if}
          {testing ? t('settings.database.testing') : t('settings.database.test')}
        </Button>
        <Button variant="primary" loading={applying} disabled={testing} onclick={askApply}>
          {applying ? t('settings.database.applying') : t('settings.database.apply')}
        </Button>
      {/snippet}
    </SettingsCard>

    {#if checks.length > 0 || lastAction}
      <SettingsCard id="system-database-checks" title={t('settings.database.checks')}>
        {#snippet actions()}
          {#if checks.length > 0}
            <Badge variant={allChecksOk ? 'success' : 'destructive'}>{allChecksOk ? t('settings.database.testOk') : t('settings.database.testFailed')}</Badge>
          {/if}
        {/snippet}
        {#if checks.length === 0}
          <p class="text-xs text-muted-foreground">{t('settings.database.noChecks')}</p>
        {:else}
          <ul class="divide-y divide-border border-t border-border">
            {#each checks as c, i (c.name + i)}
              <li class="flex items-start gap-2 py-2 text-xs">
                {#if c.ok}<CheckCircle2 class="mt-0.5 size-4 shrink-0 text-success-fg" aria-hidden="true" />{:else}<CircleAlert class="mt-0.5 size-4 shrink-0 text-destructive" aria-hidden="true" />{/if}
                <div class="min-w-0 flex-1">
                  <p class="font-medium">{c.name}</p>
                  <p class="mt-0.5 break-words text-xs text-muted-foreground">{c.message}</p>
                </div>
              </li>
            {/each}
          </ul>
        {/if}
      </SettingsCard>
    {/if}
  {/if}
</div>

<AlertDialog
  bind:open={applyOpen}
  title={t('settings.database.applyConfirmTitle')}
  description={t('settings.database.applyConfirmBody')}
  confirmLabel={t('settings.database.apply')}
  destructive
  pending={applying}
  onConfirm={applyDatabase}
/>
