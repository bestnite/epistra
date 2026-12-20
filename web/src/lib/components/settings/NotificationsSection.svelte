<script lang="ts">
  import { ApiError, api, type Destination, type SettingsResponse, type StatusResponse } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode, hasKey } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { cn } from '$lib/utils';
  import RegistryFields from '$lib/components/settings/RegistryFields.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Switch from '$lib/components/ui/Switch.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import ErrorSummary, { type SummaryError } from '$lib/components/ui/ErrorSummary.svelte';
  import {
    Plus, Send, Pencil, Trash2, KeyRound, Bell, Webhook, Radio, CheckCircle2, CircleAlert,
    LoaderCircle, TriangleAlert, BellRing, RefreshCw, ShieldOff
  } from '@lucide/svelte';

  let {
    response,
    mailboxId = '',
    onSaved,
    dirty = $bindable(false)
  }: {
    response: SettingsResponse;
    mailboxId?: string;
    onSaved: (resp: SettingsResponse) => void;
    dirty?: boolean;
  } = $props();

  let regDirty = $state(false);
  let fallbackDirty = $state(false);
  $effect(() => { dirty = regDirty || fallbackDirty; });

  let destinations = $state<Destination[]>([]);
  let loading = $state(true);
  let loadError = $state('');
  let status = $state<StatusResponse | null>(null);
  let testingId = $state('');
  let testResults = $state<Record<string, { ok: boolean; message: string }>>({});
  let revokeTarget = $state<Destination | null>(null);
  let revokeOpen = $state(false);
  let revoking = $state(false);
  let deleteTarget = $state<Destination | null>(null);
  let deleteOpen = $state(false);
  let deleting = $state(false);

  let dialogOpen = $state(false);
  let editingId = $state('');
  let saving = $state(false);
  let formError = $state('');
  let fieldErrors = $state<Record<string, string>>({});
  let clearSecret = $state(false);
  let form = $state({
    name: '',
    kind: 'ntfy' as 'ntfy' | 'webhook',
    enabled: false,
    privacyMax: 'generic',
    endpoint: '',
    topic: '',
    token: '',
    priority: 3,
    titleFormat: '',
    clickLink: false,
    secret: '',
    header: ''
  });

  // Fallback destination list (string_list key)
  let fallbackSelection = $state<string[]>([]);
  let fallbackSaving = $state(false);
  let fallbackError = $state('');
  let lastFallbackKey = '';

  const fallbackItem = $derived(response.snapshot?.items?.['notifications.fallbackDestinationIds'] || null);
  const fallbackEffective = $derived.by<string[]>(() => {
    const v = fallbackItem?.value;
    return Array.isArray(v) ? v.map((x) => String(x)) : [];
  });
  const fallbackKey = $derived(`${mailboxId || 'global'}|${JSON.stringify([...fallbackEffective].sort())}`);
  const fallbackHasOverride = $derived(Boolean(mailboxId) ? fallbackItem?.mailbox !== undefined && fallbackItem?.mailbox !== null : fallbackItem?.global !== undefined && fallbackItem?.global !== null);
  const fallbackBaselineSorted = $derived([...fallbackSelection].sort().join(','));
  const fallbackEffectiveSorted = $derived([...fallbackEffective].sort().join(','));

  $effect(() => {
    const key = fallbackKey;
    if (key === lastFallbackKey) return;
    lastFallbackKey = key;
    fallbackSelection = [...fallbackEffective];
    fallbackError = '';
  });

  $effect(() => {
    fallbackDirty = fallbackBaselineSorted !== fallbackEffectiveSorted;
  });

  async function loadDestinations(showLoading = true) {
    if (showLoading) loading = true;
    loadError = '';
    try {
      const res = await api.notifications.destinations();
      destinations = res.destinations || [];
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
    }
  }

  $effect(() => {
    void loadDestinations(true);
    void api.status().then((s) => { status = s; }).catch(() => {});
  });

  const privacyOptions = $derived([
    { value: 'generic', label: t('option.generic') },
    { value: 'mailbox', label: t('option.mailbox') },
    { value: 'sender', label: t('option.sender') },
    { value: 'subject', label: t('option.subject') }
  ]);
  const kindOptions = $derived([
    { value: 'ntfy', label: t('settings.notifications.kindNtfy') },
    { value: 'webhook', label: t('settings.notifications.kindWebhook') }
  ]);
  const priorityOptions = $derived([1, 2, 3, 4, 5].map((n) => ({ value: String(n), label: String(n) })));

  function privacyLabel(v: string): string {
    const k = `option.${v}`;
    return hasKey(k) ? t(k) : v;
  }

  function optionsForPrivacyMax(privacy: string): string[] {
    switch (privacy) {
      case 'generic': return [];
      case 'mailbox': return ['mailbox'];
      case 'sender': return ['mailbox', 'sender'];
      case 'subject': return ['mailbox', 'subject'];
      default: return [];
    }
  }

  function kindIcon(kind: string) {
    return kind === 'ntfy' ? Radio : Webhook;
  }

  function openCreate() {
    editingId = '';
    form = { name: '', kind: 'ntfy', enabled: false, privacyMax: 'generic', endpoint: '', topic: '', token: '', priority: 3, titleFormat: '', clickLink: false, secret: '', header: '' };
    formError = '';
    fieldErrors = {};
    clearSecret = false;
    dialogOpen = true;
  }

  function openEdit(d: Destination) {
    editingId = d.id;
    form = {
      name: d.name || '',
      kind: d.kind === 'webhook' ? 'webhook' : 'ntfy',
      enabled: Boolean(d.enabled),
      privacyMax: d.privacyMax || 'generic',
      endpoint: '',
      topic: d.topic || '',
      token: '',
      priority: typeof d.priority === 'number' ? d.priority : 3,
      titleFormat: d.titleFormat || '',
      clickLink: Boolean(d.clickLink),
      secret: '',
      header: ''
    };
    formError = '';
    fieldErrors = {};
    clearSecret = false;
    dialogOpen = true;
  }

  function validateForm(): Record<string, string> {
    const errs: Record<string, string> = {};
    if (!form.name.trim()) errs.name = t('settings.notifications.nameRequired');
    if (form.kind === 'ntfy' && !form.topic.trim()) errs.topic = t('settings.notifications.topicRequired');
    if (!editingId && !form.endpoint.trim()) errs.endpoint = t('settings.notifications.endpointRequired');
    return errs;
  }

  async function saveDestination() {
    if (saving) return;
    formError = '';
    const errs = validateForm();
    fieldErrors = errs;
    if (Object.keys(errs).length) return;
    saving = true;
    try {
      const base = {
        name: form.name.trim(),
        kind: form.kind,
        enabled: form.enabled,
        privacyMax: form.privacyMax,
        endpoint: form.endpoint.trim() || undefined,
        topic: form.kind === 'ntfy' ? form.topic.trim() : undefined,
        priority: form.kind === 'ntfy' ? Number(form.priority) : undefined,
        titleFormat: form.titleFormat.trim() || undefined,
        clickLink: form.clickLink
      };
      if (!editingId) {
        const input: Record<string, unknown> = { ...base };
        if (form.kind === 'ntfy' && form.token.trim()) input.token = form.token.trim();
        if (form.kind === 'webhook') {
          if (form.secret.trim()) input.secret = form.secret.trim();
          if (form.header.trim()) input.header = form.header.trim();
        }
        await api.notifications.createDestination(input as unknown as Parameters<typeof api.notifications.createDestination>[0]);
      } else {
        await api.notifications.updateDestination(editingId, base as Parameters<typeof api.notifications.updateDestination>[1]);
        if (clearSecret) {
          await api.notifications.setDestinationSecret(editingId, { clear: true });
        } else if (form.kind === 'ntfy' && form.token.trim()) {
          await api.notifications.setDestinationSecret(editingId, { token: form.token.trim() });
        } else if (form.kind === 'webhook' && (form.secret.trim() || form.header.trim())) {
          if (form.secret.trim()) {
            await api.notifications.setDestinationSecret(editingId, { secret: form.secret.trim(), header: form.header.trim() || undefined });
          }
        }
      }
      dialogOpen = false;
      await loadDestinations(false);
      app.toast({ title: t('settings.notifications.saved'), variant: 'success' });
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        fieldErrors = err.fieldErrors();
        formError = localizeApiErrorWithCode(err);
      } else {
        formError = localizeError(err);
      }
    } finally {
      saving = false;
    }
  }

  async function testDestination(d: Destination) {
    if (testingId) return;
    testingId = d.id;
    testResults = { ...testResults, [d.id]: { ok: true, message: '' } };
    try {
      const res = await api.notifications.testDestination(d.id);
      if (res.ok) {
        testResults = { ...testResults, [d.id]: { ok: true, message: t('settings.notifications.testOk') } };
      } else {
        testResults = { ...testResults, [d.id]: { ok: false, message: t('settings.notifications.testFailed', { reason: res.error || (res.status ? `HTTP ${res.status}` : t('common.unknown')) }) } };
      }
    } catch (err) {
      testResults = { ...testResults, [d.id]: { ok: false, message: t('settings.notifications.testFailed', { reason: localizeError(err) }) } };
    } finally {
      testingId = '';
    }
  }

  async function revokeSecret() {
    const d = revokeTarget;
    if (!d || revoking) return;
    revoking = true;
    try {
      await api.notifications.setDestinationSecret(d.id, { clear: true });
      revokeOpen = false;
      revokeTarget = null;
      await loadDestinations(false);
      app.toast({ title: t('settings.notifications.secretRevoked'), variant: 'success' });
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      revoking = false;
    }
  }

  async function deleteDestination() {
    const d = deleteTarget;
    if (!d || deleting) return;
    deleting = true;
    try {
      await api.notifications.deleteDestination(d.id);
      deleteOpen = false;
      deleteTarget = null;
      await loadDestinations(false);
      app.toast({ title: t('settings.notifications.deleted'), variant: 'success' });
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      deleting = false;
    }
  }

  function toggleFallback(id: string, checked: boolean) {
    if (checked) fallbackSelection = [...new Set([...fallbackSelection, id])];
    else fallbackSelection = fallbackSelection.filter((x) => x !== id);
  }

  async function saveFallback() {
    if (fallbackSaving) return;
    fallbackSaving = true;
    fallbackError = '';
    try {
      const resp = await api.settings.put({
        scope: mailboxId ? 'mailbox' : 'global',
        ownerId: mailboxId || 'global',
        mailboxId: mailboxId || undefined,
        values: { 'notifications.fallbackDestinationIds': [...fallbackSelection] }
      });
      lastFallbackKey = '';
      onSaved(resp);
      app.toast({ title: t('settings.savedSection'), variant: 'success' });
    } catch (err) {
      fallbackError = localizeError(err);
    } finally {
      fallbackSaving = false;
    }
  }

  async function resetFallback() {
    fallbackSaving = true;
    fallbackError = '';
    try {
      const resp = await api.settings.deleteOverride(mailboxId ? 'mailbox' : 'global', mailboxId || 'global', 'notifications.fallbackDestinationIds');
      lastFallbackKey = '';
      onSaved(resp);
      app.toast({ title: t('common.done'), variant: 'success', duration: 1600 });
    } catch (err) {
      fallbackError = localizeError(err);
    } finally {
      fallbackSaving = false;
    }
  }

  const formSummaryErrors = $derived.by<SummaryError[]>(() => Object.entries(fieldErrors).map(([field, message]) => ({
    field,
    label: hasKey(`settings.notifications.${field}`) ? t(`settings.notifications.${field}`) : field,
    message
  })));

  const editingDest = $derived(destinations.find((d) => d.id === editingId) || null);
  const workersPaused = $derived(Boolean(status?.workersPaused));
