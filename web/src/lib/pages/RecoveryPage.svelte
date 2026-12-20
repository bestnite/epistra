<script lang="ts">
  import { api, ApiError, type RecoveryStatus, type SetupValidateResult } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Textarea from '$lib/components/ui/Textarea.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Link from '$lib/components/ui/Link.svelte';
  import FormField from '$lib/components/FormField.svelte';
  import { KeyRound, LoaderCircle, CircleAlert, CheckCircle2, Database, ArrowLeft, ShieldAlert } from '@lucide/svelte';

  let credential = $state('');
  let unlocked = $state(false);
  let unlockBusy = $state(false);
  let unlockError = $state('');

  let loading = $state(false);
  let loadError = $state('');
  let status = $state<RecoveryStatus | null>(null);

  let sqlitePath = $state('');
  let pgHost = $state('');
  let pgPort = $state(5432);
  let pgDatabase = $state('');
  let pgUser = $state('');
  let pgPassword = $state('');
  let pgSslMode = $state('verify-full');
  let pgCaCert = $state('');
  let pgTimeout = $state(10);
  let pgPoolSize = $state(8);
  let approvePrivate = $state(false);

  let testBusy = $state(false);
  let testError = $state('');
  let testResult = $state<SetupValidateResult | null>(null);
  let applyBusy = $state(false);
  let applyError = $state('');
  let applied = $state(false);
  let masterKey = $state('');
  let masterKeyBusy = $state(false);
  let masterKeyError = $state('');
  let masterKeyDone = $state(false);

  const engine = $derived(status?.database.engine || 'sqlite');
  const isPostgres = $derived(engine === 'postgres' || engine === 'postgresql');

  async function unlock() {
    if (unlockBusy) return;
    unlockError = '';
    if (!credential.trim()) {
      unlockError = t('recovery.unlockFailed');
      return;
    }
    unlockBusy = true;
    try {
      const res = await api.recovery.unlock(credential.trim());
      app.setupCsrf = res.csrfToken || '';
      credential = '';
      unlocked = true;
      await loadStatus();
    } catch (err) {
      unlockError = err instanceof ApiError && err.status === 429 ? t('error.rateLimited') : t('recovery.unlockFailed');
    } finally {
      unlockBusy = false;
    }
  }

  async function loadStatus() {
    loading = true;
    loadError = '';
    try {
      const s = await api.recovery.status();
      status = s;
      sqlitePath = s.database.sqlitePath || '';
      pgHost = s.database.host || '';
      pgPort = s.database.port || 5432;
      pgDatabase = s.database.database || '';
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
    }
  }

  function databasePayload() {
    return isPostgres
      ? {
          engine: 'postgres',
          postgres: {
            host: pgHost.trim(),
            port: pgPort,
            database: pgDatabase.trim(),
            user: pgUser.trim(),
            sslMode: pgSslMode,
            caCert: pgCaCert.trim() || undefined,
            connectTimeoutSeconds: pgTimeout,
            poolSize: pgPoolSize
          }
        }
      : { engine: status?.database.engine || 'sqlite', sqlitePath: sqlitePath.trim() };
  }

  async function importMasterKey() {
    if (masterKeyBusy) return;
    masterKeyError = '';
    masterKeyDone = false;
    if (!masterKey.trim()) {
      masterKeyError = t('recovery.masterKeyRequired');
      return;
    }
    masterKeyBusy = true;
    try {
      await api.recovery.masterKey(masterKey.trim());
      masterKey = '';
      masterKeyDone = true;
      app.toast({ title: t('recovery.masterKeyApplied'), variant: 'success' });
      await loadStatus();
    } catch (err) {
      masterKeyError = err instanceof ApiError ? localizeApiErrorWithCode(err) : localizeError(err);
    } finally {
      masterKeyBusy = false;
    }
  }

  async function testConnection() {
    if (testBusy) return;
    testError = '';
    testResult = null;
    testBusy = true;
    try {
      testResult = await api.recovery.test(databasePayload(), isPostgres ? pgPassword : undefined, isPostgres ? approvePrivate : undefined);
      if (!testResult.ok) testError = t('recovery.testFailed');
    } catch (err) {
      testError = err instanceof ApiError ? localizeApiErrorWithCode(err) : localizeError(err);
    } finally {
      testBusy = false;
    }
  }

  async function applyConnection() {
    if (applyBusy) return;
    applyError = '';
    applyBusy = true;
    try {
      await api.recovery.apply(databasePayload(), isPostgres ? pgPassword : undefined, isPostgres ? approvePrivate : undefined);
      applied = true;
      app.toast({ title: t('recovery.applied'), variant: 'success' });
      try {
        status = await api.recovery.status();
      } catch {
        // The repair itself succeeded; a stale status card is preferable to
        // hiding the success confirmation on a follow-up read error.
      }
    } catch (err) {
      applyError = err instanceof ApiError ? localizeApiErrorWithCode(err) : localizeError(err);
    } finally {
      applyBusy = false;
    }
  }
