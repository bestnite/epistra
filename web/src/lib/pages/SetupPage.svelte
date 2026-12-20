<script lang="ts">
  import { api, ApiError, type SetupStatus, type SetupValidateResult, type SetupMasterKeyResult } from '$lib/api';
  import { t, hasKey, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { cn, copyText, isEmail } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Textarea from '$lib/components/ui/Textarea.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Link from '$lib/components/ui/Link.svelte';
  import FormField from '$lib/components/FormField.svelte';
  import { Mail, Check, Copy, ArrowRight, ArrowLeft, ShieldCheck, Database, Server, KeyRound, Lock, LoaderCircle, CircleAlert, CheckCircle2 } from '@lucide/svelte';

  const steps = [
    { key: 'unlock', label: 'setup.step.unlock', icon: Lock },
    { key: 'password', label: 'setup.step.password', icon: ShieldCheck },
    { key: 'server', label: 'setup.step.server', icon: Server },
    { key: 'database', label: 'setup.step.database', icon: Database },
    { key: 'masterKey', label: 'setup.step.masterKey', icon: KeyRound },
    { key: 'activate', label: 'setup.step.activate', icon: CheckCircle2 }
  ] as const;

  let loadingStatus = $state(true);
  let statusError = $state('');
  let status = $state<SetupStatus | null>(null);
  let step = $state(0);
  let completed = $state(false);

  // Step 0
  let code = $state('');
  let unlockBusy = $state(false);
  let unlockError = $state('');
  let fieldErrors = $state<Record<string, string>>({});

  // Step 1
  let password = $state('');
  let passwordConfirm = $state('');
  let passwordBusy = $state(false);
  let passwordError = $state('');

  // Step 2
  let host = $state('127.0.0.1');
  let port = $state(8080);
  let publicBaseUrl = $state('http://localhost:8080');
  let dataDir = $state('/data');
  let serverError = $state('');

  // Step 3
  let engine = $state<'sqlite' | 'postgres'>('sqlite');
  let customSQLitePath = $state<string>();
  const defaultSQLitePath = $derived(`${dataDir.trim().replace(/\/+$/, '')}/mail.db`);
  const sqlitePath = $derived(customSQLitePath ?? defaultSQLitePath);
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
  let dbBusy = $state(false);
  let dbError = $state('');
  let validation = $state<SetupValidateResult | null>(null);

  // Step 4
  let keyMode = $state<'generate' | 'import'>('generate');
  let importedKey = $state('');
  let keyBusy = $state(false);
  let keyError = $state('');
  let keyResult = $state<SetupMasterKeyResult | null>(null);
  let savedConfirm = $state(false);

  // Step 5
  let activateBusy = $state(false);
  let activateError = $state('');

  let copied = $state(false);

  const strength = $derived.by(() => {
    const p = password;
    let score = 0;
    if (p.length >= 12) score++;
    if (p.length >= 16) score++;
    if (/[a-z]/.test(p) && /[A-Z]/.test(p)) score++;
    if (/\d/.test(p)) score++;
    if (/[^A-Za-z0-9]/.test(p)) score++;
    if (score <= 2) return 'weak';
    if (score === 3) return 'fair';
    return 'strong';
  });

  const passwordValid = $derived(password.length >= 12);
  const passwordsMatch = $derived(password.length > 0 && password === passwordConfirm);
  const canLeavePassword = $derived(passwordValid && passwordsMatch);

  const listenerValid = $derived(
    host.trim().length > 0 && Number.isInteger(port) && port >= 1 && port <= 65535 && isValidBaseUrl(publicBaseUrl) && dataDir.trim().length > 0
  );
  const dbFieldsValid = $derived.by(() => {
    if (engine === 'sqlite') return sqlitePath.trim().length > 0;
    return (
      pgHost.trim().length > 0 &&
      Number.isInteger(pgPort) &&
      pgPort >= 1 &&
      pgPort <= 65535 &&
      pgDatabase.trim().length > 0 &&
      pgUser.trim().length > 0 &&
      pgPassword.length > 0 &&
      (pgSslMode === 'verify-full' || pgSslMode === 'verify-ca')
    );
  });

  $effect(() => {
    void loadStatus();
  });

  async function loadStatus() {
    loadingStatus = true;
    statusError = '';
    try {
      const s = await api.setup.status();
      status = s;
      host = s.listener?.host || host;
      port = s.listener?.port || port;
      publicBaseUrl = s.publicBaseUrl || `http://localhost:${port}`;
      if (s.dataDir?.startsWith('/')) dataDir = s.dataDir;
      if (s.setupDisabled || (!s.needsSetup && s.hasMasterKey)) {
        return;
      }
      if (s.setupUnlocked) {
        try {
          const sess = await api.auth.session();
          if (sess.csrfToken) {
            app.setupCsrf = sess.csrfToken;
            step = 1;
          }
        } catch {
          // stay on unlock step
        }
      }
    } catch (err) {
      statusError = localizeError(err);
    } finally {
      loadingStatus = false;
    }
  }

  function isValidBaseUrl(raw: string): boolean {
    try {
      const u = new URL(raw);
      if (u.protocol === 'https:') return true;
      return u.protocol === 'http:' && (u.hostname === 'localhost' || u.hostname === '127.0.0.1' || u.hostname === '[::1]');
    } catch {
      return false;
    }
  }

  function setupMessage(code: string, fallback: string): string {
    const key = `setup.error.${code}`;
    return hasKey(key) ? t(key) : fallback;
  }

  function pathError(value: string, field: string): string {
    if (!value.trim().startsWith('/')) return t('setup.absolutePath');
    return fieldErrors[field] ? t('setup.cleanPath') : '';
  }

  async function submitUnlock() {
    if (unlockBusy) return;
    unlockError = '';
    fieldErrors = {};
    if (!code.trim()) {
      unlockError = t('setup.unlockFailed');
      return;
    }
    unlockBusy = true;
    try {
      const res = await api.setup.unlock(code.trim());
      app.setupCsrf = res.csrfToken;
      step = 1;
    } catch (err) {
      if (err instanceof ApiError) {
        fieldErrors = err.fieldErrors();
        unlockError = err.status === 429 ? t('error.rateLimited') : t('setup.unlockFailed');
      } else {
        unlockError = localizeError(err);
      }
    } finally {
      unlockBusy = false;
    }
  }

  async function submitPassword() {
    if (passwordBusy) return;
    passwordError = '';
    if (!passwordValid) {
      passwordError = t('auth.passwordMin');
      return;
    }
    if (!passwordsMatch) {
      passwordError = t('auth.passwordMismatch');
      return;
    }
    passwordBusy = true;
    try {
      await api.setup.password(password);
      password = '';
      passwordConfirm = '';
      step = 2;
    } catch (err) {
      if (err instanceof ApiError) {
        fieldErrors = err.fieldErrors();
        passwordError = fieldErrors.password || localizeApiErrorWithCode(err);
      } else {
        passwordError = localizeError(err);
      }
    } finally {
      passwordBusy = false;
    }
  }

  function submitServer() {
    serverError = '';
    fieldErrors = {};
    if (!dataDir.trim().startsWith('/')) return;
    if (!listenerValid) {
      serverError = t('setup.validateFailed');
      return;
    }
    validation = null;
    dbError = '';
    step = 3;
  }

  async function testDatabase() {
    if (dbBusy) return;
    dbError = '';
    fieldErrors = {};
    validation = null;
    if (!listenerValid) {
      serverError = t('setup.validateFailed');
      step = 2;
      return;
    }
    if (!dbFieldsValid) {
      dbError = t('setup.validateFailed');
      return;
    }
    if (engine === 'sqlite' && !sqlitePath.trim().startsWith('/')) return;
    dbBusy = true;
    try {
      const database =
        engine === 'sqlite'
          ? { engine, sqlitePath: sqlitePath.trim() }
          : {
              engine,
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
            };
      const res = await api.setup.validate({
        listener: { host: host.trim(), port },
        publicBaseUrl: publicBaseUrl.trim(),
        dataDir: dataDir.trim(),
        database,
        databasePassword: engine === 'postgres' ? pgPassword : undefined,
        approvePrivate: engine === 'postgres' ? approvePrivate : undefined
      });
      validation = res;
      if (!res.ok) {
        dbError = t('setup.validateFailed');
      }
    } catch (err) {
      if (err instanceof ApiError) {
        fieldErrors = err.fieldErrors();
        if (fieldErrors.dataDir || fieldErrors['listener.host'] || fieldErrors['listener.port'] || fieldErrors.publicBaseUrl) {
          step = 2;
          return;
        }
        dbError = err.fieldErrors()['database'] || localizeApiErrorWithCode(err);
      } else {
        dbError = localizeError(err);
      }
    } finally {
      dbBusy = false;
    }
  }

  async function createMasterKey() {
    if (keyBusy) return;
    keyError = '';
    fieldErrors = {};
    if (keyMode === 'import' && !importedKey.trim()) {
      keyError = t('setup.masterKeyInputHint');
      return;
    }
    keyBusy = true;
    try {
      const res = await api.setup.masterKey(keyMode === 'generate' ? { mode: 'generate' } : { mode: 'import', masterKey: importedKey.trim() });
      keyResult = res;
      importedKey = '';
      savedConfirm = false;
      copied = false;
    } catch (err) {
      if (err instanceof ApiError) {
        fieldErrors = err.fieldErrors();
        keyError = fieldErrors.masterKey || localizeApiErrorWithCode(err);
      } else {
        keyError = localizeError(err);
      }
    } finally {
      keyBusy = false;
    }
  }

  async function activate() {
    if (activateBusy) return;
    activateError = '';
    if (!validation?.ok || !keyResult || !savedConfirm) {
      activateError = !savedConfirm ? t('setup.copyFirst') : t('setup.checksRequired');
      return;
    }
    activateBusy = true;
    try {
      await api.setup.activate();
      completed = true;
      app.setupCsrf = '';
      app.session.needsSetup = false;
      app.session.setupDisabled = true;
    } catch (err) {
      activateError = err instanceof ApiError
        ? setupMessage(err.code(), err.status === 409 ? t('setup.error.setup_conflict') : localizeApiErrorWithCode(err))
        : localizeError(err);
    } finally {
      activateBusy = false;
    }
  }

  async function copyCredential() {
    if (!keyResult) return;
    copied = await copyText(keyResult.recoveryCredential);
    if (!copied) app.toast({ title: t('reader.copyFailed'), variant: 'destructive' });
  }

  function stepDone(index: number): boolean {
    if (index === 0) return step > 0 || Boolean(app.setupCsrf);
    if (index === 1) return step > 1;
    if (index === 2) return step > 2;
    if (index === 3) return Boolean(validation?.ok) && step > 3;
    if (index === 4) return Boolean(keyResult) && savedConfirm && step > 4;
    return completed;
  }

  function goPrev() {
    if (step > 0 && !completed) step -= 1;
  }
</script>

<svelte:head><title>{t('setup.title')} · {t('common.appName')}</title></svelte:head>

<div class="scroll-area h-dvh w-full bg-muted/40">
  <div class="mx-auto flex min-h-full w-full max-w-5xl flex-col gap-5 px-4 py-6 md:px-6 md:py-10">
    <header class="flex flex-wrap items-center justify-between gap-3">
      <div class="flex items-center gap-2.5">
        <div class="flex size-9 items-center justify-center rounded-lg bg-primary text-primary-foreground">
          <Mail class="size-5" aria-hidden="true" />
        </div>
        <div>
          <h1 class="text-lg font-semibold leading-tight tracking-tight">{t('setup.title')}</h1>
          <p class="text-xs text-muted-foreground">{t('setup.subtitle')}</p>
        </div>
      </div>
      <Badge variant="outline">{t('common.appName')} · v1</Badge>
    </header>

    {#if loadingStatus}
      <div class="panel flex items-center gap-2 text-sm text-muted-foreground"><LoaderCircle class="size-4 animate-spin" /> {t('common.loading')}</div>
    {:else if statusError}
      <div class="panel flex flex-col items-start gap-3">
        <div class="banner banner-destructive w-full">{statusError}</div>
        <Button variant="outline" onclick={loadStatus}>{t('common.retry')}</Button>
      </div>
    {:else if completed}
      <div class="panel mx-auto flex w-full max-w-xl flex-col items-center gap-4 py-10 text-center">
        <div class="flex size-12 items-center justify-center rounded-full bg-success-bg text-success-fg">
          <CheckCircle2 class="size-6" aria-hidden="true" />
        </div>
        <h2 class="text-xl font-semibold tracking-tight">{t('setup.completedTitle')}</h2>
        <p class="max-w-md text-sm text-muted-foreground">{t('setup.completedBody')}</p>
        <Link href="/login" className="btn btn-primary">{t('setup.goLogin')} <ArrowRight class="size-4" aria-hidden="true" /></Link>
      </div>
    {:else if status?.setupDisabled || (status && !status.needsSetup && status.hasMasterKey)}
      <div class="panel mx-auto flex w-full max-w-xl flex-col items-center gap-4 py-10 text-center">
        <div class="flex size-12 items-center justify-center rounded-full bg-muted">
          <ShieldCheck class="size-6" aria-hidden="true" />
        </div>
        <h2 class="text-lg font-semibold">{t('setup.disabledNotice')}</h2>
        <p class="max-w-md text-sm text-muted-foreground">{t('setup.alreadyInitialized')}</p>
        <Link href="/login" className="btn btn-primary">{t('setup.goLogin')}</Link>
      </div>
    {:else}
      <!-- Step indicator -->
      <ol class="flex flex-wrap gap-1.5" aria-label={t('setup.title')}>
        {#each steps as s, i (s.key)}
          <li class="flex items-center">
            <div
              class={cn(
                'flex items-center gap-1.5 rounded-md border px-2 py-1.5 text-sm font-medium',
                i === step ? 'border-primary bg-primary text-primary-foreground' : stepDone(i) ? 'border-success-border bg-success-bg text-success-fg' : 'border-border bg-card text-muted-foreground'
              )}
              aria-current={i === step ? 'step' : undefined}
            >
              {#if stepDone(i) && i !== step}
                <Check class="size-3.5" aria-hidden="true" />
              {:else}
                <s.icon class="size-3.5" aria-hidden="true" />
              {/if}
              <span>{t(s.label)}</span>
            </div>
          </li>
        {/each}
      </ol>

      <div class="panel flex flex-col gap-4 p-4 md:p-6">
        {#if step === 0}
          <div>
            <h2 class="text-base font-semibold">{t('setup.unlockTitle')}</h2>
            <p class="mt-1 text-xs text-muted-foreground">{t('setup.unlockHint')}</p>
          </div>
          {#if unlockError}<div class="banner banner-destructive" role="alert">{unlockError}</div>{/if}
          <form class="flex max-w-md flex-col gap-3" onsubmit={(e) => { e.preventDefault(); submitUnlock(); }}>
            <FormField label={t('setup.unlockCode')} id="setup-code" error={fieldErrors.code || ''} required>
              <Input id="setup-code" className="font-mono" bind:value={code} autocomplete="one-time-code" invalid={Boolean(fieldErrors.code || unlockError)} placeholder="XXXX-XXXX-XXXX" />
            </FormField>
            <div class="flex items-center gap-2">
              <Button variant="primary" type="submit" loading={unlockBusy}>{t('setup.unlock')}</Button>
            </div>
          </form>
        {:else if step === 1}
          <div>
            <h2 class="text-base font-semibold">{t('setup.passwordTitle')}</h2>
            <p class="mt-1 text-xs text-muted-foreground">{t('setup.passwordHint')} {t('auth.passwordHint')}</p>
          </div>
          {#if passwordError}<div class="banner banner-destructive" role="alert">{passwordError}</div>{/if}
          <form class="flex max-w-md flex-col gap-3" onsubmit={(e) => { e.preventDefault(); submitPassword(); }}>
            <FormField label={t('auth.password')} id="setup-pw" required hint={t('auth.passwordHint')}>
              <Input id="setup-pw" type="password" bind:value={password} autocomplete="new-password" invalid={Boolean(passwordError)} />
            </FormField>
            {#if password}
              <div class="flex items-center gap-2 text-xs">
                <div class="h-1.5 flex-1 overflow-hidden rounded-full bg-muted">
                  <div class={cn('h-full rounded-full transition-all', strength === 'weak' ? 'w-1/3 bg-destructive' : strength === 'fair' ? 'w-2/3 bg-warning' : 'w-full bg-success')}></div>
                </div>
                <span class="text-muted-foreground">
                  {strength === 'weak' ? t('auth.passwordStrengthWeak') : strength === 'fair' ? t('auth.passwordStrengthFair') : t('auth.passwordStrengthStrong')}
                </span>
              </div>
            {/if}
            <FormField label={t('auth.passwordConfirm')} id="setup-pw2" required error={passwordConfirm && !passwordsMatch ? t('auth.passwordMismatch') : ''}>
              <Input id="setup-pw2" type="password" bind:value={passwordConfirm} autocomplete="new-password" invalid={Boolean(passwordConfirm && !passwordsMatch)} />
            </FormField>
            <div class="flex items-center gap-2">
              <Button variant="primary" type="submit" loading={passwordBusy} disabled={!canLeavePassword}>{t('setup.setPassword')}</Button>
            </div>
          </form>
        {:else if step === 2}
          <div>
            <h2 class="text-base font-semibold">{t('setup.serverTitle')}</h2>
            <p class="mt-1 text-xs text-muted-foreground">{t('setup.serverHint')}</p>
          </div>
          {#if serverError}<div class="banner banner-destructive" role="alert">{serverError}</div>{/if}
          <form class="grid max-w-2xl gap-4 sm:grid-cols-2" onsubmit={(e) => { e.preventDefault(); submitServer(); }}>
            <FormField label={t('setup.listenerHost')} id="setup-host" required error={fieldErrors['listener.host'] || fieldErrors.host || ''}>
              <Input id="setup-host" bind:value={host} invalid={!host.trim()} />
            </FormField>
            <FormField label={t('setup.listenerPort')} id="setup-port" required error={fieldErrors['listener.port'] || fieldErrors.port || ''}>
              <Input id="setup-port" type="number" bind:value={port} min={1} max={65535} invalid={!(port >= 1 && port <= 65535)} />
            </FormField>
            <FormField label={t('setup.publicBaseUrl')} id="setup-url" required hint={t('setup.publicBaseUrlHint')} className="sm:col-span-2" error={fieldErrors.publicBaseUrl || (!isValidBaseUrl(publicBaseUrl) ? t('setup.publicBaseUrlHint') : '')}>
              <Input id="setup-url" bind:value={publicBaseUrl} placeholder="https://mail.example.com" invalid={!isValidBaseUrl(publicBaseUrl)} />
            </FormField>
            <FormField label={t('setup.dataDir')} id="setup-datadir" required hint={t('setup.dataDirHint')} className="sm:col-span-2" error={pathError(dataDir, 'dataDir')}>
              <Input id="setup-datadir" className="font-mono" bind:value={dataDir} oninput={() => delete fieldErrors.dataDir} invalid={!!pathError(dataDir, 'dataDir')} />
            </FormField>
            <div class="flex items-center gap-2 sm:col-span-2">
              <Button variant="outline" type="button" onclick={goPrev}><ArrowLeft class="size-4" aria-hidden="true" /> {t('common.previous')}</Button>
              <Button variant="primary" type="submit">{t('setup.serverContinue')} <ArrowRight class="size-4" aria-hidden="true" /></Button>
            </div>
          </form>
        {:else if step === 3}
          <div>
            <h2 class="text-base font-semibold">{t('setup.databaseTitle')}</h2>
            <p class="mt-1 text-xs text-muted-foreground">{t('setup.databaseHint')}</p>
          </div>
          {#if dbError}<div class="banner banner-destructive" role="alert">{dbError}</div>{/if}
          <div class="grid max-w-3xl gap-3 sm:grid-cols-2" role="radiogroup" aria-label={t('setup.databaseTitle')} inert={dbBusy}>
            <button type="button" role="radio" aria-checked={engine === 'sqlite'} onclick={() => { engine = 'sqlite'; validation = null; }}
              class={cn('flex items-start gap-2.5 rounded-lg border p-3 text-left transition-colors', engine === 'sqlite' ? 'border-primary bg-accent' : 'border-border hover:bg-muted/60')}>
              <Database class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
              <span><span class="block text-sm font-medium">{t('setup.databaseSqlite')}</span><span class="mt-0.5 block text-xs text-muted-foreground">{t('setup.databaseSqliteHint')}</span></span>
            </button>
            <button type="button" role="radio" aria-checked={engine === 'postgres'} onclick={() => { engine = 'postgres'; validation = null; }}
              class={cn('flex items-start gap-2.5 rounded-lg border p-3 text-left transition-colors', engine === 'postgres' ? 'border-primary bg-accent' : 'border-border hover:bg-muted/60')}>
              <Database class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
              <span><span class="block text-sm font-medium">{t('setup.databasePostgres')}</span><span class="mt-0.5 block text-xs text-muted-foreground">{t('setup.databasePostgresHint')}</span></span>
            </button>
          </div>

          <form class="grid max-w-3xl gap-4 sm:grid-cols-2" inert={dbBusy} onsubmit={(e) => { e.preventDefault(); testDatabase(); }} oninput={() => { if (validation) validation = null; }}>
            {#if engine === 'sqlite'}
              <FormField label={t('setup.sqlitePath')} id="setup-sqlite" required className="sm:col-span-2" error={pathError(sqlitePath, 'database.sqlitePath')}>
                <Input id="setup-sqlite" className="font-mono" bind:value={() => sqlitePath, (v: string) => customSQLitePath = v === defaultSQLitePath ? undefined : v}
                  oninput={() => delete fieldErrors['database.sqlitePath']} invalid={!!pathError(sqlitePath, 'database.sqlitePath')} />
              </FormField>
            {:else}
              <FormField label={t('setup.pgHost')} id="setup-pghost" required error={fieldErrors['database.postgres.host'] || ''}>
                <Input id="setup-pghost" bind:value={pgHost} invalid={!pgHost.trim()} />
              </FormField>
              <FormField label={t('setup.pgPort')} id="setup-pgport" required error={fieldErrors['database.postgres.port'] || ''}>
                <Input id="setup-pgport" type="number" bind:value={pgPort} min={1} max={65535} />
              </FormField>
              <FormField label={t('setup.pgDatabase')} id="setup-pgdb" required error={fieldErrors['database.postgres.database'] || ''}>
                <Input id="setup-pgdb" bind:value={pgDatabase} />
              </FormField>
              <FormField label={t('setup.pgUser')} id="setup-pguser" required error={fieldErrors['database.postgres.user'] || ''}>
                <Input id="setup-pguser" bind:value={pgUser} autocomplete="off" />
              </FormField>
              <FormField label={t('setup.pgPassword')} id="setup-pgpass" required error={fieldErrors.databasePassword || ''}>
                <Input id="setup-pgpass" type="password" bind:value={pgPassword} autocomplete="new-password" />
              </FormField>
              <FormField label={t('setup.pgSslMode')} id="setup-pgssl" required>
                <Select bind:value={pgSslMode} onValueChange={() => validation = null} options={[{ value: 'verify-full', label: t('option.verify-full') }, { value: 'verify-ca', label: t('option.verify-ca') }]} />
              </FormField>
              <FormField label={t('setup.pgCaCert')} id="setup-pgca" className="sm:col-span-2" error={fieldErrors['database.postgres.caCert'] || ''}>
                <Textarea id="setup-pgca" className="font-mono text-xs" rows={3} bind:value={pgCaCert} placeholder="-----BEGIN CERTIFICATE-----" />
              </FormField>
              <FormField label={t('setup.pgTimeout')} id="setup-pgtimeout">
                <Input id="setup-pgtimeout" type="number" bind:value={pgTimeout} min={1} max={120} />
              </FormField>
              <FormField label={t('setup.pgPoolSize')} id="setup-pgpool">
                <Input id="setup-pgpool" type="number" bind:value={pgPoolSize} min={1} max={64} />
              </FormField>
              <label class="flex items-start gap-2.5 rounded-md border border-border bg-muted/40 p-2.5 text-xs leading-relaxed sm:col-span-2">
                <Checkbox bind:checked={approvePrivate} onCheckedChange={() => validation = null} ariaLabel={t('setup.approvePrivate')} />
                <span>{t('setup.approvePrivate')}</span>
              </label>
            {/if}
            <div class="flex flex-wrap items-center gap-2 sm:col-span-2">
              <Button variant="outline" type="button" onclick={goPrev}><ArrowLeft class="size-4" aria-hidden="true" /> {t('common.previous')}</Button>
              <Button variant="secondary" type="submit" loading={dbBusy} disabled={!dbFieldsValid}>{dbBusy ? t('setup.testing') : t('setup.testDatabase')}</Button>
              <Button variant="primary" type="button" disabled={!validation?.ok} onclick={() => { if (validation?.ok) step = 4; }}>{t('common.next')} <ArrowRight class="size-4" aria-hidden="true" /></Button>
            </div>
          </form>

          {#if validation}
            <div class={cn('rounded-lg border p-3', validation.ok ? 'border-success-border bg-success-bg' : 'border-warning-border bg-warning-bg')}>
              <p class={cn('mb-2 flex items-center gap-1.5 text-xs font-semibold', validation.ok ? 'text-success-fg' : 'text-warning-fg')}>
                {#if validation.ok}<CheckCircle2 class="size-4" aria-hidden="true" />{:else}<CircleAlert class="size-4" aria-hidden="true" />{/if}
                {t('setup.checks')}
              </p>
              <ul class="flex flex-col gap-1">
                {#each validation.checks as check (check.name)}
                  <li class="flex items-start gap-2 text-xs">
                    {#if check.ok}
                      <CheckCircle2 class="mt-0.5 size-3.5 shrink-0 text-success-fg" aria-hidden="true" />
                    {:else}
                      <CircleAlert class="mt-0.5 size-3.5 shrink-0 text-destructive" aria-hidden="true" />
                    {/if}
                    <span class="min-w-0 flex-1"><span class="font-medium">{hasKey(`setup.check.${check.name}`) ? t(`setup.check.${check.name}`) : check.name}</span>
                      {#if check.message}<span class="text-muted-foreground"> — {setupMessage(check.message, check.message)}</span>{/if}
                    </span>
                    <Badge variant={check.ok ? 'success' : 'destructive'}>{check.ok ? t('setup.checkPass') : t('setup.checkFail')}</Badge>
                  </li>
                {/each}
              </ul>
              {#if validation.ok && validation.callbacks}
                <div class="mt-3 grid min-w-0 gap-1 border-t border-current/15 pt-2 text-xs text-muted-foreground">
                  {#if validation.callbacks.gmail}<div class="truncate">Gmail: <span class="font-mono text-foreground">{validation.callbacks.gmail}</span></div>{/if}
                  {#if validation.callbacks.graph}<div class="truncate">Graph: <span class="font-mono text-foreground">{validation.callbacks.graph}</span></div>{/if}
                </div>
              {/if}
            </div>
          {/if}
        {:else if step === 4}
          <div>
            <h2 class="text-base font-semibold">{t('setup.masterKeyTitle')}</h2>
            <p class="mt-1 text-xs text-muted-foreground">{t('setup.masterKeyHint')}</p>
          </div>
          {#if keyError}<div class="banner banner-destructive" role="alert">{keyError}</div>{/if}
          {#if !keyResult}
            <form class="flex max-w-xl flex-col gap-3" onsubmit={(e) => { e.preventDefault(); createMasterKey(); }}>
              <div class="flex flex-wrap gap-2" role="radiogroup" aria-label={t('setup.masterKeyTitle')}>
                <button type="button" role="radio" aria-checked={keyMode === 'generate'} onclick={() => { keyMode = 'generate'; keyError = ''; }}
                  class={cn('btn', keyMode === 'generate' ? 'btn-primary' : 'btn-outline')}>{t('setup.masterKeyGenerate')}</button>
                <button type="button" role="radio" aria-checked={keyMode === 'import'} onclick={() => { keyMode = 'import'; keyError = ''; }}
                  class={cn('btn', keyMode === 'import' ? 'btn-primary' : 'btn-outline')}>{t('setup.masterKeyImport')}</button>
              </div>
              {#if keyMode === 'import'}
                <FormField label={t('setup.masterKeyInput')} id="setup-mkey" required hint={t('setup.masterKeyInputHint')}>
                  <Input id="setup-mkey" type="password" className="font-mono" bind:value={importedKey} autocomplete="off" />
                </FormField>
              {/if}
              <div class="flex items-center gap-2">
                <Button variant="outline" type="button" onclick={goPrev}><ArrowLeft class="size-4" aria-hidden="true" /> {t('common.previous')}</Button>
                <Button variant="primary" type="submit" loading={keyBusy}>{t('setup.continueMasterKey')}</Button>
              </div>
            </form>
          {:else}
            <div class="flex max-w-2xl flex-col gap-3">
              {#if keyResult.fingerprint}
                <div class="text-xs text-muted-foreground">{t('setup.fingerprint')}: <span class="font-mono text-foreground">{keyResult.fingerprint}</span></div>
              {/if}
              <div class="rounded-lg border border-warning-border bg-warning-bg p-3">
                <p class="text-xs font-semibold text-warning-fg">{t('setup.recoveryTitle')}</p>
                <p class="mt-1 text-xs text-warning-fg/90">{t('setup.recoveryHint')} {t('setup.recoveryShownOnce')}</p>
                <div class="mt-2 flex items-center gap-2">
                  <code class="min-w-0 flex-1 select-all break-all rounded-md border border-warning-border bg-background px-2.5 py-2 font-mono text-sm text-foreground">{keyResult.recoveryCredential}</code>
                  <Button variant="outline" onclick={copyCredential}><Copy class="size-3.5" aria-hidden="true" /> {copied ? t('common.copied') : t('setup.copyCredential')}</Button>
                </div>
              </div>
              <label class="flex items-start gap-2.5 text-sm">
                <Checkbox bind:checked={savedConfirm} ariaLabel={t('setup.recoverySaved')} />
                <span>{t('setup.recoverySaved')}</span>
              </label>
              <div class="flex items-center gap-2">
                <Button variant="outline" type="button" onclick={() => { keyResult = null; savedConfirm = false; }}>{t('common.back')}</Button>
                <Button variant="primary" disabled={!savedConfirm} onclick={() => { if (savedConfirm) { activateError = ''; step = 5; } }}>{t('common.next')} <ArrowRight class="size-4" aria-hidden="true" /></Button>
              </div>
            </div>
          {/if}
        {:else if step === 5}
          <div>
            <h2 class="text-base font-semibold">{t('setup.activateTitle')}</h2>
            <p class="mt-1 text-xs text-muted-foreground">{t('setup.activateHint')}</p>
          </div>
          {#if activateError}<div class="banner banner-destructive" role="alert">{activateError}</div>{/if}
          <dl class="grid max-w-2xl gap-2 text-sm [overflow-wrap:anywhere] sm:grid-cols-[10rem_1fr]">
            <dt class="text-muted-foreground">{t('setup.summaryServer')}</dt>
            <dd class="font-mono">{host}:{port} · {publicBaseUrl} · {dataDir}</dd>
            <dt class="text-muted-foreground">{t('setup.summaryDatabase')}</dt>
            <dd>{engine === 'sqlite' ? `SQLite · ${sqlitePath}` : `PostgreSQL · ${pgHost}:${pgPort}/${pgDatabase}`}</dd>
            <dt class="text-muted-foreground">{t('setup.summaryMasterKey')}</dt>
            <dd>{keyResult?.fingerprint || t('setup.summaryReady')}</dd>
            <dt class="text-muted-foreground">{t('setup.recoveryTitle')}</dt>
            <dd class="text-success-fg">{savedConfirm ? t('setup.summaryReady') : t('setup.summaryMissing')}</dd>
          </dl>
          <div class="flex flex-wrap items-center gap-2">
            <Button variant="outline" onclick={goPrev} disabled={activateBusy}><ArrowLeft class="size-4" aria-hidden="true" /> {t('common.previous')}</Button>
            {#if activateError}
              <Button variant="outline" onclick={() => { validation = null; step = 2; }}>{t('setup.recheck')}</Button>
            {/if}
            <Button variant="primary" loading={activateBusy} disabled={!validation?.ok || !keyResult || !savedConfirm} onclick={activate}>
              <ShieldCheck class="size-4" aria-hidden="true" /> {activateBusy ? t('setup.activating') : t('setup.activate')}
            </Button>
          </div>
        {/if}
      </div>
    {/if}
  </div>
</div>
