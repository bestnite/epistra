<script lang="ts">
  import { ApiError, api, type Destination, type SettingsResponse, type TelegramChat } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode, hasKey } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { statusStore } from '$lib/status.svelte';
  import { cn, jsonEqual } from '$lib/utils';
  import RegistryFields from '$lib/components/settings/RegistryFields.svelte';
  import SettingsCard from '$lib/components/settings/SettingsCard.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Switch from '$lib/components/ui/Switch.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import ErrorSummary, { type SummaryError } from '$lib/components/ui/ErrorSummary.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import {
    BROWSER_NOTIFY_STATE_EVENT,
    browserClientId,
    cleanupBrowserPushForDeletedDestination,
    disableWebPush,
    enableWebPush,
    notificationPermission,
    pushActiveHere,
    pushSupportedHere,
    syncBrowserPushState,
    type NotificationPermissionState
  } from '$lib/browser-notifications';
  import {
    Plus, Send, Pencil, Trash2, KeyRound, Bell, Webhook, Radio, CheckCircle2, CircleAlert,
    LoaderCircle, RefreshCw, ShieldOff, MonitorSmartphone, MessageCircle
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
  const status = $derived(statusStore.summary);
  let testingId = $state('');
  let testResults = $state<Record<string, { ok: boolean; message: string }>>({});
  let revokeTarget = $state<Destination | null>(null);
  let revokeOpen = $state(false);
  let revoking = $state(false);
  let deleteTarget = $state<Destination | null>(null);
  let deleteOpen = $state(false);
  let deleting = $state(false);
  let permission = $state<NotificationPermissionState>('unsupported');
  let pushOn = $state(false);
  let pushSupported = $state(false);
  let browserBusy = $state('');
  let browserError = $state('');
  let browserNotice = $state('');

  let dialogOpen = $state(false);
  let editingId = $state('');
  let saving = $state(false);
  let formError = $state('');
  let fieldErrors = $state<Record<string, string>>({});
  let clearSecret = $state(false);
  let form = $state({
    name: '',
    kind: 'ntfy' as 'ntfy' | 'webhook' | 'telegram' | 'webpush',
    enabled: false,
    privacyMax: 'full',
    endpoint: '',
    topic: '',
    token: '',
    priority: 3,
    titleFormat: '',
    clickLink: false,
    chatId: '',
    messageThreadId: '',
    format: 'html' as 'html' | 'plain',
    silent: true,
    secret: '',
    header: ''
  });
  let telegramChats = $state<TelegramChat[]>([]);
  let telegramBot = $state('');
  let telegramProbeError = $state('');
  let telegramProbing = $state(false);
  let telegramProbed = $state(false);

  // Fallback destination list (string_list key)
  let fallbackSelection = $state<string[]>([]);
  let fallbackSaving = $state(false);
  let fallbackError = $state('');
  let lastFallbackKey = '';

  const fallbackItem = $derived(response.snapshot?.items?.['notifications.fallbackDestinationIds'] || null);
  const fallbackDef = $derived(response.definitions.find((d) => d.key === 'notifications.fallbackDestinationIds'));
  const fallbackEffective = $derived.by<string[]>(() => {
    const v = fallbackItem?.value;
    return Array.isArray(v) ? v.map((x) => String(x)) : [];
  });
  const knownFallbackIds = $derived(new Set(destinations.map((d) => d.id)));
  const fallbackVisible = $derived(fallbackEffective.filter((id) => knownFallbackIds.has(id)));
  const fallbackKey = $derived(`${mailboxId || 'global'}|${JSON.stringify([...fallbackEffective].sort())}|${JSON.stringify([...knownFallbackIds].sort())}`);
  const fallbackHasOverride = $derived.by(() => {
    if (mailboxId) return fallbackItem?.mailbox !== undefined && fallbackItem?.mailbox !== null;
    if (fallbackItem?.global === undefined || fallbackItem?.global === null) return false;
    const defValue = fallbackItem.default !== undefined ? fallbackItem.default : fallbackDef?.default;
    return !jsonEqual(fallbackItem.global, defValue);
  });
  const fallbackBaselineSorted = $derived([...fallbackSelection].sort().join(','));
  const fallbackEffectiveSorted = $derived([...fallbackVisible].sort().join(','));

  $effect(() => {
    const key = fallbackKey;
    if (key === lastFallbackKey) return;
    lastFallbackKey = key;
    fallbackSelection = [...fallbackVisible];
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
      await syncBrowserPushState(destinations);
      refreshBrowserState();
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
    }
  }

  $effect(() => {
    void loadDestinations(true);
  });

  $effect(() => {
    const refresh = () => refreshBrowserState();
    window.addEventListener(BROWSER_NOTIFY_STATE_EVENT, refresh);
    window.addEventListener('focus', refresh);
    document.addEventListener('visibilitychange', refresh);
    return () => {
      window.removeEventListener(BROWSER_NOTIFY_STATE_EVENT, refresh);
      window.removeEventListener('focus', refresh);
      document.removeEventListener('visibilitychange', refresh);
    };
  });

  function refreshBrowserState() {
    permission = notificationPermission();
    pushSupported = pushSupportedHere();
    pushOn = pushSupported && pushActiveHere();
  }

  async function togglePush(enabled: boolean) {
    browserError = '';
    browserNotice = '';
    browserBusy = 'push';
    try {
      if (!enabled) {
        const mine = destinations.find((d) => d.kind === 'webpush' && d.clientId === browserClientId());
        await disableWebPush(mine);
        browserNotice = t('settings.notifications.browserPushDisabled');
      } else {
        const res = await enableWebPush();
        if (res.ok) {
          browserNotice = t('settings.notifications.browserPushSaved');
        } else if (res.error === 'denied') {
          browserError = t('settings.notifications.browserPermissionDenied');
        } else if (res.error === 'dismissed') {
          browserError = t('settings.notifications.browserPermissionNotGranted');
        } else if (res.error === 'unsupported') {
          browserError = t('settings.notifications.browserPushUnsupported');
        } else {
          browserError = t('settings.notifications.browserPushFailed', { reason: localizeError(res.detail || res.error || 'unknown') });
        }
      }
      await loadDestinations(false);
      refreshBrowserState();
    } catch (err) {
      browserError = localizeError(err);
    } finally {
      browserBusy = '';
      refreshBrowserState();
    }
  }

  const privacyOptions = $derived([
    { value: 'generic', label: t('option.generic') },
    { value: 'mailbox', label: t('option.mailbox') },
    { value: 'sender', label: t('option.sender') },
    { value: 'subject', label: t('option.subject') },
    { value: 'full', label: t('option.full') }
  ]);
  const kindOptions = $derived([
    { value: 'ntfy', label: t('settings.notifications.kindNtfy') },
    { value: 'webhook', label: t('settings.notifications.kindWebhook') },
    { value: 'telegram', label: t('settings.notifications.kindTelegram') }
  ]);
  const formatOptions = $derived([
    { value: 'html', label: t('settings.notifications.formatHtml') },
    { value: 'plain', label: t('settings.notifications.formatPlain') }
  ]);
  const priorityOptions = $derived([1, 2, 3, 4, 5].map((n) => ({ value: String(n), label: String(n) })));

  function privacyLabel(v: string): string {
    const k = `option.${v}`;
    return hasKey(k) ? t(k) : v;
  }

  function kindIcon(kind: string) {
    if (kind === 'ntfy') return Radio;
    if (kind === 'webpush') return MonitorSmartphone;
    if (kind === 'telegram') return MessageCircle;
    return Webhook;
  }

  function kindOptionLabel(kind: string, title?: string, username?: string): string {
    const titleText = (title || '').trim();
    const handle = username ? `@${username}` : '';
    if (titleText && handle && !titleText.includes(handle)) return `${titleText} · ${handle}`;
    return titleText || handle || t('settings.notifications.telegramChatUntitled');
  }

  function resetTelegramProbe() {
    telegramChats = [];
    telegramBot = '';
    telegramProbeError = '';
    telegramProbed = false;
  }

  function setFormKind(kind: 'ntfy' | 'webhook' | 'telegram') {
    const previous = form.kind;
    form.kind = kind;
    fieldErrors = {};
    resetTelegramProbe();
    if (kind === 'telegram' && previous !== 'telegram' && !editingId) {
      form.clickLink = true;
      form.silent = true;
      form.format = 'html';
    }
  }

  function openCreate() {
    editingId = '';
    form = {
      name: '', kind: 'ntfy', enabled: false, privacyMax: 'full', endpoint: '', topic: '', token: '',
      priority: 3, titleFormat: '', clickLink: false, chatId: '', messageThreadId: '', format: 'html',
      silent: true, secret: '', header: ''
    };
    formError = '';
    fieldErrors = {};
    clearSecret = false;
    resetTelegramProbe();
    dialogOpen = true;
  }

  function openEdit(d: Destination) {
    editingId = d.id;
    form = {
      name: d.name || '',
      kind: d.kind === 'webpush' ? 'webpush' : d.kind === 'webhook' ? 'webhook' : d.kind === 'telegram' ? 'telegram' : 'ntfy',
      enabled: Boolean(d.enabled),
      privacyMax: d.privacyMax || 'full',
      endpoint: '',
      topic: d.topic || '',
      token: '',
      priority: typeof d.priority === 'number' ? d.priority : 3,
      titleFormat: d.titleFormat || '',
      clickLink: Boolean(d.clickLink),
      chatId: d.chatId || '',
      messageThreadId: typeof d.messageThreadId === 'number' && d.messageThreadId > 0 ? String(d.messageThreadId) : '',
      format: d.format === 'plain' ? 'plain' : 'html',
      silent: d.kind === 'telegram' ? Boolean(d.silent) : true,
      secret: '',
      header: ''
    };
    formError = '';
    fieldErrors = {};
    clearSecret = false;
    resetTelegramProbe();
    dialogOpen = true;
  }

  function validateForm(): Record<string, string> {
    const errs: Record<string, string> = {};
    if (!form.name.trim()) errs.name = t('settings.notifications.nameRequired');
    if (form.kind === 'ntfy' && !form.topic.trim()) errs.topic = t('settings.notifications.topicRequired');
    if ((form.kind === 'ntfy' || form.kind === 'webhook') && !editingId && !form.endpoint.trim()) errs.endpoint = t('settings.notifications.endpointRequired');
    if (form.kind === 'telegram') {
      if (!/^-?[0-9]{1,20}$/.test(form.chatId.trim())) errs.chatId = t('settings.notifications.chatIdRequired');
      if (form.messageThreadId.trim() && !/^[0-9]{1,18}$/.test(form.messageThreadId.trim())) errs.messageThreadId = t('settings.notifications.messageThreadIdInvalid');
      if (!form.token.trim() && (!editingId || !editingDest?.hasToken)) errs.token = t('settings.notifications.telegramTokenRequired');
    }
    return errs;
  }

  async function probeTelegramChats() {
    if (telegramProbing) return;
    telegramProbeError = '';
    telegramProbed = false;
    telegramChats = [];
    const token = form.token.trim();
    if (!token && !editingId) {
      fieldErrors = { ...fieldErrors, token: t('settings.notifications.telegramTokenRequired') };
      return;
    }
    if (!token && editingId && !editingDest?.hasToken) {
      fieldErrors = { ...fieldErrors, token: t('settings.notifications.telegramTokenRequired') };
      return;
    }
    telegramProbing = true;
    try {
      const res = await api.notifications.telegramChats({
        token: token || undefined,
        destinationId: editingId || undefined
      });
      telegramBot = res.botUsername || '';
      telegramChats = res.chats || [];
      telegramProbed = true;
      if (res.error) {
        const key = `settings.notifications.telegramError.${res.error}`;
        telegramProbeError = hasKey(key) ? t(key) : t('settings.notifications.telegramProbeFailed');
      }
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        fieldErrors = { ...fieldErrors, ...err.fieldErrors() };
      } else {
        telegramProbeError = localizeError(err);
      }
    } finally {
      telegramProbing = false;
    }
  }

  function selectTelegramChat(chat: TelegramChat) {
    form.chatId = chat.id;
    if (typeof chat.messageThreadId === 'number' && chat.messageThreadId > 0) {
      form.messageThreadId = String(chat.messageThreadId);
    }
    fieldErrors = { ...fieldErrors };
    delete fieldErrors.chatId;
  }

  async function saveDestination() {
    if (saving) return;
    formError = '';
    const errs = validateForm();
    fieldErrors = errs;
    if (Object.keys(errs).length) return;
    saving = true;
    try {
      if (editingId && form.kind === 'webpush') {
        await api.notifications.updateDestination(editingId, {
          name: form.name.trim(),
          kind: 'webpush',
          enabled: form.enabled,
          privacyMax: form.privacyMax,
          titleFormat: form.titleFormat.trim()
        });
        dialogOpen = false;
        await loadDestinations(false);
        app.toast({ title: t('settings.notifications.saved'), variant: 'success' });
        return;
      }
      const base = {
        name: form.name.trim(),
        kind: form.kind,
        enabled: form.enabled,
        privacyMax: form.privacyMax,
        endpoint: form.kind === 'ntfy' || form.kind === 'webhook' ? form.endpoint.trim() || undefined : undefined,
        topic: form.kind === 'ntfy' ? form.topic.trim() : undefined,
        priority: form.kind === 'ntfy' ? Number(form.priority) : undefined,
        titleFormat: form.titleFormat.trim() || undefined,
        clickLink: form.clickLink,
        chatId: form.kind === 'telegram' ? form.chatId.trim() : undefined,
        messageThreadId: form.kind === 'telegram' ? (form.messageThreadId.trim() ? Number(form.messageThreadId.trim()) : 0) : undefined,
        format: form.kind === 'telegram' ? form.format : undefined,
        silent: form.kind === 'telegram' ? form.silent : undefined
      };
      if (!editingId) {
        const input: Record<string, unknown> = { ...base };
        if ((form.kind === 'ntfy' || form.kind === 'telegram') && form.token.trim()) input.token = form.token.trim();
        if (form.kind === 'webhook') {
          if (form.secret.trim()) input.secret = form.secret.trim();
          if (form.header.trim()) input.header = form.header.trim();
        }
        await api.notifications.createDestination(input as unknown as Parameters<typeof api.notifications.createDestination>[0]);
      } else {
        await api.notifications.updateDestination(editingId, base as Parameters<typeof api.notifications.updateDestination>[1]);
        if (clearSecret) {
          await api.notifications.setDestinationSecret(editingId, { clear: true });
        } else if ((form.kind === 'ntfy' || form.kind === 'telegram') && form.token.trim()) {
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
      const removed = deleteTarget;
      await api.notifications.deleteDestination(d.id);
      if (removed && removed.kind === 'webpush' && removed.clientId === browserClientId()) {
        await cleanupBrowserPushForDeletedDestination(removed);
      }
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
      app.toast({ title: t(mailboxId ? 'settings.resetDone' : 'settings.resetDefaultDone'), variant: 'success', duration: 1600 });
    } catch (err) {
      fallbackError = localizeError(err);
    } finally {
      fallbackSaving = false;
    }
  }

  const formSummaryErrors = $derived.by<SummaryError[]>(() => Object.entries(fieldErrors).map(([field, message]) => {
    let label = hasKey(`settings.notifications.${field}`) ? t(`settings.notifications.${field}`) : field;
    if (field === 'token' && form.kind === 'telegram' && hasKey('settings.notifications.telegramToken')) {
      label = t('settings.notifications.telegramToken');
    }
    return { field, label, message };
  }));

  const editingDest = $derived(destinations.find((d) => d.id === editingId) || null);
  const workersPaused = $derived(Boolean(status?.workersPaused));
  const preferenceKeys = $derived(
    mailboxId
      ? ['notifications.enabled', 'notifications.unreadOnly', 'notifications.catchUpHours']
      : ['notifications.mailboxAuthAlerts', 'notifications.enabled', 'notifications.unreadOnly', 'notifications.catchUpHours']
  );
</script>

<div class="flex flex-col gap-4">
  {#if workersPaused}
    <Banner variant="warning">{t('settings.notifications.pausedBanner')}</Banner>
  {/if}

  <RegistryFields
    title={t('settings.notifications.notifySectionTitle')}
    keys={preferenceKeys}
    {response}
    {mailboxId}
    bind:dirty={regDirty}
    {onSaved}
  />


  <SettingsCard id="notifications-destinations" title={t('settings.notifications.destinationsTitle')} bodyClass="p-0">
    {#snippet actions()}
      <IconButton label={t('common.refresh')} size="sm" disabled={loading} onclick={() => loadDestinations(false)}>
        <RefreshCw class={loading ? 'size-3.5 animate-spin' : 'size-3.5'} aria-hidden="true" />
      </IconButton>
      <Button variant="primary" size="sm" onclick={openCreate}><Plus class="size-3.5" aria-hidden="true" /> {t('settings.notifications.addDestination')}</Button>
    {/snippet}

    {#if loadError}
      <Banner variant="destructive" className="m-4">
        {#snippet actions()}<Button variant="outline" size="sm" onclick={() => loadDestinations(false)}>{t('common.retry')}</Button>{/snippet}
        <span class="flex-1">{loadError}</span>
      </Banner>
    {:else if loading && destinations.length === 0}
      <div class="flex items-center gap-2 p-5 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('common.loading')}</div>
    {:else if destinations.length === 0}
      <div class="flex flex-col items-center gap-2 px-5 py-10 text-center">
        <span class="empty-icon"><Bell class="size-5" aria-hidden="true" /></span>
        <p class="text-sm font-medium">{t('settings.notifications.noDestinations')}</p>
        <Button variant="outline" size="sm" onclick={openCreate}><Plus class="size-3.5" aria-hidden="true" /> {t('settings.notifications.addDestination')}</Button>
      </div>
    {:else}
      <ul>
        {#each destinations as d (d.id)}
          {@const KIcon = kindIcon(d.kind)}
          {@const tr = testResults[d.id]}
          <li class="destination-item">
            <span class="dest-icon"><KIcon class="size-4" aria-hidden="true" /></span>
            <div class="dest-copy">
              <span class="dest-name">{d.name}</span>
              <span class="dest-meta">
                {#if d.kind === 'ntfy'}
                  {d.endpointHost || 'ntfy.sh'} · {d.topic || '—'}
                {:else if d.kind === 'webpush'}
                  {t('settings.notifications.kindWebPush')} · {d.endpointHost || '—'} · {privacyLabel(d.privacyMax)}
                {:else if d.kind === 'telegram'}
                  {t('settings.notifications.kindTelegram')} · {d.chatId || '—'}{d.messageThreadId ? ` #${d.messageThreadId}` : ''} · {privacyLabel(d.privacyMax)}
                {:else}
                  {d.endpointHost || '—'} · {privacyLabel(d.privacyMax)}
                {/if}
              </span>
            </div>
            <div class="dest-actions">
              {#if d.kind !== 'webpush' && (d.hasToken || d.hasSecret)}
                <span class="inline-flex text-muted-foreground" title={t('settings.notifications.secretConfigured')} aria-label={t('settings.notifications.secretConfigured')} role="img">
                  <KeyRound class="size-3.5" aria-hidden="true" />
                </span>
              {/if}
              <span class={cn('badge', d.enabled ? 'badge-success' : 'badge-outline')}>{d.enabled ? t('settings.notifications.enabledBadge') : t('settings.notifications.disabledBadge')}</span>
              <IconButton
                label={testingId === d.id ? t('settings.notifications.testing') : t('settings.notifications.test')}
                size="sm"
                disabled={Boolean(testingId)}
                onclick={() => testDestination(d)}
              >
                {#if testingId === d.id}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<Send class="size-3.5" aria-hidden="true" />{/if}
              </IconButton>
              <IconButton label={t('common.edit')} size="sm" onclick={() => openEdit(d)}>
                <Pencil class="size-3.5" aria-hidden="true" />
              </IconButton>
              {#if d.kind !== 'webpush' && d.kind !== 'telegram' && (d.hasToken || d.hasSecret)}
                <IconButton label={t('settings.notifications.secretRevoke')} size="sm" onclick={() => { revokeTarget = d; revokeOpen = true; }}>
                  <KeyRound class="size-3.5" aria-hidden="true" />
                </IconButton>
              {/if}
              <IconButton label={t('common.delete')} size="sm" onclick={() => { deleteTarget = d; deleteOpen = true; }}>
                <Trash2 class="size-3.5" aria-hidden="true" />
              </IconButton>
            </div>
          </li>
          {#if tr && tr.message}
            <li class="border-t border-border px-5 py-2">
              <p class={cn('flex items-start gap-1.5 rounded-[var(--radius-sm)] border px-2 py-1.5 text-xs', tr.ok ? 'border-success-border bg-success-bg text-success-fg' : 'border-destructive/40 bg-destructive/5 text-destructive')} role={tr.ok ? 'status' : 'alert'}>
                {#if tr.ok}<CheckCircle2 class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />{:else}<CircleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />{/if}
                <span>{tr.message}</span>
              </p>
            </li>
          {/if}
        {/each}
      </ul>
    {/if}

  </SettingsCard>

  <SettingsCard id="notifications-fallback" title={t('settings.notifications.fallbackTitle')} help={t('settings.notifications.fallbackHint')}>
    {#if fallbackError}<Banner variant="destructive">{fallbackError}</Banner>{/if}
    {#if destinations.length === 0}
      <p class="text-xs text-muted-foreground">{t('settings.notifications.noDestinations')}</p>
    {:else}
      <div class="flex flex-wrap gap-2">
        {#each destinations as d (d.id)}
          <label class={cn('flex items-center gap-2 rounded-[var(--radius-sm)] border px-2.5 py-1.5 text-xs', fallbackSelection.includes(d.id) ? 'border-primary/50 bg-accent' : 'border-border')}>
            <Checkbox checked={fallbackSelection.includes(d.id)} ariaLabel={d.name} onCheckedChange={(v) => toggleFallback(d.id, v)} />
            <span class="font-medium">{d.name}</span>
          </label>
        {/each}
      </div>
    {/if}
    {#snippet footer()}
      {#if fallbackHasOverride}
        <Button variant="ghost" size="sm" disabled={fallbackSaving} onclick={resetFallback}>{mailboxId ? t('settings.resetOverride') : t('settings.resetDefault')}</Button>
      {/if}
      <Button variant="outline" size="sm" loading={fallbackSaving} disabled={fallbackBaselineSorted === fallbackEffectiveSorted} onclick={saveFallback}>{t('common.save')}</Button>
    {/snippet}
  </SettingsCard>

  <SettingsCard id="notifications-browser" title={t('settings.notifications.browserTitle')}>
    <div class="flex flex-col gap-4">
      {#if browserError}<Banner variant="destructive">{browserError}</Banner>{/if}
      {#if browserNotice}<Banner variant="success">{browserNotice}</Banner>{/if}

      <div class="flex flex-wrap items-start justify-between gap-3">
        <div class="min-w-0 flex-1">
          <h3 class="flex items-center gap-1.5 text-sm font-semibold">
            <MonitorSmartphone class="size-3.5" aria-hidden="true" />
            {t('settings.notifications.browserPushTitle')}
          </h3>
          <p class="mt-1 text-xs text-muted-foreground">{t('settings.notifications.browserPushHint')}</p>
          {#if permission === 'denied'}
            <p class="mt-1 text-xs text-destructive">{t('settings.notifications.browserPermissionDenied')}</p>
          {:else if !pushSupported}
            <p class="mt-1 text-xs text-muted-foreground">{t('settings.notifications.browserPushUnsupported')}</p>
          {/if}
        </div>
        <Button
          variant={pushOn ? 'outline' : 'primary'}
          size="sm"
          disabled={!pushSupported || browserBusy === 'push'}
          loading={browserBusy === 'push'}
          onclick={() => { void togglePush(!pushOn); }}
        >
          {pushOn ? t('settings.notifications.browserPushDisable') : t('settings.notifications.browserPushEnable')}
        </Button>
      </div>
    </div>
  </SettingsCard>
</div>

<!-- Destination editor -->
<Dialog
  bind:open={dialogOpen}
  title={editingId ? t('settings.notifications.editDestination') : t('settings.notifications.addDestination')}
  size="lg"
  closeOnOutsideClick={false}
>
  <form id="destination-form" class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void saveDestination(); }}>
    <ErrorSummary errors={formSummaryErrors} />
    {#if formError}<Banner variant="destructive">{formError}</Banner>{/if}
    <div class="grid gap-3 sm:grid-cols-2">
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.notifications.name')}</span>
        <Input id="field-name" bind:value={form.name} invalid={Boolean(fieldErrors.name)} aria-label={t('settings.notifications.name')} />
      </label>
      {#if form.kind === 'webpush'}
        <div class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.kind')}</span>
          <div class="flex h-[var(--control-h)] items-center gap-1.5 text-sm">
            <MonitorSmartphone class="size-3.5 text-muted-foreground" aria-hidden="true" />
            {t('settings.notifications.kindWebPush')}
          </div>
        </div>
      {:else}
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.kind')}</span>
          <Select value={form.kind} options={kindOptions} ariaLabel={t('settings.notifications.kind')} onValueChange={(v) => { setFormKind(v === 'webhook' ? 'webhook' : v === 'telegram' ? 'telegram' : 'ntfy'); }} />
        </label>
      {/if}
      <div class="flex flex-col gap-1">
        <div class="flex items-center gap-1">
          <label class="label-text" for="field-privacy-max">{t('settings.notifications.privacyMax')}</label>
          <HintTip text={t('settings.notifications.privacyMaxHint')} ariaLabel={t('common.helpLabel', { label: t('settings.notifications.privacyMax') })} />
        </div>
        <Select id="field-privacy-max" value={form.privacyMax} options={privacyOptions} ariaLabel={t('settings.notifications.privacyMax')} onValueChange={(v) => { form.privacyMax = v; }} />
      </div>
      <div class="flex flex-col gap-1">
        <span class="label-text">{t('settings.notifications.enabled')}</span>
        <div class="flex h-[var(--control-h)] items-center gap-2">
          <Switch checked={form.enabled} ariaLabel={t('settings.notifications.enabled')} onCheckedChange={(v) => { form.enabled = v; }} />
        </div>
      </div>
    </div>

    {#if form.kind === 'webpush'}
      <p class="rounded-[var(--radius-sm)] border border-border bg-muted/40 px-3 py-2 text-xs text-muted-foreground">
        {t('settings.notifications.webPushManagedHint')}
      </p>
    {:else if form.kind === 'ntfy'}
      <div class="grid gap-3 sm:grid-cols-2">
        <label class="flex flex-col gap-1">
          <span class="flex items-center gap-1">
            <span class="label-text">{t('settings.notifications.topic')}</span>
            <HintTip text={t('settings.notifications.ntfyWarning')} ariaLabel={t('common.helpLabel', { label: t('settings.notifications.topic') })} />
          </span>
          <Input id="field-topic" bind:value={form.topic} invalid={Boolean(fieldErrors.topic)} placeholder={t('settings.notifications.topic')} aria-label={t('settings.notifications.topic')} />
        </label>
        <label class="flex flex-col gap-1">
          <span class="flex items-center gap-1">
            <span class="label-text">{t('settings.notifications.endpoint')}</span>
            <HintTip text={editingId ? t('settings.notifications.endpointKeep') : t('settings.notifications.endpointNtfy')} ariaLabel={t('common.helpLabel', { label: t('settings.notifications.endpoint') })} />
          </span>
          <Input id="field-ntfy-endpoint" bind:value={form.endpoint} invalid={Boolean(fieldErrors.endpoint)} placeholder={editingId ? t('settings.notifications.endpointKeep') : 'https://ntfy.sh'} aria-label={t('settings.notifications.endpoint')} />
          {#if fieldErrors.endpoint}<span class="field-error">{fieldErrors.endpoint}</span>{/if}
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.token')}</span>
          <Input type="password" autocomplete="new-password" value={form.token} placeholder={editingDest?.hasToken ? t('settings.notifications.secretKeep') : undefined} aria-label={t('settings.notifications.token')} oninput={(e) => { form.token = e.currentTarget.value; }} />
          {#if editingDest?.hasToken}<span class="text-xs text-muted-foreground">{t('settings.notifications.secretConfigured')} · {t('settings.notifications.secretReplace')}</span>{/if}
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.priority')}</span>
          <Select value={String(form.priority)} options={priorityOptions} ariaLabel={t('settings.notifications.priority')} onValueChange={(v) => { form.priority = Number(v) || 3; }} />
        </label>
      </div>
    {:else if form.kind === 'telegram'}
      <div class="grid gap-3 sm:grid-cols-2">
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.telegramToken')}</span>
          <Input type="password" autocomplete="new-password" value={form.token} invalid={Boolean(fieldErrors.token)} placeholder={editingDest?.hasToken ? t('settings.notifications.secretKeep') : undefined} aria-label={t('settings.notifications.telegramToken')} oninput={(e) => { form.token = e.currentTarget.value; }} />
          {#if editingDest?.hasToken}<span class="text-xs text-muted-foreground">{t('settings.notifications.secretConfigured')} · {t('settings.notifications.secretReplace')}</span>{/if}
          {#if fieldErrors.token}<span class="field-error">{fieldErrors.token}</span>{/if}
        </label>
        <div class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.chatId')}</span>
          <div class="flex gap-2">
            <Input id="field-chat-id" bind:value={form.chatId} invalid={Boolean(fieldErrors.chatId)} placeholder="-1001234567890" aria-label={t('settings.notifications.chatId')} />
            <Button type="button" variant="outline" size="sm" loading={telegramProbing} onclick={() => { void probeTelegramChats(); }}>
              {t('settings.notifications.getChatId')}
            </Button>
          </div>
          {#if fieldErrors.chatId}<span class="field-error">{fieldErrors.chatId}</span>{/if}
        </div>
      </div>
      {#if telegramProbeError}
        <p class="text-xs text-destructive" role="alert">{telegramProbeError}</p>
      {/if}
      {#if telegramChats.length > 0}
        <div class="flex flex-col gap-1 rounded-[var(--radius-sm)] border border-border p-2">
          {#each telegramChats as chat (`${chat.id}:${chat.messageThreadId || 0}`)}
            <button
              type="button"
              class="flex items-center justify-between gap-2 rounded-[var(--radius-sm)] px-2 py-1.5 text-left text-xs hover:bg-accent"
              onclick={() => selectTelegramChat(chat)}
            >
              <span class="min-w-0 truncate">
                <span class="font-medium">{kindOptionLabel(chat.type, chat.title, chat.username)}</span>
                <span class="ml-1 text-muted-foreground">{chat.id}{chat.messageThreadId ? ` · #${chat.messageThreadId}` : ''}</span>
              </span>
              <span class="shrink-0 text-muted-foreground">{chat.type}</span>
            </button>
          {/each}
        </div>
      {:else if telegramProbed && telegramBot && !telegramProbeError}
        <p class="rounded-[var(--radius-sm)] border border-border bg-muted/40 px-3 py-2 text-xs text-muted-foreground">
          {t('settings.notifications.telegramStartHint', { bot: telegramBot })}
        </p>
      {/if}
      <div class="grid gap-3 sm:grid-cols-2">
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.messageThreadId')}</span>
          <Input bind:value={form.messageThreadId} invalid={Boolean(fieldErrors.messageThreadId)} inputmode="numeric" aria-label={t('settings.notifications.messageThreadId')} />
          {#if fieldErrors.messageThreadId}<span class="field-error">{fieldErrors.messageThreadId}</span>{/if}
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.format')}</span>
          <Select value={form.format} options={formatOptions} ariaLabel={t('settings.notifications.format')} onValueChange={(v) => { form.format = v === 'plain' ? 'plain' : 'html'; }} />
        </label>
      </div>
      <div class="flex items-center gap-2">
        <Switch checked={form.silent} ariaLabel={t('settings.notifications.silent')} onCheckedChange={(v) => { form.silent = v; }} />
        <span class="text-xs">{t('settings.notifications.silent')}</span>
        <HintTip text={t('settings.notifications.silentHint')} ariaLabel={t('common.helpLabel', { label: t('settings.notifications.silent') })} />
      </div>
    {:else}
      <label class="flex flex-col gap-1">
        <span class="flex items-center gap-1">
          <span class="label-text">{t('settings.notifications.endpoint')}</span>
          <HintTip text={editingId ? t('settings.notifications.endpointKeep') : t('settings.notifications.endpointWebhook')} ariaLabel={t('common.helpLabel', { label: t('settings.notifications.endpoint') })} />
        </span>
        <Input id="field-endpoint" bind:value={form.endpoint} invalid={Boolean(fieldErrors.endpoint)} placeholder={editingId ? t('settings.notifications.endpointKeep') : 'https://example.com/hook'} aria-label={t('settings.notifications.endpoint')} />
      </label>
      <div class="grid gap-3 sm:grid-cols-2">
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.notifications.webhookSecret')}</span>
          <Input type="password" autocomplete="new-password" value={form.secret} placeholder={editingDest?.hasSecret ? t('settings.notifications.secretKeep') : undefined} aria-label={t('settings.notifications.webhookSecret')} oninput={(e) => { form.secret = e.currentTarget.value; }} />
          {#if editingDest?.hasSecret}<span class="text-xs text-muted-foreground">{t('settings.notifications.secretConfigured')} · {t('settings.notifications.secretReplace')}</span>{/if}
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
        <span class="flex items-center gap-1">
          <span class="label-text">{t('settings.notifications.titleFormat')}</span>
          <HintTip text={t('settings.notifications.titleFormatHint')} ariaLabel={t('common.helpLabel', { label: t('settings.notifications.titleFormat') })} />
        </span>
        <Input bind:value={form.titleFormat} aria-label={t('settings.notifications.titleFormat')} />
      </label>
      {#if form.kind !== 'webpush'}
        <label class="flex items-center gap-2 self-end pb-1 text-xs">
          <Checkbox checked={form.clickLink} onCheckedChange={(v) => { form.clickLink = v; }} ariaLabel={t('settings.notifications.clickLink')} />
          <span>{t('settings.notifications.clickLink')}</span>
        </label>
      {/if}
    </div>
    {#if form.kind === 'ntfy' && editingDest?.hasToken}
      <label class="flex items-center gap-2 text-xs"><Checkbox checked={clearSecret} onCheckedChange={(v) => { clearSecret = v; }} ariaLabel={t('settings.notifications.secretRevoke')} /><span>{t('settings.notifications.secretRevoke')}</span></label>
    {/if}

  </form>
  {#snippet footer()}
    <Button variant="ghost" type="button" disabled={saving} onclick={() => { dialogOpen = false; }}>{t('common.cancel')}</Button>
    <Button variant="primary" type="submit" form="destination-form" loading={saving}>{t('settings.notifications.save')}</Button>
  {/snippet}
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