</script>

<svelte:head><title>{t('recovery.title')} · {t('common.appName')}</title></svelte:head>

<div class="scroll-area h-dvh w-full bg-muted/40">
  <div class="mx-auto flex min-h-full w-full max-w-3xl flex-col gap-5 px-4 py-8 md:py-12">
    <header class="flex items-center justify-between gap-3">
      <div class="flex items-center gap-2.5">
        <div class="flex size-9 items-center justify-center rounded-lg bg-primary text-primary-foreground"><KeyRound class="size-5" aria-hidden="true" /></div>
        <div>
          <h1 class="text-lg font-semibold tracking-tight">{t('recovery.title')}</h1>
          <p class="text-xs text-muted-foreground">{t('recovery.subtitle')}</p>
        </div>
      </div>
      <Link href="/login" className="btn btn-ghost btn-sm"><ArrowLeft class="size-3.5" aria-hidden="true" /> {t('recovery.backToLogin')}</Link>
    </header>

    {#if !unlocked}
      <div class="panel mx-auto flex w-full max-w-md flex-col gap-4 p-5">
        <div class="banner"><ShieldAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('recovery.readOnlyNotice')}</span></div>
        {#if unlockError}<div class="banner banner-destructive" role="alert">{unlockError}</div>{/if}
        <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); unlock(); }}>
          <FormField label={t('recovery.credential')} id="recovery-cred" required>
            <Input id="recovery-cred" type="password" className="font-mono" bind:value={credential} autocomplete="off" invalid={Boolean(unlockError)} />
          </FormField>
          <Button variant="primary" type="submit" loading={unlockBusy}>{t('recovery.unlock')}</Button>
        </form>
      </div>
    {:else if loading}
      <div class="panel flex items-center gap-2 text-sm text-muted-foreground"><LoaderCircle class="size-4 animate-spin" aria-hidden="true" /> {t('common.loading')}</div>
    {:else if loadError}
      <div class="panel flex flex-col items-start gap-3"><div class="banner banner-destructive w-full">{loadError}</div><Button variant="outline" onclick={loadStatus}>{t('common.retry')}</Button></div>
    {:else if status}
      <div class="panel flex flex-col gap-3">
        <h2 class="text-sm font-semibold">{t('recovery.databaseStatus')}</h2>
        {#if !status.healthy}
          <div class="banner banner-warning" role="status"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('recovery.unreachable')}</span></div>
        {/if}
        <dl class="grid gap-x-4 gap-y-2 text-xs sm:grid-cols-[9rem_1fr]">
          <dt class="text-muted-foreground">{t('recovery.engine')}</dt><dd class="font-mono">{status.database.engine}</dd>
          <dt class="text-muted-foreground">{t('common.status')}</dt>
          <dd><Badge variant={status.healthy ? 'success' : 'destructive'}>{status.healthy ? t('recovery.healthy') : t('recovery.unhealthy')}</Badge></dd>
          {#if status.database.host}<dt class="text-muted-foreground">{t('setup.pgHost')}</dt><dd class="font-mono">{status.database.host}:{status.database.port}</dd>{/if}
          {#if status.database.database}<dt class="text-muted-foreground">{t('setup.pgDatabase')}</dt><dd class="font-mono">{status.database.database}</dd>{/if}
          {#if status.database.sqlitePath}<dt class="text-muted-foreground">{t('setup.sqlitePath')}</dt><dd class="break-all font-mono">{status.database.sqlitePath}</dd>{/if}
          {#if status.installationId}<dt class="text-muted-foreground">{t('recovery.installationId')}</dt><dd class="break-all font-mono">{status.installationId}</dd>{/if}
        </dl>
        {#if status.message}<p class="text-xs text-muted-foreground">{status.message}</p>{/if}
      </div>

      <div class="panel flex flex-col gap-3">
        <div>
          <h2 class="text-sm font-semibold">{t('recovery.masterKeyTitle')}</h2>
          <p class="mt-1 text-xs text-muted-foreground">{t('recovery.masterKeyHint')}</p>
        </div>
        {#if masterKeyDone}
          <div class="banner banner-success" role="status"><CheckCircle2 class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('recovery.masterKeyApplied')}</span></div>
        {/if}
        {#if masterKeyError}<div class="banner banner-destructive" role="alert">{masterKeyError}</div>{/if}
        <form class="flex flex-col gap-3 sm:flex-row sm:items-end" onsubmit={(e) => { e.preventDefault(); importMasterKey(); }}>
          <FormField label={t('recovery.masterKeyLabel')} id="recovery-master-key" className="flex-1">
            <Input id="recovery-master-key" type="password" className="font-mono" autocomplete="off" placeholder={t('recovery.masterKeyPlaceholder')} bind:value={masterKey} invalid={Boolean(masterKeyError)} />
          </FormField>
          <Button variant="secondary" type="submit" loading={masterKeyBusy}>{t('recovery.masterKeyAction')}</Button>
        </form>
      </div>

      <div class="panel flex flex-col gap-4">
        <div>
          <h2 class="text-sm font-semibold">{t('recovery.repairTitle')}</h2>
          <p class="mt-1 text-xs text-muted-foreground">{t('recovery.repairHint')}</p>
        </div>
        {#if applied}
          <div class="banner banner-success" role="status"><CheckCircle2 class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('recovery.applied')}</span></div>
        {/if}
        {#if testError}<div class="banner banner-destructive" role="alert">{testError}</div>{/if}
        {#if applyError}<div class="banner banner-destructive" role="alert">{applyError}</div>{/if}
        <form class="grid gap-4 sm:grid-cols-2" onsubmit={(e) => { e.preventDefault(); testConnection(); }} oninput={() => { if (testResult) testResult = null; }}>
          {#if isPostgres}
            <FormField label={t('setup.pgHost')} id="recovery-pghost" required><Input id="recovery-pghost" bind:value={pgHost} /></FormField>
            <FormField label={t('setup.pgPort')} id="recovery-pgport" required><Input id="recovery-pgport" type="number" bind:value={pgPort} min={1} max={65535} /></FormField>
            <FormField label={t('setup.pgDatabase')} id="recovery-pgdb" required><Input id="recovery-pgdb" bind:value={pgDatabase} /></FormField>
            <FormField label={t('setup.pgUser')} id="recovery-pguser" required><Input id="recovery-pguser" bind:value={pgUser} autocomplete="off" /></FormField>
            <FormField label={t('setup.pgPassword')} id="recovery-pgpass" required><Input id="recovery-pgpass" type="password" bind:value={pgPassword} autocomplete="new-password" /></FormField>
            <FormField label={t('setup.pgSslMode')} id="recovery-pgssl">
              <Select bind:value={pgSslMode} options={[{ value: 'verify-full', label: t('option.verify-full') }, { value: 'verify-ca', label: t('option.verify-ca') }]} />
            </FormField>
            <FormField label={t('setup.pgCaCert')} id="recovery-pgca" className="sm:col-span-2"><Textarea id="recovery-pgca" className="font-mono text-xs" rows={3} bind:value={pgCaCert} /></FormField>
            <FormField label={t('setup.pgTimeout')} id="recovery-pgtimeout"><Input id="recovery-pgtimeout" type="number" bind:value={pgTimeout} min={1} max={120} /></FormField>
            <FormField label={t('setup.pgPoolSize')} id="recovery-pgpool"><Input id="recovery-pgpool" type="number" bind:value={pgPoolSize} min={1} max={64} /></FormField>
            <label class="flex items-start gap-2.5 rounded-md border border-border bg-muted/40 p-2.5 text-xs leading-relaxed sm:col-span-2">
              <Checkbox bind:checked={approvePrivate} ariaLabel={t('setup.approvePrivate')} />
              <span>{t('setup.approvePrivate')}</span>
            </label>
          {:else}
            <FormField label={t('setup.sqlitePath')} id="recovery-sqlite" required className="sm:col-span-2">
              <Input id="recovery-sqlite" className="font-mono" bind:value={sqlitePath} />
            </FormField>
          {/if}
          <div class="flex flex-wrap gap-2 sm:col-span-2">
            <Button variant="secondary" type="submit" loading={testBusy}>{t('recovery.test')}</Button>
            <Button variant="primary" type="button" loading={applyBusy} disabled={!testResult?.ok || applied} onclick={applyConnection}>{t('recovery.apply')}</Button>
          </div>
        </form>
        {#if testResult}
          <div class={testResult.ok ? 'rounded-md border border-success-border bg-success-bg p-3' : 'rounded-md border border-warning-border bg-warning-bg p-3'}>
            <p class={testResult.ok ? 'mb-2 text-xs font-semibold text-success-fg' : 'mb-2 text-xs font-semibold text-warning-fg'}>
              {testResult.ok ? t('recovery.testOk') : t('recovery.testFailed')}
            </p>
            <ul class="flex flex-col gap-1 text-xs">
              {#each testResult.checks as check (check.name)}
                <li class="flex items-start gap-2">
                  {#if check.ok}<CheckCircle2 class="mt-0.5 size-3.5 shrink-0 text-success-fg" aria-hidden="true" />{:else}<CircleAlert class="mt-0.5 size-3.5 shrink-0 text-destructive" aria-hidden="true" />{/if}
                  <span class="flex-1"><span class="font-medium">{check.name}</span> — <span class="text-muted-foreground">{check.message}</span></span>
                </li>
              {/each}
            </ul>
          </div>
        {/if}
      </div>
    {/if}
  </div>
</div>