</script>

<div class="flex flex-col gap-4">
  {#if workersPaused}
    <div class="banner banner-warning" role="status"><TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{t('settings.notifications.pausedBanner')}</span></div>
  {/if}

  <section>
    <h2 class="mb-2 text-sm font-semibold">{t('settings.notifications.notifySectionTitle')}</h2>
    <RegistryFields
      keys={['notifications.enabled', 'notifications.unreadOnly', 'notifications.disclosure', 'notifications.catchUpHours']}
      {response}
      {mailboxId}
      bind:dirty={regDirty}
      {onSaved}
    />
  </section>

  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <div>
        <h2 class="text-sm font-semibold">{t('settings.notifications.destinationsTitle')}</h2>
        <p class="mt-0.5 text-[11px] text-muted-foreground">{t('settings.notifications.intro')}</p>
      </div>
      <div class="flex items-center gap-1.5">
        <Button variant="ghost" size="sm" loading={loading} onclick={() => loadDestinations(false)}><RefreshCw class="size-3.5" aria-hidden="true" /> {t('common.refresh')}</Button>
        <Button variant="primary" size="sm" onclick={openCreate}><Plus class="size-3.5" aria-hidden="true" /> {t('settings.notifications.addDestination')}</Button>
      </div>
    </div>
    <p class="mt-2 text-[11px] leading-relaxed text-muted-foreground">{t('settings.notifications.testNote')} {t('settings.notifications.freshAuthHint')}</p>

    {#if loadError}
      <div class="banner banner-destructive mt-3" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span class="flex-1">{loadError}</span><Button variant="outline" size="sm" onclick={() => loadDestinations(false)}>{t('common.retry')}</Button></div>
    {:else if loading && destinations.length === 0}
      <div class="mt-3 flex items-center gap-2 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('common.loading')}</div>
    {:else if destinations.length === 0}
      <div class="mt-3 flex flex-col items-center gap-2 rounded-lg border border-dashed border-border py-8 text-center">
        <Bell class="size-6 text-muted-foreground" aria-hidden="true" />
        <p class="text-sm font-medium">{t('settings.notifications.noDestinations')}</p>
        <Button variant="outline" size="sm" onclick={openCreate}><Plus class="size-3.5" aria-hidden="true" /> {t('settings.notifications.addDestination')}</Button>
      </div>
    {:else}
      <ul class="mt-3 flex flex-col gap-2">
        {#each destinations as d (d.id)}
          {@const KIcon = kindIcon(d.kind)}
          {@const tr = testResults[d.id]}
          <li class="rounded-lg border border-border bg-muted/15 p-3">
            <div class="flex flex-wrap items-start gap-2">
              <div class="flex size-8 shrink-0 items-center justify-center rounded-md bg-muted"><KIcon class="size-4 text-muted-foreground" aria-hidden="true" /></div>
              <div class="min-w-0 flex-1">
                <div class="flex flex-wrap items-center gap-1.5">
                  <h3 class="truncate text-[13px] font-semibold">{d.name}</h3>
                  <Badge variant="outline">{d.kind === 'ntfy' ? t('settings.notifications.kindNtfy') : t('settings.notifications.kindWebhook')}</Badge>
                  <Badge variant={d.enabled ? 'success' : 'secondary'}>{d.enabled ? t('settings.notifications.enabledBadge') : t('settings.notifications.disabledBadge')}</Badge>
                  <Badge variant="outline">{t('settings.notifications.privacyMax')}: {privacyLabel(d.privacyMax)}</Badge>
                  {#if d.kind === 'ntfy'}<Badge variant="outline">{t('settings.notifications.priority')}: {d.priority ?? 3}</Badge>{/if}
                </div>
                <p class="mt-1 break-all text-[11px] text-muted-foreground">
                  {#if d.kind === 'ntfy'}
                    {t('settings.notifications.topic')}: <span class="font-mono">{d.topic || '—'}</span>
                    {#if d.endpointHost} · {d.endpointHost}{/if}
                  {:else}
                    <span class="font-mono">{t('settings.notifications.endpointHost', { host: d.endpointHost || '—' })}</span>
                  {/if}
                  {#if d.clickLink} · {t('settings.notifications.clickLink')}{/if}
                  {#if d.titleFormat} · {t('settings.notifications.titleFormat')}: <span class="font-mono">{d.titleFormat}</span>{/if}
                </p>
                <div class="mt-1 flex flex-wrap items-center gap-1.5 text-[11px]">
                  {#if d.kind === 'ntfy'}
                    {#if d.hasToken}<Badge variant="success">{t('settings.notifications.secretConfigured')}</Badge>{:else}<Badge variant="outline">{t('settings.notifications.secretNotConfigured')}</Badge>{/if}
                  {:else}
                    {#if d.hasSecret}<Badge variant="success">{t('settings.notifications.secretConfigured')}</Badge>{:else}<Badge variant="outline">{t('settings.notifications.secretNotConfigured')}</Badge>{/if}
                  {/if}
                  {#if d.privacyMax && d.privacyMax !== 'generic'}
                    <span class="text-muted-foreground">{t('settings.notifications.fieldsCount', { fields: optionsForPrivacyMax(d.privacyMax).length, details: optionsForPrivacyMax(d.privacyMax).join(', ') || '—' })}</span>
                  {/if}
                </div>
              </div>
              <div class="flex flex-wrap items-center gap-1.5">
                <Button variant="outline" size="sm" loading={testingId === d.id} disabled={Boolean(testingId)} onclick={() => testDestination(d)}>
                  {#if testingId !== d.id}<Send class="size-3.5" aria-hidden="true" />{/if}
                  {testingId === d.id ? t('settings.notifications.testing') : t('settings.notifications.test')}
                </Button>
                <Button variant="ghost" size="sm" onclick={() => openEdit(d)}><Pencil class="size-3.5" aria-hidden="true" /> {t('common.edit')}</Button>
                {#if d.hasToken || d.hasSecret}
                  <Button variant="ghost" size="sm" onclick={() => { revokeTarget = d; revokeOpen = true; }}><KeyRound class="size-3.5" aria-hidden="true" /> {t('settings.notifications.secretRevoke')}</Button>
                {/if}
                <Button variant="ghost" size="sm" onclick={() => { deleteTarget = d; deleteOpen = true; }} aria-label={t('common.delete')}><Trash2 class="size-3.5" aria-hidden="true" /></Button>
              </div>
            </div>
            {#if tr && tr.message}
              <p class={cn('mt-2 flex items-start gap-1.5 rounded-md border px-2 py-1.5 text-[11px]', tr.ok ? 'border-success-border bg-success-bg text-success-fg' : 'border-destructive/40 bg-destructive/5 text-destructive')} role={tr.ok ? 'status' : 'alert'}>
                {#if tr.ok}<CheckCircle2 class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />{:else}<CircleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />{/if}
                <span>{tr.message}</span>
              </p>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}

    <!-- Fallback destinations list -->
    <div class="mt-4 rounded-lg border border-border bg-background p-3">
      <div class="flex flex-wrap items-start justify-between gap-2">
        <div>
          <h3 class="text-xs font-semibold">{t('settings.notifications.fallbackTitle')}</h3>
          <p class="mt-0.5 text-[11px] text-muted-foreground">{t('settings.notifications.fallbackHint')}</p>
        </div>
        {#if fallbackHasOverride}
          <Badge variant="primary">{t('settings.overridden')}</Badge>
        {/if}
      </div>
      {#if fallbackError}<div class="banner banner-destructive mt-2" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{fallbackError}</span></div>{/if}
      {#if destinations.length === 0}
        <p class="mt-2 text-xs text-muted-foreground">{t('settings.notifications.noDestinations')}</p>
      {:else}
        <div class="mt-2 flex flex-wrap gap-2">
          {#each destinations as d (d.id)}
            <label class={cn('flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-xs', fallbackSelection.includes(d.id) ? 'border-primary/50 bg-accent' : 'border-border')}>
              <Checkbox checked={fallbackSelection.includes(d.id)} ariaLabel={d.name} onCheckedChange={(v) => toggleFallback(d.id, v)} />
              <span class="font-medium">{d.name}</span>
              <span class="text-[10.5px] text-muted-foreground">{d.kind}</span>
            </label>
          {/each}
        </div>
      {/if}
      <div class="mt-2 flex flex-wrap justify-end gap-2">
        {#if fallbackHasOverride}
          <Button variant="ghost" size="sm" disabled={fallbackSaving} onclick={resetFallback}>{t('settings.resetOverride')}</Button>
        {/if}
        <Button variant="outline" size="sm" loading={fallbackSaving} disabled={fallbackBaselineSorted === fallbackEffectiveSorted} onclick={saveFallback}>{t('common.save')}</Button>
      </div>
    </div>
  </section>
</div>

<!-- Destination editor -->
<Dialog
  bind:open={dialogOpen}
  title={editingId ? t('settings.notifications.editDestination') : t('settings.notifications.addDestination')}
  description={t('settings.notifications.intro')}
  size="lg"
>
  <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void saveDestination(); }}>
    <ErrorSummary errors={formSummaryErrors} />
    {#if formError}<div class="banner banner-destructive" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{formError}</span></div>{/if}
    <div class="grid gap-3 sm:grid-cols-2">
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.notifications.name')}</span>
        <Input id="field-name" bind:value={form.name} invalid={Boolean(fieldErrors.name)} aria-label={t('settings.notifications.name')} />
      </label>
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.notifications.kind')}</span>
        <Select value={form.kind} options={kindOptions} ariaLabel={t('settings.notifications.kind')} onValueChange={(v) => { form.kind = v === 'webhook' ? 'webhook' : 'ntfy'; fieldErrors = {}; }} />
      </label>
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.notifications.privacyMax')}</span>
        <Select value={form.privacyMax} options={privacyOptions} ariaLabel={t('settings.notifications.privacyMax')} onValueChange={(v) => { form.privacyMax = v; }} />
        <span class="text-[10.5px] text-muted-foreground">{t('settings.notifications.privacyMaxHint')}</span>
      </label>
      <div class="flex flex-col gap-1">
        <span class="label-text">{t('settings.notifications.enabled')}</span>
        <div class="flex h-[var(--control-h)] items-center gap-2">
          <Switch checked={form.enabled} ariaLabel={t('settings.notifications.enabled')} onCheckedChange={(v) => { form.enabled = v; }} />
          <span class="text-xs text-muted-foreground">{form.enabled ? t('common.enabled') : t('common.disabled')}</span>
        </div>
      </div>
    </div>

    {#if form.kind === 'ntfy'}
      <div class="grid gap-3 sm:grid-cols-2">
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.topic')}</span>
          <Input id="field-topic" bind:value={form.topic} invalid={Boolean(fieldErrors.topic)} placeholder={t('settings.notifications.topic')} aria-label={t('settings.notifications.topic')} />
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.endpoint')}</span>
          <Input id="field-ntfy-endpoint" bind:value={form.endpoint} invalid={Boolean(fieldErrors.endpoint)} placeholder={editingId ? t('settings.notifications.endpointKeep') : 'https://ntfy.sh'} aria-label={t('settings.notifications.endpoint')} />
          <span class="text-[10.5px] text-muted-foreground">{editingId ? t('settings.notifications.endpointKeep') : t('settings.notifications.endpointNtfy')}</span>
          {#if fieldErrors.endpoint}<span class="field-error">{fieldErrors.endpoint}</span>{/if}
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.token')}</span>
          <Input type="password" autocomplete="new-password" value={form.token} placeholder={editingDest?.hasToken ? t('settings.notifications.secretKeep') : t('common.optional')} aria-label={t('settings.notifications.token')} oninput={(e) => { form.token = e.currentTarget.value; }} />
          {#if editingDest?.hasToken}<span class="text-[10.5px] text-muted-foreground">{t('settings.notifications.secretConfigured')} · {t('settings.notifications.secretReplace')}</span>{/if}
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.priority')}</span>
          <Select value={String(form.priority)} options={priorityOptions} ariaLabel={t('settings.notifications.priority')} onValueChange={(v) => { form.priority = Number(v) || 3; }} />
          <span class="text-[10.5px] text-muted-foreground">{t('settings.notifications.ntfyWarning')}</span>
        </label>
      </div>
    {:else}
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.notifications.endpoint')}</span>
        <Input id="field-endpoint" bind:value={form.endpoint} invalid={Boolean(fieldErrors.endpoint)} placeholder={editingId ? t('settings.notifications.endpointKeep') : 'https://example.com/hook'} aria-label={t('settings.notifications.endpoint')} />
        <span class="text-[10.5px] text-muted-foreground">{editingId ? t('settings.notifications.endpointKeep') : t('settings.notifications.endpointWebhook')}</span>
      </label>
      <div class="grid gap-3 sm:grid-cols-2">
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.webhookSecret')}</span>
          <Input type="password" autocomplete="new-password" value={form.secret} placeholder={editingDest?.hasSecret ? t('settings.notifications.secretKeep') : t('common.optional')} aria-label={t('settings.notifications.webhookSecret')} oninput={(e) => { form.secret = e.currentTarget.value; }} />
          {#if editingDest?.hasSecret}<span class="text-[10.5px] text-muted-foreground">{t('settings.notifications.secretConfigured')} · {t('settings.notifications.secretReplace')}</span>{/if}
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.secretHeader')}</span>
          <Input bind:value={form.header} placeholder={t('settings.notifications.secretHeader')} aria-label={t('settings.notifications.secretHeader')} />
        </label>
      </div>
      {#if editingDest?.hasSecret}
        <label class="flex items-center gap-2 text-xs"><Checkbox checked={clearSecret} onCheckedChange={(v) => { clearSecret = v; }} ariaLabel={t('settings.notifications.secretRevoke')} /><span>{t('settings.notifications.secretRevoke')}</span></label>
      {/if}
    {/if}

    <div class="grid gap-3 sm:grid-cols-2">
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.notifications.titleFormat')}</span>
        <Input bind:value={form.titleFormat} placeholder={"{sender} · {subject}"} aria-label={t('settings.notifications.titleFormat')} />
        <span class="text-[10.5px] text-muted-foreground">{t('settings.notifications.disclosure.description')}</span>
      </label>
      <label class="flex items-center gap-2 self-end pb-1 text-xs">
        <Checkbox checked={form.clickLink} onCheckedChange={(v) => { form.clickLink = v; }} ariaLabel={t('settings.notifications.clickLink')} />
        <span>{t('settings.notifications.clickLink')}</span>
      </label>
    </div>
    {#if form.kind === 'ntfy' && editingDest?.hasToken}
      <label class="flex items-center gap-2 text-xs"><Checkbox checked={clearSecret} onCheckedChange={(v) => { clearSecret = v; }} ariaLabel={t('settings.notifications.secretRevoke')} /><span>{t('settings.notifications.secretRevoke')}</span></label>
    {/if}

    <div class="flex flex-wrap justify-end gap-2 pt-1">
      <Button variant="ghost" type="button" disabled={saving} onclick={() => { dialogOpen = false; }}>{t('common.cancel')}</Button>
      <Button variant="primary" type="submit" loading={saving}>{t('settings.notifications.save')}</Button>
    </div>
  </form>
</Dialog>

<AlertDialog
  bind:open={revokeOpen}
  title={t('settings.notifications.secretRevoke')}
  description={t('settings.notifications.revokeSecretBody', { name: revokeTarget?.name || '' })}
  confirmLabel={t('settings.notifications.secretRevoke')}
  destructive
  pending={revoking}
  onConfirm={revokeSecret}
  onCancel={() => { revokeTarget = null; }}
/>

<AlertDialog
  bind:open={deleteOpen}
  title={t('settings.notifications.deleteTitle')}
  description={t('settings.notifications.deleteBody', { name: deleteTarget?.name || '' })}
  confirmLabel={t('common.delete')}
  destructive
  pending={deleting}
  onConfirm={deleteDestination}
  onCancel={() => { deleteTarget = null; }}
/>
