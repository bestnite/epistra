<script lang="ts">
  import { onMount } from 'svelte';
  import { ApiError, api, type InstanceResponse, type StatusResponse, type ValidationCheck } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { cn } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Textarea from '$lib/components/ui/Textarea.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import {
    Database, Play, CheckCircle2, CircleAlert, LoaderCircle, RefreshCw, TriangleAlert, Info,
    ShieldAlert, Lock, ServerCog
  } from '@lucide/svelte';

  let instance = $state<InstanceResponse | null>(null);
  let status = $state<StatusResponse | null>(null);
  let loading = $state(true);
  let loadError = $state('');

  let sqlitePath = $state('');
  let pgHost = $state('');
  let pgPort = $state(5432);
  let pgDatabase = $state('');
  let pgUser = $state('');
  let pgSslMode = $state('verify-full');
  let pgCaCert = $state('');
  let pgTimeout = $state(10);
  let pgPool = $state(5);
  let password = $state('');
  let approvePrivate = $state(false);

  let testing = $state(false);
  let applying = $state(false);
  let actionError = $state('');
  let fieldErrors = $state<Record<string, string>>({});
  let checks = $state<ValidationCheck[]>([]);
  let lastAction = $state<'' | 'test' | 'apply'>('');
  let applyOpen = $state(false);
  let appliedAt = $state('');
  let caConfigured = $state(false);

  const engine = $derived(instance?.database?.engine || 'sqlite');
  const isPostgres = $derived(engine === 'postgres' || engine === 'postgresql');
  const workersPaused = $derived(Boolean(status?.workersPaused));
  const sslOptions = $derived([
    { value: 'verify-full', label: t('option.verify-full') },
    { value: 'verify-ca', label: t('option.verify-ca') }
  ]);

  onMount(() => { void load(); });

  async function load() {
    loading = true;
    loadError = '';
    try {
      const [inst, st] = await Promise.all([api.instance.get(), api.status().catch(() => null)]);
      instance = inst;
      status = st;
      const db = inst.database;
      if (db.engine === 'sqlite') {
        sqlitePath = db.sqlitePath || '';
      } else {
        const pg = db.postgres || {};
        pgHost = pg.host || '';
        pgPort = pg.port || 5432;
        pgDatabase = pg.database || '';
        pgUser = pg.user || '';
        pgSslMode = pg.sslMode || 'verify-full';
        pgTimeout = pg.connectTimeoutSeconds || 10;
        pgPool = pg.poolSize || 5;
        caConfigured = Boolean(pg.caCertConfigured);
      }
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
    }
  }

  function buildInput() {
    const postgres = isPostgres ? {
      host: pgHost.trim(),
      port: Number(pgPort),
      database: pgDatabase.trim(),
      user: pgUser.trim(),
      sslMode: pgSslMode,
      caCert: pgCaCert.trim() || undefined,
      connectTimeoutSeconds: Number(pgTimeout),
      poolSize: Number(pgPool)
    } : undefined;
    return {
      engine,
      sqlitePath: isPostgres ? undefined : sqlitePath.trim(),
      postgres,
      password: password || undefined,
      approvePrivate
    };
  }

  function validate(): boolean {
    const errs: Record<string, string> = {};
    if (isPostgres) {
      if (!pgHost.trim()) errs.host = t('common.required');
      const port = Number(pgPort);
      if (!Number.isInteger(port) || port < 1 || port > 65535) errs.port = t('settings.database.invalidPort');
      if (!pgDatabase.trim()) errs.database = t('common.required');
      if (!pgUser.trim()) errs.user = t('common.required');
      const timeout = Number(pgTimeout);
      if (!Number.isInteger(timeout) || timeout < 1 || timeout > 120) errs.timeout = t('settings.invalidNumber', { min: 1, max: 120 });
      const pool = Number(pgPool);
      if (!Number.isInteger(pool) || pool < 1 || pool > 64) errs.pool = t('settings.invalidNumber', { min: 1, max: 64 });
    } else if (!sqlitePath.trim()) {
      errs.sqlitePath = t('common.required');
    }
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
      password = '';
      pgCaCert = '';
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
    <div class="banner banner-destructive" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span class="flex-1">{loadError}</span><Button variant="outline" size="sm" onclick={load}>{t('common.retry')}</Button></div>
  {:else if loading && !instance}
    <div class="flex flex-col gap-3"><Skeleton className="h-24 w-full" /><Skeleton className="h-48 w-full" /></div>
  {:else if instance}
    <div class="banner banner-warning" role="note">
      <TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <div class="flex flex-col gap-0.5 text-[11px]">
        <span class="font-medium">{t('settings.database.maintenanceNotice')}</span>
        <span>{t('settings.database.sameEngineOnly')} · {t('settings.database.pauseWorkersFirst')}</span>
      </div>
    </div>

    <section class="panel">
      <div class="flex flex-wrap items-start justify-between gap-2">
        <div>
          <h2 class="flex items-center gap-1.5 text-sm font-semibold"><Database class="size-4" aria-hidden="true" /> {t('settings.database.title')}</h2>
          <p class="mt-0.5 text-[11px] text-muted-foreground">{t('settings.database.engineFixed', { engine: engine === 'sqlite' ? 'SQLite' : 'PostgreSQL' })}</p>
        </div>
        <div class="flex flex-wrap items-center gap-1.5">
          <Badge variant="primary" className="font-mono">{engine === 'sqlite' ? 'SQLite' : 'PostgreSQL'}</Badge>
          {#if workersPaused}<Badge variant="warning">{t('settings.maintenance.workersPaused')}</Badge>{/if}
          <Button variant="ghost" size="sm" loading={loading} onclick={load}><RefreshCw class="size-3.5" aria-hidden="true" /> {t('common.refresh')}</Button>
        </div>
      </div>

      {#if actionError}
        <div class="banner banner-destructive mt-3" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{actionError}</span></div>
      {/if}
      {#if appliedAt}
        <div class="banner banner-success mt-3" role="status"><CheckCircle2 class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('settings.database.applied')}</span></div>
      {/if}

      {#if !isPostgres}
        <div class="mt-3 flex flex-col gap-2">
          <h3 class="flex items-center gap-1.5 text-xs font-semibold"><ServerCog class="size-3.5" aria-hidden="true" /> {t('settings.database.sqliteTitle')}</h3>
          <label class="flex flex-col gap-1">
            <span class="label-text">{t('settings.database.sqlitePath')}</span>
            <Input bind:value={sqlitePath} invalid={Boolean(fieldErrors.sqlitePath || fieldErrors.sqlitePath)} placeholder="/var/lib/mail/mail.db" className="font-mono" aria-label={t('settings.database.sqlitePath')} />
            {#if fieldErrors.sqlitePath}<p class="field-error">{fieldErrors.sqlitePath}</p>{:else}<span class="text-[10.5px] text-muted-foreground">{t('settings.database.sqlitePathHint')}</span>{/if}
          </label>
        </div>
      {:else}
        <div class="mt-3 flex flex-col gap-3">
          <h3 class="flex items-center gap-1.5 text-xs font-semibold"><ServerCog class="size-3.5" aria-hidden="true" /> {t('settings.database.postgresTitle')}</h3>
          <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
            <label class="flex flex-col gap-1 lg:col-span-2">
              <span class="label-text">{t('settings.database.host')}</span>
              <Input bind:value={pgHost} invalid={Boolean(fieldErrors.host)} placeholder="db.internal.example" className="font-mono" aria-label={t('settings.database.host')} />
              {#if fieldErrors.host}<p class="field-error">{fieldErrors.host}</p>{/if}
            </label>
            <label class="flex flex-col gap-1">
              <span class="label-text">{t('settings.database.port')}</span>
              <Input type="number" min={1} max={65535} bind:value={pgPort} invalid={Boolean(fieldErrors.port)} aria-label={t('settings.database.port')} />
              {#if fieldErrors.port}<p class="field-error">{fieldErrors.port}</p>{/if}
            </label>
            <label class="flex flex-col gap-1">
              <span class="label-text">{t('settings.database.name')}</span>
              <Input bind:value={pgDatabase} invalid={Boolean(fieldErrors.database)} aria-label={t('settings.database.name')} />
              {#if fieldErrors.database}<p class="field-error">{fieldErrors.database}</p>{/if}
            </label>
            <label class="flex flex-col gap-1">
              <span class="label-text">{t('settings.database.user')}</span>
              <Input bind:value={pgUser} invalid={Boolean(fieldErrors.user)} autocomplete="username" aria-label={t('settings.database.user')} />
              {#if fieldErrors.user}<p class="field-error">{fieldErrors.user}</p>{/if}
            </label>
            <label class="flex flex-col gap-1">
              <span class="label-text">{t('settings.database.password')}</span>
              <Input type="password" autocomplete="new-password" bind:value={password} placeholder={t('settings.database.passwordKeep')} aria-label={t('settings.database.password')} />
              <span class="text-[10.5px] text-muted-foreground">{t('settings.database.passwordKeep')}</span>
            </label>
            <label class="flex flex-col gap-1">
              <span class="label-text">{t('settings.database.sslMode')}</span>
              <div class="flex items-center gap-2">
                <div class="min-w-0 flex-1">
                  <select class="select-trigger w-full" value={pgSslMode} onchange={(e) => { pgSslMode = (e.currentTarget as HTMLSelectElement).value; }} aria-label={t('settings.database.sslMode')}>
                    {#each sslOptions as opt (opt.value)}
                      <option value={opt.value}>{opt.label}</option>
                    {/each}
                  </select>
                </div>
              </div>
              <span class="flex items-center gap-1 text-[10.5px] text-muted-foreground"><Lock class="size-3" aria-hidden="true" /> {t('settings.database.tlsOnly')}</span>
              {#if fieldErrors.sslMode}<span class="field-error">{fieldErrors.sslMode}</span>{/if}
            </label>
            <label class="flex flex-col gap-1">
              <span class="label-text">{t('settings.database.timeout')}</span>
              <Input type="number" min={1} max={120} bind:value={pgTimeout} invalid={Boolean(fieldErrors.timeout)} aria-label={t('settings.database.timeout')} />
              {#if fieldErrors.timeout}<p class="field-error">{fieldErrors.timeout}</p>{/if}
            </label>
            <label class="flex flex-col gap-1">
              <span class="label-text">{t('settings.database.poolSize')}</span>
              <Input type="number" min={1} max={64} bind:value={pgPool} invalid={Boolean(fieldErrors.pool)} aria-label={t('settings.database.poolSize')} />
              {#if fieldErrors.pool}<p class="field-error">{fieldErrors.pool}</p>{/if}
            </label>
          </div>
          <label class="flex flex-col gap-1">
            <span class="label-text flex items-center gap-1.5">
              {t('settings.database.caCert')}
              {#if caConfigured}<Badge variant="success">{t('settings.database.caConfigured')}</Badge>{/if}
            </span>
            <Textarea rows={4} bind:value={pgCaCert} invalid={Boolean(fieldErrors.caCert)} placeholder="-----BEGIN CERTIFICATE-----&#10;…&#10;-----END CERTIFICATE-----" className="font-mono text-xs" aria-label={t('settings.database.caCert')} />
            {#if fieldErrors.caCert}<p class="field-error">{fieldErrors.caCert}</p>{/if}
            <span class="text-[10.5px] text-muted-foreground">{t('settings.database.caCert')} · {t('settings.database.tlsOnly')}</span>
          </label>
        </div>
      {/if}

      {#if isPostgres}
        <div class="mt-3 rounded-lg border border-warning-border bg-warning-bg/40 p-3">
          <label class="flex items-start gap-2 text-xs">
            <Checkbox checked={approvePrivate} onCheckedChange={(v) => { approvePrivate = v; }} ariaLabel={t('settings.database.approvePrivate')} />
            <span>
              <span class="block font-medium">{t('settings.database.approvePrivate')}</span>
              <span class="mt-0.5 block text-[11px] text-warning-fg">{t('settings.database.approvePrivateHint')}</span>
            </span>
          </label>
        </div>
      {/if}

      <div class="mt-3 flex flex-wrap items-center gap-2 border-t border-border pt-3">
        {#if isPostgres}<p class="mr-auto flex items-start gap-1.5 text-[11px] text-muted-foreground"><Info class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" /><span>{t('settings.database.privateRequired')}</span></p>{/if}
        <Button variant="outline" loading={testing} disabled={applying} onclick={testDatabase}>
          {#if !testing}<Play class="size-3.5" aria-hidden="true" />{/if}
          {testing ? t('settings.database.testing') : t('settings.database.test')}
        </Button>
        <Button variant="primary" loading={applying} disabled={testing} onclick={askApply}>
          {applying ? t('settings.database.applying') : t('settings.database.apply')}
        </Button>
      </div>
    </section>

    {#if checks.length > 0 || lastAction}
      <section class="panel">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <h2 class="text-sm font-semibold">{t('settings.database.checks')}</h2>
          {#if checks.length > 0}
            <Badge variant={allChecksOk ? 'success' : 'destructive'}>{allChecksOk ? t('settings.database.testOk') : t('settings.database.testFailed')}</Badge>
          {/if}
        </div>
        {#if checks.length === 0}
          <p class="mt-2 text-xs text-muted-foreground">{t('settings.database.noChecks')}</p>
        {:else}
          <ul class="mt-2 flex flex-col gap-1.5">
            {#each checks as c, i (c.name + i)}
              <li class={cn('flex items-start gap-2 rounded-md border p-2 text-xs', c.ok ? 'border-success-border bg-success-bg/60' : 'border-destructive/40 bg-destructive/5')}>
                {#if c.ok}<CheckCircle2 class="mt-0.5 size-4 shrink-0 text-success-fg" aria-hidden="true" />{:else}<CircleAlert class="mt-0.5 size-4 shrink-0 text-destructive" aria-hidden="true" />{/if}
                <div class="min-w-0 flex-1">
                  <p class="font-medium">{c.name === 'connectivity' ? t('settings.database.checkConnectivity') : c.name === 'permissions' ? t('settings.database.checkPermissions') : c.name === 'schema' ? t('settings.database.checkSchema') : c.name === 'tls' ? t('settings.database.checkTls') : c.name}</p>
                  <p class="mt-0.5 break-words text-[11px] text-muted-foreground">{c.message}</p>
                </div>
              </li>
            {/each}
          </ul>
        {/if}
      </section>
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
