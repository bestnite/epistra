<script lang="ts">
  import { onDestroy, onMount, type Snippet } from 'svelte';
  import {
    ApiError, api,
    type ConnectionsResponse, type ConnectionProvider, type Folder, type MailboxTestResult, type MailboxView, type StatusMailbox
  } from '$lib/api';
  import {
    t, localizeError, localizeApiErrorWithCode, errorCategory, mailboxStateLabel, providerName, folderRoleLabel, hasKey
  } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import { announceSyncStarted } from '$lib/sync-bus';
  import { resources } from '$lib/resources.svelte';
  import { statusStore } from '$lib/status.svelte';
  import { copyText, formatDate as fmtDate } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import NumberInput from '$lib/components/ui/NumberInput.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import SyncProgress from '$lib/components/SyncProgress.svelte';
  import HistoryDownloadDialog from '$lib/components/HistoryDownloadDialog.svelte';
  import Switch from '$lib/components/ui/Switch.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import Tooltip from '$lib/components/ui/Tooltip.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import SettingsCard from '$lib/components/settings/SettingsCard.svelte';
  import {
    Mail, Link2, Copy, Check, RefreshCw, Plus, Settings2, Play, CircleAlert, CheckCircle2,
    LoaderCircle, Pause, RotateCw, Trash2, ShieldAlert, Info, TriangleAlert, KeyRound,
    FolderTree, Clock, ChevronDown, ChevronRight, Server, Send, WandSparkles, PlugZap, Eraser, Pencil
  } from '@lucide/svelte';

  interface Props {
    mailboxes?: MailboxView[];
    onChanged?: () => void | Promise<void>;
    children?: Snippet;
  }

  let { mailboxes: propMailboxes = [], onChanged, children }: Props = $props();

  let providers = $state<ConnectionsResponse['providers'] | null>(null);
  let loading = $state(true);
  let loadError = $state('');
  const summaryById = $derived(new Map((statusStore.summary?.mailboxes || []).map((m) => [m.id, m])));
  const baseMailboxes = $derived(resources.mailboxes ?? propMailboxes);
  const mailboxes = $derived(baseMailboxes.map((m) => mergeLiveStatus(m, summaryById.get(m.id))));

  // Provider client configuration
  let providerEdits = $state<Record<'gmail' | 'graph', { clientId: string; secret: string; saving: boolean; error: string }>>({
    gmail: { clientId: '', secret: '', saving: false, error: '' },
    graph: { clientId: '', secret: '', saving: false, error: '' }
  });
  let copiedCallback = $state('');
  let copyResetTimer: ReturnType<typeof setTimeout> | undefined;
  let clearingProvider = $state<'gmail' | 'graph' | ''>('');
  let clearProviderOpen = $state(false);
  let expandedProvider = $state<'gmail' | 'graph' | ''>('');
  let providerDialogOpen = $state(false);

  // Per-mailbox action state
  let actionBusy = $state<Record<string, string>>({});
  let clearCacheTarget = $state<MailboxView | null>(null);
  let clearCacheOpen = $state(false);
  let removingTarget = $state<MailboxView | null>(null);
  let removeOpen = $state(false);
  let removeBusy = $state(false);
  let blockedTarget = $state<MailboxView | null>(null);
  let blockedOpen = $state(false);
  let blockedInfo = $state({ unresolvedAttempts: 0, draftCount: 0, detail: '' });
  let blockedBusy = $state(false);
  let blockedError = $state('');

  // IMAP / SMTP form
  let addOpen = $state(false);
  let historyOpen = $state(false);
  let historyTarget = $state<{ id: string; name: string } | null>(null);
  let creating = $state(false);
  let createError = $state('');
  let createFieldErrors = $state<Record<string, string>>({});
  let imapTest = $state<'idle' | 'busy' | 'ok' | 'fail'>('idle');
  let smtpTest = $state<'idle' | 'busy' | 'ok' | 'fail'>('idle');
  let imapTestError = $state('');
  let smtpTestError = $state('');
  let testFolders = $state<Folder[] | { providerId: string; name: string; role?: string }[]>([]);
  let folderMapping = $state<Record<string, string>>({});
  let foldersLoaded = $state(false);
  let folderError = $state('');
  let probeSeq = 0;
  let showMapping = $state(false);
  let form = $state({
    name: '',
    email: '',
    displayName: '',
    imapHost: '',
    imapPort: 993,
    imapTls: 'tls',
    imapUser: '',
    imapPassword: '',
    smtpHost: '',
    smtpPort: 465,
    smtpTls: 'tls',
    smtpUser: '',
    smtpPassword: '',
    reuseImapCredentials: false,
    sentPolicy: 'server',
    sentFolderId: ''
  });
  let discoverState = $state<'idle' | 'busy' | 'ok' | 'none' | 'error'>('idle');
  let discoverSource = $state('');
  let discoverError = $state('');
  let discoverSeq = 0;
  let serverTouched = $state({
    imapHost: false,
    imapPort: false,
    imapTls: false,
    imapUser: false,
    smtpHost: false,
    smtpPort: false,
    smtpTls: false,
    smtpUser: false
  });

  const MAPPABLE_ROLES = ['inbox', 'sent', 'drafts', 'trash', 'junk', 'archive'] as const;
  const SYNC_WATCH_TIMEOUT_MS = 120000;
  let stopResources: (() => void) | undefined;
  let syncWatch: {
    mailboxId: string;
    baseline?: { lastAttemptAt?: string; lastSuccessAt?: string; lastError?: string };
    expiresAt: number;
  } | null = null;
  const tlsOptions = $derived([
    { value: 'tls', label: t('settings.connections.tlsImplicit') },
    { value: 'starttls', label: t('settings.connections.tlsStarttls') }
  ]);
  const sentPolicyOptions = $derived([
    { value: 'server', label: t('option.server') },
    { value: 'append', label: t('option.append') }
  ]);
  const providerMeta = $derived([
    { id: 'gmail' as const, name: providerName('gmail'), configured: Boolean(providers?.gmail?.configured), info: providers?.gmail as ConnectionProvider | undefined },
    { id: 'graph' as const, name: providerName('graph'), configured: Boolean(providers?.graph?.configured), info: providers?.graph as ConnectionProvider | undefined }
  ]);
  const isBlockedOpen = $derived(blockedOpen);
  const folderCandidates = $derived(testFolders.map((f) => ({ id: f.providerId || '', name: f.name || f.providerId || '', role: f.role || '' })).filter((f) => f.id));
  const testBusy = $derived(imapTest === 'busy' || smtpTest === 'busy');
  const credentialsComplete = $derived(Object.keys({ ...validateSide('imap'), ...validateSide('smtp') }).length === 0);

  function clearCopyResetTimer() {
    if (copyResetTimer !== undefined) {
      clearTimeout(copyResetTimer);
      copyResetTimer = undefined;
    }
  }

  onDestroy(clearCopyResetTimer);

  onMount(() => {
    const q = router.route.query;
    const oauth = q.get('oauth');
    const provider = q.get('provider') || q.get('connected') || '';
    const oauthSuccess = oauth === 'success' || Boolean(q.get('connected'));
    const oauthMailbox = q.get('mailbox') || '';
    const oauthReconnected = q.get('reconnected') === '1';
    if (oauthSuccess) {
      app.toast({ title: t('settings.connections.oauthConnected', { provider: providerName(provider) || provider }), variant: 'success' });
    } else if (oauth === 'error' || q.get('error')) {
      app.toast({
        title: t('settings.connections.oauthErrorTitle'),
        description: oauthErrorDescription(q),
        variant: 'destructive',
        duration: 0
      });
    }
    if (oauth || q.get('connected') || q.get('error')) router.replaceQuery({}, '/settings/mailboxes');
    void (async () => {
      await loadAll();
      if (!oauthSuccess) return;
      const target = oauthMailbox ? mailboxes.find((m) => m.id === oauthMailbox) : undefined;
      if (oauthSuccess && oauthMailbox && !oauthReconnected) {
        historyTarget = { id: oauthMailbox, name: target?.name || target?.email || providerName(provider) || '' };
        historyOpen = true;
      }
      if (oauthMailbox) {
        // A freshly connected mailbox waits for its silent baseline; a
        // reconnected mailbox already has a previous lastSuccessAt, so watch
        // for the immediate trigger to record a new attempt instead.
        const watchAttempt = Boolean(target && !target.initialSync && target.lastSuccessAt);
        const baseline = watchAttempt && target
          ? { lastAttemptAt: target.lastAttemptAt, lastSuccessAt: target.lastSuccessAt, lastError: target.lastError }
          : undefined;
        watchMailboxSync(oauthMailbox, baseline);
      }
    })();
    stopResources = resources.subscribe((event) => {
      if (document.hidden) return;
      if (event.kind === 'resume' || event.kind === 'mail' || event.kind === 'mailboxes' || event.kind === 'purge') {
        void resources.getMailboxes().catch(() => {
          // Keep the last list; the next invalidation or manual reload retries.
        });
      }
    });
  });

  onDestroy(() => {
    stopResources?.();
    clearSyncWatch();
  });

  $effect(() => {
    completeSyncWatch(summaryById);
  });

  function mergeLiveStatus(m: MailboxView, live?: StatusMailbox): MailboxView {
    if (!live) return m;
    return {
      ...m,
      state: live.state as MailboxView['state'],
      lastSuccessAt: live.lastSuccessAt,
      lastAttemptAt: live.lastAttemptAt,
      nextRunAt: live.nextRunAt,
      lastError: live.lastError,
      possibleGap: Boolean(live.possibleGap),
      gapNote: live.gapNote,
      initialSync: live.initialSync,
      running: live.running,
      progress: live.progress
    };
  }

  function oauthErrorDescription(q: URLSearchParams): string {
    const reason = q.get('reason') || q.get('error') || '';
    const key = `settings.connections.oauthErrorReason.${reason}`;
    let text = reason && hasKey(key) ? t(key) : t('settings.connections.oauthErrorReason.unknown', { reason });
    const providerError = q.get('providerError') || '';
    const providerDetail = q.get('providerDetail') || '';
    const detail = providerError && providerDetail ? `${providerError}: ${providerDetail}` : (providerError || providerDetail);
    if (detail) text += ` ${t('settings.connections.oauthErrorDetail', { detail })}`;
    return text;
  }

  async function loadAll() {
    loading = true;
    loadError = '';
    try {
      const epoch = resources.epoch;
      const version = resources.mailboxRevision;
      const res = await api.connections.get();
      if (epoch !== resources.epoch) return;
      providers = res.providers;
      // The connections payload already embeds mailboxes; reuse it instead of
      // issuing a second list request, and seed the shared resources cache so
      // the settings shell sees mailboxes even on a direct /connections link.
      if (version === resources.mailboxRevision && Array.isArray(res.mailboxes)) resources.setMailboxes(res.mailboxes);
      else await resources.getMailboxes();
      for (const id of ['gmail', 'graph'] as const) {
        providerEdits[id].clientId = res.providers?.[id]?.clientId || '';
        providerEdits[id].secret = '';
        providerEdits[id].error = '';
      }
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
    }
  }

  function refreshLiveStatus() {
    void statusStore.refreshSummary().catch(() => {
      // The summary keeps its last snapshot and retries on the next poll.
    });
  }

  async function refreshMailboxes() {
    try {
      await resources.getMailboxes();
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    }
    await onChanged?.();
  }

  function clearSyncWatch() {
    syncWatch = null;
  }

  function watchMailboxSync(
    mailboxId: string,
    baseline?: { lastAttemptAt?: string; lastSuccessAt?: string; lastError?: string }
  ) {
    syncWatch = { mailboxId, baseline, expiresAt: Date.now() + SYNC_WATCH_TIMEOUT_MS };
    completeSyncWatch(summaryById);
  }

  function completeSyncWatch(byId: Map<string, StatusMailbox>) {
    const watch = syncWatch;
    if (!watch) return;
    const live = byId.get(watch.mailboxId);
    if (!live) {
      if (Date.now() > watch.expiresAt) clearSyncWatch();
      return;
    }
    if (live.running || live.progress) {
      if (live.progress) watch.expiresAt = Date.now() + SYNC_WATCH_TIMEOUT_MS;
      else if (Date.now() > watch.expiresAt) clearSyncWatch();
      return;
    }
    let done: boolean;
    if (watch.baseline) {
      done = live.lastAttemptAt !== watch.baseline.lastAttemptAt ||
        live.lastSuccessAt !== watch.baseline.lastSuccessAt ||
        live.lastError !== watch.baseline.lastError;
    } else {
      done = !live.initialSync && (Boolean(live.lastSuccessAt) || Boolean(live.lastError));
    }
    if (!done) {
      if (Date.now() > watch.expiresAt) clearSyncWatch();
      return;
    }
    clearSyncWatch();
    queueMicrotask(() => {
      void onChanged?.();
    });
  }

  async function copyCallback(provider: 'gmail' | 'graph') {
    const value = providers?.[provider]?.callbackUrl || '';
    if (!value) return;
    const ok = await copyText(value);
    if (ok) {
      copiedCallback = provider;
      clearCopyResetTimer();
      copyResetTimer = setTimeout(() => {
        copiedCallback = '';
        copyResetTimer = undefined;
      }, 1600);
      app.toast({ title: t('common.copied'), variant: 'success', duration: 1600 });
    }
  }

  async function saveProvider(provider: 'gmail' | 'graph') {
    const ed = providerEdits[provider];
    if (ed.saving) return;
    ed.error = '';
    if (!ed.clientId.trim()) {
      ed.error = t('settings.connections.providerNotConfigured');
      return;
    }
    ed.saving = true;
    try {
      await api.connections.putProvider(provider, {
        clientId: ed.clientId.trim(),
        clientSecret: ed.secret.trim() || undefined
      });
      ed.secret = '';
      app.toast({ title: t('settings.connections.providerSaved'), variant: 'success' });
      await loadAll();
    } catch (err) {
      app.toast({
        title: err instanceof ApiError && err.status === 422 ? localizeApiErrorWithCode(err) : localizeError(err),
        variant: 'destructive'
      });
    } finally {
      ed.saving = false;
    }
  }

  function askClearProvider(provider: 'gmail' | 'graph') {
    clearingProvider = provider;
    clearProviderOpen = true;
  }

  function openProviderEdit(provider: 'gmail' | 'graph') {
    expandedProvider = provider;
    providerDialogOpen = true;
  }

  function closeProviderEdit() {
    providerDialogOpen = false;
    expandedProvider = '';
  }

  async function clearProvider() {
    if (!clearingProvider) return;
    const provider = clearingProvider;
    try {
      await api.connections.deleteProvider(provider);
      clearProviderOpen = false;
      clearingProvider = '';
      app.toast({ title: t('settings.connections.providerCleared'), variant: 'success' });
      await loadAll();
    } catch (err) {
      clearProviderOpen = false;
      app.toast({ title: localizeError(err), variant: 'destructive' });
    }
  }

  async function authorize(provider: 'gmail' | 'graph', mailboxId?: string) {
    if (!providers?.[provider]?.configured && !mailboxId) {
      app.toast({ title: t('settings.connections.oauthNotConfiguredHint'), variant: 'warning' });
      return;
    }
    try {
      const res = await api.connections.authorize(provider, mailboxId);
      if (res.authorizeUrl) window.location.assign(res.authorizeUrl);
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    }
  }

  async function mailboxAction(m: MailboxView, action: 'pause' | 'resume' | 'reconnect' | 'refresh') {
    if (actionBusy[m.id]) return;
    const baseline = { lastAttemptAt: m.lastAttemptAt, lastSuccessAt: m.lastSuccessAt, lastError: m.lastError };
    actionBusy = { ...actionBusy, [m.id]: action };
    try {
      if (action === 'pause') {
        await api.mailboxes.pause(m.id);
        app.toast({ title: t('settings.connections.pause'), variant: 'success', duration: 1800 });
      } else if (action === 'resume') {
        await api.mailboxes.resume(m.id);
        announceSyncStarted();
        app.toast({ title: t('settings.connections.resume'), variant: 'success', duration: 1800 });
      } else if (action === 'refresh') {
        await api.mailboxes.refresh(m.id);
        announceSyncStarted();
      } else {
        const res = await api.mailboxes.reconnect(m.id);
        if (res?.authorizeUrl) {
          window.location.assign(res.authorizeUrl);
          return;
        }
        announceSyncStarted();
        app.toast({ title: t('settings.connections.reconnect'), variant: 'success', duration: 1800 });
      }
      refreshLiveStatus();
      await refreshMailboxes();
      if (action !== 'pause') watchMailboxSync(m.id, baseline);
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      const next = { ...actionBusy };
      delete next[m.id];
      actionBusy = next;
    }
  }

  async function reconnectMailbox(m: MailboxView) {
    if (m.provider === 'gmail' || m.provider === 'graph') {
      await authorize(m.provider, m.id);
      return;
    }
    await mailboxAction(m, 'reconnect');
  }

  function askClearCache(m: MailboxView) {
    clearCacheTarget = m;
    clearCacheOpen = true;
  }

  async function clearMailboxCache() {
    const m = clearCacheTarget;
    if (!m) return;
    const baseline = { lastAttemptAt: m.lastAttemptAt, lastSuccessAt: m.lastSuccessAt, lastError: m.lastError };
    actionBusy = { ...actionBusy, [m.id]: 'clear-cache' };
    try {
      await api.mailboxes.clearCache(m.id);
      announceSyncStarted();
      clearCacheOpen = false;
      clearCacheTarget = null;
      app.toast({ title: t('settings.connections.clearCacheDone'), variant: 'success' });
      refreshLiveStatus();
      await refreshMailboxes();
      watchMailboxSync(m.id, baseline);
    } catch (err) {
      clearCacheOpen = false;
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      const next = { ...actionBusy };
      delete next[m.id];
      actionBusy = next;
    }
  }

  function askRemove(m: MailboxView) {
    removingTarget = m;
    removeOpen = true;
    blockedError = '';
  }

  async function removeMailbox() {
    const m = removingTarget;
    if (!m || removeBusy) return;
    removeBusy = true;
    blockedError = '';
    try {
      await api.mailboxes.remove(m.id);
      removeOpen = false;
      blockedOpen = false;
      blockedTarget = null;
      removingTarget = null;
      app.toast({ title: t('settings.connections.removed'), variant: 'success' });
      clearSyncWatch();
      refreshLiveStatus();
      await refreshMailboxes();
    } catch (err) {
      removeOpen = false;
      if (err instanceof ApiError && err.status === 409) {
        const body = (err.body || {}) as { unresolvedAttempts?: number; draftCount?: number; detail?: string };
        blockedInfo = {
          unresolvedAttempts: Number(body.unresolvedAttempts || 0),
          draftCount: Number(body.draftCount || 0),
          detail: body.detail || err.detail || ''
        };
        blockedTarget = m;
        blockedOpen = true;
      } else {
        app.toast({ title: t('settings.connections.removeFailed', { reason: localizeError(err) }), variant: 'destructive' });
      }
    } finally {
      removeBusy = false;
    }
  }

  async function discardDrafts() {
    const m = blockedTarget;
    if (!m || blockedBusy) return;
    blockedBusy = true;
    blockedError = '';
    try {
      const res = await api.drafts.list(m.id, true);
      const drafts = res.drafts || [];
      let next = 0;
      const worker = async () => {
        while (next < drafts.length) {
          const d = drafts[next++];
          try { await api.drafts.remove(d.id); } catch { /* keep resolving others */ }
        }
      };
      await Promise.all(Array.from({ length: Math.min(4, drafts.length) }, () => worker()));
      await removeMailboxForce(false);
    } catch (err) {
      blockedError = localizeError(err);
      blockedBusy = false;
    }
  }

  async function removeMailboxForce(force: boolean) {
    const m = blockedTarget;
    if (!m) return;
    if (force) blockedBusy = true;
    blockedError = '';
    try {
      await api.mailboxes.remove(m.id, force ? { force: true, discard: true } : undefined);
      blockedOpen = false;
      blockedTarget = null;
      blockedInfo = { unresolvedAttempts: 0, draftCount: 0, detail: '' };
      app.toast({ title: t('settings.connections.removed'), variant: 'success' });
      clearSyncWatch();
      refreshLiveStatus();
      await refreshMailboxes();
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        const body = (err.body || {}) as { unresolvedAttempts?: number; draftCount?: number; detail?: string };
        blockedInfo = {
          unresolvedAttempts: Number(body.unresolvedAttempts || 0),
          draftCount: Number(body.draftCount || 0),
          detail: body.detail || err.detail || ''
        };
        blockedError = t('settings.connections.removeBlockedBody');
      } else {
        blockedError = err instanceof ApiError && err.status === 422 ? localizeApiErrorWithCode(err) : localizeError(err);
      }
    } finally {
      blockedBusy = false;
    }
  }

  async function removeMailboxDiscardAll() {
    await removeMailboxForce(true);
  }

  // -------- IMAP/SMTP form --------
  function resetAddForm() {
    discoverSeq += 1;
    probeSeq += 1;
    discoverState = 'idle';
    discoverSource = '';
    discoverError = '';
    serverTouched = {
      imapHost: false,
      imapPort: false,
      imapTls: false,
      imapUser: false,
      smtpHost: false,
      smtpPort: false,
      smtpTls: false,
      smtpUser: false
    };
    form = {
      name: '', email: '', displayName: '',
      imapHost: '', imapPort: 993, imapTls: 'tls', imapUser: '', imapPassword: '',
      smtpHost: '', smtpPort: 465, smtpTls: 'tls', smtpUser: '', smtpPassword: '',
      reuseImapCredentials: false, sentPolicy: 'server', sentFolderId: ''
    };
    testFolders = [];
    folderMapping = {};
    foldersLoaded = false;
    folderError = '';
    imapTest = 'idle';
    smtpTest = 'idle';
    imapTestError = '';
    smtpTestError = '';
    createError = '';
    createFieldErrors = {};
    showMapping = false;
  }

  function openAdd() {
    resetAddForm();
    addOpen = true;
  }

  function validEmail(v: string): boolean {
    return /^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(v.trim());
  }

  function discoverSourceLabel(): string {
    switch (discoverSource) {
      case 'provider': return t('settings.connections.discover.source.provider');
      case 'mx': return t('settings.connections.discover.source.mx');
      case 'srv': return t('settings.connections.discover.source.srv');
      case 'autoconfig': return t('settings.connections.discover.source.autoconfig');
      case 'guess': return t('settings.connections.discover.source.guess');
      default: return t('settings.connections.discover.ok');
    }
  }

  async function runDiscover() {
    const email = form.email.trim();
    if (!validEmail(email) || discoverState === 'busy') return;
    const emailKey = email.toLowerCase();
    const seq = ++discoverSeq;
    discoverState = 'busy';
    discoverSource = '';
    discoverError = '';
    try {
      const res = await api.mailboxes.discover(email);
      if (seq !== discoverSeq || form.email.trim().toLowerCase() !== emailKey) return;
      let filled = false;
      if (res.imap?.host) {
        if (!serverTouched.imapHost) form.imapHost = res.imap.host;
        if (!serverTouched.imapPort) form.imapPort = res.imap.port;
        if (!serverTouched.imapTls) form.imapTls = res.imap.tlsMode;
        if (!serverTouched.imapUser) form.imapUser = res.imap.username || email;
        filled = true;
      }
      if (res.smtp?.host) {
        if (!serverTouched.smtpHost) form.smtpHost = res.smtp.host;
        if (!serverTouched.smtpPort) form.smtpPort = res.smtp.port;
        if (!serverTouched.smtpTls) form.smtpTls = res.smtp.tlsMode;
        if (!serverTouched.smtpUser) form.smtpUser = res.smtp.username || email;
        filled = true;
      }
      discoverSource = res.source || '';
      discoverState = filled ? 'ok' : 'none';
      if (filled) {
        app.toast({
          title: t('settings.connections.discover.ok'),
          description: res.source ? discoverSourceLabel() : undefined,
          variant: 'success'
        });
      } else {
        app.toast({ title: t('settings.connections.discover.none'), variant: 'warning' });
      }
    } catch (err) {
      if (seq !== discoverSeq || form.email.trim().toLowerCase() !== emailKey) return;
      const reason = localizeError(err);
      discoverState = 'error';
      discoverError = reason;
      app.toast({
        title: t('settings.connections.discover.failedToast', { reason }),
        variant: 'destructive'
      });
    }
  }

  function buildMailboxPayload() {
    const reuse = form.reuseImapCredentials;
    return {
      name: form.name.trim(),
      email: form.email.trim(),
      displayName: form.displayName.trim(),
      imap: {
        host: form.imapHost.trim(),
        port: Number(form.imapPort),
        tlsMode: form.imapTls,
        username: form.imapUser.trim(),
        password: form.imapPassword || undefined
      },
      smtp: {
        host: form.smtpHost.trim(),
        port: Number(form.smtpPort),
        tlsMode: form.smtpTls,
        username: reuse ? (form.imapUser.trim() || form.smtpUser.trim()) : form.smtpUser.trim(),
        reuseImapCredentials: reuse,
        password: reuse ? undefined : (form.smtpPassword || undefined)
      },
      sentPolicy: form.sentPolicy,
      sentFolderId: form.sentPolicy === 'append' ? form.sentFolderId || undefined : undefined
    };
  }

  function validateSide(side: 'imap' | 'smtp'): Record<string, string> {
    const errs: Record<string, string> = {};
    if (side === 'imap') {
      if (!form.imapHost.trim()) errs.imapHost = t('common.required');
      const port = Number(form.imapPort);
      if (!Number.isInteger(port) || port < 1 || port > 65535) errs.imapPort = t('common.invalidValue');
      if (!form.imapUser.trim()) errs.imapUser = t('common.required');
      if (!form.imapPassword) errs.imapPassword = t('settings.connections.passwordRequired');
    } else {
      if (!form.smtpHost.trim()) errs.smtpHost = t('common.required');
      const port = Number(form.smtpPort);
      if (!Number.isInteger(port) || port < 1 || port > 65535) errs.smtpPort = t('common.invalidValue');
      if (!form.reuseImapCredentials && !form.smtpUser.trim()) errs.smtpUser = t('common.required');
      if (!form.reuseImapCredentials && !form.smtpPassword) errs.smtpPassword = t('settings.connections.passwordRequired');
    }
    return errs;
  }

  async function runProbe(showValidation: boolean) {
    if (testBusy || creating) return;
    const errs = { ...validateSide('imap'), ...validateSide('smtp') };
    if (showValidation) createFieldErrors = errs;
    if (Object.keys(errs).length) return;
    imapTest = 'busy';
    smtpTest = 'busy';
    imapTestError = '';
    smtpTestError = '';
    folderError = '';
    const seq = ++probeSeq;
    try {
      const res = await api.mailboxes.test(buildMailboxPayload());
      if (seq !== probeSeq) return;
      const imapOK = Boolean(res.imap?.ok);
      imapTest = imapOK ? 'ok' : 'fail';
      smtpTest = res.smtp?.ok ? 'ok' : 'fail';
      imapTestError = res.imap?.error || '';
      smtpTestError = res.smtp?.error || '';
      foldersLoaded = true;
      const list = res.folders || res.imap?.folders || [];
      if (list.length) {
        testFolders = list;
        showMapping = true;
        if (Object.keys(folderMapping).length === 0) {
          const mapped: Record<string, string> = {};
          for (const f of list) {
            if (f.role && MAPPABLE_ROLES.includes(f.role as (typeof MAPPABLE_ROLES)[number]) && !mapped[f.role]) mapped[f.role] = f.providerId || '';
          }
          folderMapping = mapped;
        }
        const ids = new Set(list.map((f) => f.providerId || '').filter(Boolean));
        if (form.sentFolderId && !ids.has(form.sentFolderId)) form.sentFolderId = '';
        if (!form.sentFolderId) {
          const sent = list.find((f) => f.role === 'sent' && f.providerId);
          if (sent?.providerId) form.sentFolderId = sent.providerId;
        }
      } else {
        testFolders = [];
        form.sentFolderId = '';
        if (!imapOK) folderError = imapTestError || t('common.error');
      }
    } catch (err) {
      if (seq !== probeSeq) return;
      const msg = err instanceof ApiError && err.status === 422 ? localizeApiErrorWithCode(err) : localizeError(err);
      imapTest = 'fail';
      smtpTest = 'fail';
      imapTestError = msg;
      smtpTestError = msg;
      testFolders = [];
      form.sentFolderId = '';
      folderError = msg;
    }
  }

  async function testConnection() {
    await runProbe(true);
  }

  async function loadFolders() {
    await runProbe(true);
  }

  function onSentPolicyChange(v: string) {
    form.sentPolicy = v;
    if (v === 'append' && folderCandidates.length === 0 && credentialsComplete) {
      void runProbe(false);
    }
  }

  async function createMailbox() {
    if (creating) return;
    createError = '';
    const errs: Record<string, string> = {};
    if (!form.name.trim()) errs.name = t('settings.connections.mailboxName');
    if (!form.email.trim() || !validEmail(form.email)) errs.email = t('settings.connections.mailboxEmail');
    Object.assign(errs, validateSide('imap'), validateSide('smtp'));
    createFieldErrors = errs;
    if (Object.keys(errs).length) {
      createError = t('settings.connections.testBothRequired');
      return;
    }
    creating = true;
    try {
      const payload = buildMailboxPayload() as unknown as Parameters<typeof api.mailboxes.create>[0];
      if (Object.keys(folderMapping).length) {
        (payload as unknown as Record<string, unknown>).folderMapping = Object.fromEntries(Object.entries(folderMapping).filter(([, v]) => Boolean(v)));
      }
      const created = await api.mailboxes.create(payload);
      addOpen = false;
      announceSyncStarted();
      refreshLiveStatus();
      app.toast({ title: t('settings.connections.mailboxCreated'), variant: 'success' });
      historyTarget = { id: created.id, name: created.name || created.email || '' };
      historyOpen = true;
      await refreshMailboxes();
      await loadAll();
      if (created?.id) watchMailboxSync(created.id);
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        createFieldErrors = err.fieldErrors();
        createError = createFieldErrors.imap || createFieldErrors.smtp || localizeApiErrorWithCode(err);
      } else {
        createError = t('settings.connections.mailboxCreateFailed', { reason: localizeError(err) });
      }
    } finally {
      creating = false;
    }
  }

  function fmt(iso?: string): string {
    if (!iso) return t('settings.maintenance.never');
    try { return fmtDate(iso, 'yyyy-MM-dd HH:mm', ''); } catch { return iso; }
  }

  const hasProviders = $derived(Boolean(providers));
  const connectionsLoading = $derived(loading && !providers && mailboxes.length === 0);
</script>

<div class="flex flex-col gap-4">
  {#if loadError}
    <Banner variant="destructive" role="alert">
      {#snippet children()}<span>{loadError}</span>{/snippet}
      {#snippet actions()}<Button variant="outline" size="sm" onclick={loadAll}>{t('common.retry')}</Button>{/snippet}
    </Banner>
  {:else if connectionsLoading}
    <div class="flex flex-col gap-3"><Skeleton className="h-36 w-full" /><Skeleton className="h-36 w-full" /><Skeleton className="h-28 w-full" /></div>
  {/if}

  {#if !loadError && !connectionsLoading}
    <!-- Mailboxes -->
    <SettingsCard id="mailboxes-connected" title={t('settings.connections.mailboxesTitle')} bodyClass="p-0">
      {#snippet icon()}<Mail class="size-4" aria-hidden="true" />{/snippet}
      {#snippet actions()}
        <IconButton label={t('common.refresh')} size="sm" disabled={loading} onclick={loadAll}>
          <RefreshCw class={loading ? 'size-3.5 animate-spin' : 'size-3.5'} aria-hidden="true" />
        </IconButton>
        <Button variant="primary" size="sm" onclick={openAdd}><Plus class="size-3.5" aria-hidden="true" /> {t('settings.connections.addImap')}</Button>
      {/snippet}
      {#if mailboxes.length === 0}
        <div class="flex flex-col items-center gap-2 px-5 py-8 text-center">
          <Mail class="size-6 text-muted-foreground" aria-hidden="true" />
          <p class="text-sm font-medium">{t('settings.connections.noMailboxes')}</p>
          <Button variant="outline" size="sm" onclick={openAdd}><Plus class="size-3.5" aria-hidden="true" /> {t('settings.connections.addImap')}</Button>
        </div>
      {:else}
        <ul class="divide-y divide-border">
          {#each mailboxes as m (m.id)}
            {@const busy = actionBusy[m.id] || ''}
            <li class="px-5 py-3">
              <div class="flex flex-wrap items-start gap-2">
                <div class="min-w-0 flex-1">
                  <div class="flex flex-wrap items-center gap-1.5">
                    <h3 class="truncate text-sm font-semibold">{m.name}</h3>
                    <Badge variant="outline">{providerName(m.provider)}</Badge>
                    <Badge variant={m.state === 'active' ? 'success' : m.state === 'error' ? 'destructive' : 'warning'}>{mailboxStateLabel(m.state)}</Badge>
                    {#if m.progress}
                      <Badge variant="outline">{t('settings.connections.syncing')}</Badge>
                    {:else if m.initialSync || !m.lastSuccessAt}
                      <Badge variant="outline">{t('settings.connections.initialSyncStarting')}</Badge>
                    {/if}
                    {#if m.possibleGap}<Badge variant="warning">{t('settings.connections.gap')}</Badge>{/if}
                    {#if !m.hasCredential}<Badge variant="destructive">{t('settings.connections.passwordRequired')}</Badge>{/if}
                  </div>
                  <p class="mt-0.5 break-all text-xs text-muted-foreground">{m.email} · {m.displayName || m.name}</p>
                  <dl class="mt-1.5 grid grid-cols-1 gap-x-3 gap-y-0.5 text-xs text-muted-foreground sm:grid-cols-2">
                    <div class="flex gap-1"><dt>{t('settings.connections.lastSuccess', { time: fmt(m.lastSuccessAt) })}</dt></div>
                    <div class="flex gap-1"><dt>{t('settings.connections.nextCheck', { time: fmt(m.nextRunAt) })}</dt></div>
                  </dl>
                  {#if m.progress}
                    <div class="mt-2"><SyncProgress mailbox={m} /></div>
                  {/if}
                  {#if m.lastError}<p class="mt-1 flex items-start gap-1 text-xs text-destructive"><CircleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" /><span>{errorCategory(m.lastError)} · <span class="break-all">{m.lastError}</span></span></p>{/if}
                  {#if m.possibleGap}<p class="mt-1 flex items-start gap-1 text-xs text-warning-fg"><TriangleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" /><span>{m.gapNote || t('settings.connections.gap')}</span></p>{/if}
                </div>
                <div class="flex flex-wrap items-center gap-1">
                  {#if m.state === 'paused'}
                    <IconButton label={t('settings.connections.resume')} size="sm" disabled={Boolean(busy)} onclick={() => mailboxAction(m, 'resume')}>
                      {#if busy === 'resume'}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<Play class="size-3.5" aria-hidden="true" />{/if}
                    </IconButton>
                  {:else}
                    <IconButton label={t('settings.connections.pause')} size="sm" disabled={Boolean(busy)} onclick={() => mailboxAction(m, 'pause')}>
                      {#if busy === 'pause'}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<Pause class="size-3.5" aria-hidden="true" />{/if}
                    </IconButton>
                  {/if}
                  <IconButton label={t('settings.connections.reconnect')} size="sm" disabled={Boolean(busy)} onclick={() => reconnectMailbox(m)}>
                    {#if busy === 'reconnect'}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<RotateCw class="size-3.5" aria-hidden="true" />{/if}
                  </IconButton>
                  <IconButton label={m.progress ? t('sidebar.refreshing') : t('sidebar.refresh')} size="sm" disabled={Boolean(busy) || Boolean(m.progress) || Boolean(m.running)} onclick={() => mailboxAction(m, 'refresh')}>
                    {#if busy === 'refresh' || m.progress}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<RefreshCw class="size-3.5" aria-hidden="true" />{/if}
                  </IconButton>
                  <IconButton label={t('settings.connections.clearCache')} size="sm" disabled={Boolean(busy) || Boolean(m.progress) || Boolean(m.running)} onclick={() => askClearCache(m)}>
                    {#if busy === 'clear-cache'}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<Eraser class="size-3.5" aria-hidden="true" />{/if}
                  </IconButton>
                  <IconButton label={t('settings.connections.remove')} size="sm" disabled={Boolean(busy)} onclick={() => askRemove(m)}>
                    <Trash2 class="size-3.5" aria-hidden="true" />
                  </IconButton>
                </div>
              </div>
            </li>
          {/each}
        </ul>
      {/if}
    </SettingsCard>
  {/if}

  {@render children?.()}

  {#if !loadError && !connectionsLoading}
    <!-- OAuth providers -->
    <SettingsCard id="mailboxes-oauth" title={t('settings.connections.oauthTitle')} bodyClass="p-0">
      {#snippet icon()}<KeyRound class="size-4" aria-hidden="true" />{/snippet}
      <ul class="divide-y divide-border">
        {#each providerMeta as p (p.id)}
          <li class="flex flex-wrap items-center justify-between gap-2 px-5 py-3">
            <div class="flex flex-wrap items-center gap-2">
              <h3 class="text-sm font-semibold">{p.name}</h3>
              {#if p.configured}<Badge variant="success">{t('settings.connections.connected')}</Badge>{:else}<Badge variant="outline">{t('settings.connections.providerNotConfigured')}</Badge>{/if}
            </div>
            <div class="flex flex-wrap items-center gap-1.5">
              <Button variant="outline" size="sm" disabled={!p.configured} onclick={() => authorize(p.id)}><Link2 class="size-3.5" aria-hidden="true" /> {p.id === 'gmail' ? t('settings.connections.connectGmail') : t('settings.connections.connectGraph')}</Button>
              <Button variant="ghost" size="sm" onclick={() => openProviderEdit(p.id)}><Pencil class="size-3.5" aria-hidden="true" /> {t('common.edit')}</Button>
            </div>
          </li>
        {/each}
      </ul>
    </SettingsCard>

  {/if}
</div>

<!-- OAuth provider config dialog -->
<Dialog bind:open={providerDialogOpen} title={expandedProvider ? providerName(expandedProvider) : ''} size="lg" closeOnOutsideClick={false} onOpenChange={(open) => { if (!open) closeProviderEdit(); }}>
  {#if expandedProvider}
    {@const provider = expandedProvider}
    {@const p = providerMeta.find((x) => x.id === provider)}
    {@const ed = providerEdits[provider]}
    {#if p}
      <form id="provider-config-form" class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void saveProvider(provider); }}>
        <div class="min-w-0">
          <span class="label-text">{t('settings.connections.callbackUrl')}</span>
          <div class="mt-1 flex items-center gap-1.5">
            <code class="min-w-0 flex-1 break-all rounded-md border border-border bg-muted/25 px-2 py-1.5 font-mono text-xs">{p.info?.callbackUrl || '—'}</code>
            <IconButton label={t('settings.connections.copyCallback')} size="sm" disabled={!p.info?.callbackUrl} onclick={() => copyCallback(p.id)}>
              {#if copiedCallback === p.id}<Check class="size-3.5 text-success-fg" aria-hidden="true" />{:else}<Copy class="size-3.5" aria-hidden="true" />{/if}
            </IconButton>
          </div>
        </div>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.connections.clientId')}</span>
          <Input value={ed.clientId} autocomplete="off" aria-label={t('settings.connections.clientId')} oninput={(e) => { ed.clientId = e.currentTarget.value; }} />
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.connections.clientSecret')}</span>
          <Input type="password" autocomplete="new-password" value={ed.secret} placeholder={p.info?.hasSecret ? t('settings.connections.secretKeep') : undefined} aria-label={t('settings.connections.clientSecret')} oninput={(e) => { ed.secret = e.currentTarget.value; }} />
        </label>
        {#if ed.error}<p class="field-error" role="alert">{ed.error}</p>{/if}
      </form>
    {/if}
  {/if}
  {#snippet footer()}
    {#if expandedProvider && providers?.[expandedProvider]?.configured}
      <Button variant="ghost" size="sm" className="mr-auto" onclick={() => { askClearProvider(expandedProvider as 'gmail' | 'graph'); closeProviderEdit(); }}>{t('settings.connections.clearProvider')}</Button>
    {/if}
    <Button variant="ghost" type="button" onclick={closeProviderEdit}>{t('common.cancel')}</Button>
    <Button variant="primary" type="submit" form="provider-config-form" loading={expandedProvider ? providerEdits[expandedProvider].saving : false}>{t('settings.connections.saveProvider')}</Button>
  {/snippet}
</Dialog>

<!-- Clear provider confirm -->
<AlertDialog
  bind:open={clearProviderOpen}
  title={t('settings.connections.clearProviderConfirmTitle')}
  description={t('settings.connections.clearProviderConfirmBody')}
  confirmLabel={t('settings.connections.clearProvider')}
  destructive
  onConfirm={clearProvider}
  onCancel={() => { clearingProvider = ''; }}
/>

<!-- Clear mailbox cache confirm -->
<AlertDialog
  bind:open={clearCacheOpen}
  title={t('settings.connections.clearCache')}
  description={t('settings.connections.clearCacheConfirmBody', { name: clearCacheTarget?.name || '' })}
  confirmLabel={t('settings.connections.clearCache')}
  destructive
  onConfirm={clearMailboxCache}
  onCancel={() => { clearCacheTarget = null; }}
/>

<!-- Remove mailbox confirm -->
<AlertDialog
  bind:open={removeOpen}
  title={t('settings.connections.removeTitle', { name: removingTarget?.name || '' })}
  description={t('settings.connections.removeConfirmBody', { name: removingTarget?.name || '' })}
  confirmLabel={t('settings.connections.remove')}
  destructive
  pending={removeBusy}
  onConfirm={removeMailbox}
  onCancel={() => { removingTarget = null; }}
/>

<!-- Blocked removal dialog -->
<Dialog bind:open={blockedOpen} title={t('settings.connections.removeBlockedTitle')} description={t('settings.connections.removeBlockedBody')} size="md">
  <div class="flex flex-col gap-3">
    {#if blockedError}
      <Banner variant="destructive" role="alert">
        {#snippet children()}<span>{blockedError}</span>{/snippet}
      </Banner>
    {/if}
    <Banner variant="warning">
      {#snippet icon()}<ShieldAlert class="size-4" />{/snippet}
      {#snippet children()}<span>{t('settings.connections.removeBlockedBody')}</span>{/snippet}
    </Banner>
    <dl class="grid grid-cols-2 gap-2 text-xs">
      <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.connections.draftCountLabel')}</dt><dd class="mt-0.5 text-lg font-semibold tabular-nums">{blockedInfo.draftCount}</dd></div>
      <div class="rounded-md border border-border bg-muted/25 p-2.5"><dt class="text-xs text-muted-foreground">{t('settings.connections.unresolvedAttemptsLabel')}</dt><dd class="mt-0.5 text-lg font-semibold tabular-nums">{blockedInfo.unresolvedAttempts}</dd></div>
    </dl>
    {#if blockedInfo.detail}<p class="break-words text-xs text-muted-foreground">{blockedInfo.detail}</p>{/if}
    {#if blockedInfo.draftCount > 0}
      <p class="flex items-start gap-1.5 text-xs text-muted-foreground"><Info class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" /><span>{t('settings.connections.resolveDrafts')}</span></p>
    {/if}
    {#if blockedInfo.unresolvedAttempts > 0}
      <p class="flex items-start gap-1.5 text-xs text-warning-fg"><TriangleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" /><span>{t('settings.connections.resolveAttempts')}</span></p>
    {/if}
    <div class="flex flex-wrap justify-end gap-2">
      <Button variant="ghost" disabled={blockedBusy} onclick={() => { blockedOpen = false; blockedTarget = null; }}>{t('common.cancel')}</Button>
      {#if blockedInfo.draftCount > 0}
        <Button variant="outline" loading={blockedBusy && blockedInfo.draftCount > 0} disabled={blockedBusy} onclick={discardDrafts}>{t('settings.connections.resolveDrafts')}</Button>
      {/if}
      <Button variant="destructive" loading={blockedBusy} disabled={blockedBusy} onclick={removeMailboxDiscardAll}>
        {blockedBusy ? t('common.working') : t('settings.connections.discardAndRemove')}
      </Button>
    </div>
  </div>
</Dialog>

<!-- IMAP/SMTP add dialog -->
<Dialog bind:open={addOpen} title={t('settings.connections.addImapTitle')} size="xl" closeOnOutsideClick={false}>
  <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void createMailbox(); }}>
    {#if createError}
      <Banner variant="destructive" role="alert">
        {#snippet children()}<span>{createError}</span>{/snippet}
      </Banner>
    {/if}
    <div class="grid gap-3 sm:grid-cols-3">
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.connections.mailboxName')}</span>
        <Input bind:value={form.name} invalid={Boolean(createFieldErrors.name)} aria-label={t('settings.connections.mailboxName')} />
        {#if createFieldErrors.name}<p class="field-error">{createFieldErrors.name}</p>{/if}
      </label>
      <div class="flex flex-col gap-1">
        <div class="flex h-5 items-center gap-1.5">
          <label class="label-text" for="imap-mailbox-email">{t('settings.connections.mailboxEmail')}</label>
          {#if discoverState === 'busy'}
            <span class="inline-flex size-4 items-center justify-center text-muted-foreground" role="status" aria-label={t('settings.connections.discover.busy')}>
              <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
            </span>
          {:else if discoverState === 'ok'}
            <Tooltip text={discoverSourceLabel()} ariaLabel={t('settings.connections.discover.okLabel')} triggerClass="inline-flex size-4 items-center justify-center">
              <CheckCircle2 class="size-3.5 text-success-fg" aria-hidden="true" />
            </Tooltip>
          {:else if discoverState === 'none' || discoverState === 'error'}
            <Tooltip
              text={discoverState === 'error' ? discoverError : t('settings.connections.discover.none')}
              ariaLabel={t('settings.connections.discover.failedLabel')}
              triggerClass="inline-flex size-4 items-center justify-center"
            >
              <CircleAlert class="size-3.5 text-warning-fg" aria-hidden="true" />
            </Tooltip>
          {/if}
        </div>
        <Input
          id="imap-mailbox-email"
          type="email"
          bind:value={form.email}
          invalid={Boolean(createFieldErrors.email)}
          aria-label={t('settings.connections.mailboxEmail')}
        />
        {#if createFieldErrors.email}<p class="field-error">{createFieldErrors.email}</p>{/if}
      </div>
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.connections.displayName')}</span>
        <Input bind:value={form.displayName} aria-label={t('settings.connections.displayName')} />
      </label>
    </div>
    <div class="flex flex-wrap items-center gap-2">
      <Button
        variant="outline"
        size="sm"
        loading={discoverState === 'busy'}
        disabled={!validEmail(form.email) || discoverState === 'busy'}
        onclick={() => void runDiscover()}
      >
        {#if discoverState !== 'busy'}<WandSparkles class="size-3.5" aria-hidden="true" />{/if}
        {t('settings.connections.discover.button')}
      </Button>
      {#if discoverState === 'busy'}
        <span class="flex items-center gap-1 text-xs text-muted-foreground" role="status">
          <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('settings.connections.discover.busy')}
        </span>
      {:else if discoverState === 'ok'}
        <span class="flex items-center gap-1 text-xs text-success-fg" role="status">
          <CheckCircle2 class="size-3.5" aria-hidden="true" /> {discoverSourceLabel()}
        </span>
      {:else if discoverState === 'none'}
        <span class="flex items-center gap-1 text-xs text-warning-fg" role="status">
          <TriangleAlert class="size-3.5" aria-hidden="true" /> {t('settings.connections.discover.none')}
        </span>
      {:else if discoverState === 'error'}
        <span class="flex items-start gap-1 text-xs text-destructive" role="alert">
          <CircleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" /> {discoverError || t('settings.connections.discover.failedLabel')}
        </span>
      {/if}
    </div>

    <!-- Incoming -->
    <fieldset class="rounded-lg border border-border p-3">
      <legend class="flex items-center gap-1.5 px-1 text-xs font-semibold"><Server class="size-3.5" aria-hidden="true" /> {t('settings.connections.incomingTitle')}</legend>
      <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <label class="flex flex-col gap-1 lg:col-span-2">
          <span class="label-text">{t('settings.connections.host')}</span>
          <Input bind:value={form.imapHost} invalid={Boolean(createFieldErrors.imapHost)} placeholder="imap.example.com" className="font-mono" aria-label={t('settings.connections.host')} oninput={() => { serverTouched.imapHost = true; }} />
          {#if createFieldErrors.imapHost}<p class="field-error">{createFieldErrors.imapHost}</p>{/if}
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.connections.port')}</span>
          <NumberInput min={1} max={65535} bind:value={form.imapPort} invalid={Boolean(createFieldErrors.imapPort)} ariaLabel={t('settings.connections.port')} oninput={() => { serverTouched.imapPort = true; }} />
          {#if createFieldErrors.imapPort}<p class="field-error">{createFieldErrors.imapPort}</p>{/if}
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.connections.tlsMode')}</span>
          <Select value={form.imapTls} options={tlsOptions} ariaLabel={t('settings.connections.tlsMode')} onValueChange={(v) => { serverTouched.imapTls = true; form.imapTls = v; }} />
        </label>
        <label class="flex flex-col gap-1 lg:col-span-2">
          <span class="label-text">{t('settings.connections.username')}</span>
          <Input bind:value={form.imapUser} autocomplete="username" invalid={Boolean(createFieldErrors.imapUser)} aria-label={t('settings.connections.username')} oninput={() => { serverTouched.imapUser = true; }} />
          {#if createFieldErrors.imapUser}<p class="field-error">{createFieldErrors.imapUser}</p>{/if}
        </label>
        <label class="flex flex-col gap-1 lg:col-span-2">
          <span class="label-text">{t('settings.connections.password')}</span>
          <Input type="password" autocomplete="new-password" bind:value={form.imapPassword} invalid={Boolean(createFieldErrors.imapPassword)} aria-label={t('settings.connections.password')} />
          {#if createFieldErrors.imapPassword}<p class="field-error">{createFieldErrors.imapPassword}</p>{/if}
        </label>
      </div>
    </fieldset>

    <!-- Outgoing -->
    <fieldset class="rounded-lg border border-border p-3">
      <legend class="flex items-center gap-1.5 px-1 text-xs font-semibold"><Send class="size-3.5" aria-hidden="true" /> {t('settings.connections.outgoingTitle')}</legend>
      <div class="mb-3 flex items-center gap-2 text-xs">
        <Switch id="imap-reuse-credentials" checked={form.reuseImapCredentials} ariaLabel={t('settings.connections.reuseCredentials')} onCheckedChange={(v) => { form.reuseImapCredentials = v; }} />
        <label class="font-medium" for="imap-reuse-credentials">{t('settings.connections.reuseCredentials')}</label>
        <HintTip
          text={t('settings.connections.reuseCredentialsHint')}
          ariaLabel={t('common.helpLabel', { label: t('settings.connections.reuseCredentials') })}
        />
      </div>
      <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <label class="flex flex-col gap-1 lg:col-span-2">
          <span class="label-text">{t('settings.connections.host')}</span>
          <Input bind:value={form.smtpHost} invalid={Boolean(createFieldErrors.smtpHost)} placeholder="smtp.example.com" className="font-mono" aria-label={t('settings.connections.host')} oninput={() => { serverTouched.smtpHost = true; }} />
          {#if createFieldErrors.smtpHost}<p class="field-error">{createFieldErrors.smtpHost}</p>{/if}
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.connections.port')}</span>
          <NumberInput min={1} max={65535} bind:value={form.smtpPort} invalid={Boolean(createFieldErrors.smtpPort)} ariaLabel={t('settings.connections.port')} oninput={() => { serverTouched.smtpPort = true; }} />
          {#if createFieldErrors.smtpPort}<p class="field-error">{createFieldErrors.smtpPort}</p>{/if}
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.connections.tlsMode')}</span>
          <Select value={form.smtpTls} options={tlsOptions} ariaLabel={t('settings.connections.tlsMode')} onValueChange={(v) => { serverTouched.smtpTls = true; form.smtpTls = v; }} />
        </label>
        {#if !form.reuseImapCredentials}
          <label class="flex flex-col gap-1 lg:col-span-2">
            <span class="label-text">{t('settings.connections.smtpUsername')}</span>
            <Input bind:value={form.smtpUser} autocomplete="off" invalid={Boolean(createFieldErrors.smtpUser)} aria-label={t('settings.connections.smtpUsername')} oninput={() => { serverTouched.smtpUser = true; }} />
            {#if createFieldErrors.smtpUser}<p class="field-error">{createFieldErrors.smtpUser}</p>{/if}
          </label>
          <label class="flex flex-col gap-1 lg:col-span-2">
            <span class="label-text">{t('settings.connections.smtpPassword')}</span>
            <Input type="password" autocomplete="new-password" bind:value={form.smtpPassword} invalid={Boolean(createFieldErrors.smtpPassword)} aria-label={t('settings.connections.smtpPassword')} />
            {#if createFieldErrors.smtpPassword}<p class="field-error">{createFieldErrors.smtpPassword}</p>{/if}
          </label>
        {/if}
      </div>
    </fieldset>

    <!-- Sent policy -->
    <div class="grid gap-3 sm:grid-cols-2">
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.connections.sentPolicy')}</span>
        <Select value={form.sentPolicy} options={sentPolicyOptions} ariaLabel={t('settings.connections.sentPolicy')} onValueChange={(v) => { onSentPolicyChange(v); }} />
      </label>
      {#if form.sentPolicy === 'append'}
        <div class="flex flex-col gap-1">
          <span class="label-text">{t('settings.connections.sentFolder')}</span>
          <div class="flex items-center gap-1.5">
            <Select
              className="min-w-0 flex-1"
              value={form.sentFolderId}
              options={[{ value: '', label: t('settings.identity.folderNone') }, ...folderCandidates.map((f) => ({ value: f.id, label: f.name }))]}
              disabled={folderCandidates.length === 0}
              ariaLabel={t('settings.connections.sentFolder')}
              onValueChange={(v) => { form.sentFolderId = v; }}
            />
            <IconButton label={t('settings.connections.folderRefresh')} disabled={testBusy || creating} onclick={() => void loadFolders()}>
              <RefreshCw class="size-3.5 {testBusy ? 'animate-spin' : ''}" aria-hidden="true" />
            </IconButton>
          </div>
          {#if testBusy}
            <p class="text-xs text-muted-foreground" role="status">{t('settings.connections.folderLoading')}</p>
          {:else if folderError}
            <p class="field-error" role="alert">{t('settings.connections.folderLoadFailed', { reason: folderError })}</p>
          {:else if folderCandidates.length === 0}
            <p class="text-xs text-muted-foreground">{foldersLoaded ? t('settings.connections.folderEmptyHint') : t('settings.connections.folderAutoHint')}</p>
          {/if}
        </div>
      {/if}
    </div>

    <!-- Connection test -->
    <div class="rounded-lg border border-border p-3">
      <div class="flex flex-wrap items-center gap-2">
        <Button variant="outline" size="sm" loading={testBusy} disabled={creating} onclick={() => void testConnection()}>
          {#if !testBusy}<PlugZap class="size-3.5" aria-hidden="true" />{/if}
          {testBusy ? t('settings.connections.testingConnection') : t('settings.connections.testConnection')}
        </Button>
        {#if imapTest === 'ok' && smtpTest === 'ok'}
          <span class="flex items-center gap-1 text-xs text-success-fg" role="status">
            <CheckCircle2 class="size-3.5" aria-hidden="true" /> {t('settings.connections.testOk')}
          </span>
        {/if}
      </div>
      {#if imapTest === 'fail' || smtpTest === 'fail'}
        <div class="mt-2 flex flex-col gap-1 text-xs text-destructive" role="alert">
          {#if imapTest === 'fail' && smtpTest === 'fail' && imapTestError && imapTestError === smtpTestError}
            <span class="flex items-start gap-1">
              <CircleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
              <span>{imapTestError}</span>
            </span>
          {:else}
            {#if imapTest === 'fail'}
              <span class="flex items-start gap-1">
                <CircleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
                <span>{t('settings.connections.incomingTitle')}: {imapTestError || t('common.error')}</span>
              </span>
            {/if}
            {#if smtpTest === 'fail'}
              <span class="flex items-start gap-1">
                <CircleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
                <span>{t('settings.connections.outgoingTitle')}: {smtpTestError || t('common.error')}</span>
              </span>
            {/if}
          {/if}
        </div>
      {/if}
    </div>

    <!-- Folder mapping -->
    <div class="rounded-lg border border-border">
      <button type="button" class="flex w-full items-center gap-2 px-3 py-2 text-left text-xs font-medium" aria-expanded={showMapping} onclick={() => { showMapping = !showMapping; }}>
        {#if showMapping}<ChevronDown class="size-3.5" aria-hidden="true" />{:else}<ChevronRight class="size-3.5" aria-hidden="true" />{/if}
        <FolderTree class="size-3.5" aria-hidden="true" /> {t('settings.connections.folderMappingTitle')}
        <HintTip
          text={t('settings.connections.folderMappingHint')}
          ariaLabel={t('common.helpLabel', { label: t('settings.connections.folderMappingTitle') })}
        />
        <span class="ml-auto font-normal text-muted-foreground">{folderCandidates.length ? `${folderCandidates.length}` : ''}</span>
      </button>
      {#if showMapping}
        <div class="border-t border-border p-3">
          {#if folderCandidates.length === 0}
            <p class="text-xs text-muted-foreground">{t('settings.connections.folderMappingHint')}</p>
          {:else}
            <div class="grid gap-2 sm:grid-cols-2">
              {#each MAPPABLE_ROLES as role (role)}
                <label class="grid grid-cols-[6.5rem_1fr] items-center gap-2">
                  <span class="text-xs">{folderRoleLabel(role)}</span>
                  <Select
                    value={folderMapping[role] || ''}
                    options={[{ value: '', label: t('settings.identity.folderNone') }, ...folderCandidates.map((f) => ({ value: f.id, label: f.name }))]}
                    ariaLabel={`${folderRoleLabel(role)} · ${t('settings.connections.folderMappingTitle')}`}
                    onValueChange={(v) => { folderMapping = { ...folderMapping, [role]: v }; }}
                  />
                </label>
              {/each}
            </div>
          {/if}
        </div>
      {/if}
    </div>

    <div class="flex flex-wrap justify-end gap-2 border-t border-border pt-3">
      <Button variant="ghost" type="button" disabled={creating} onclick={() => { addOpen = false; }}>{t('common.cancel')}</Button>
      <Button variant="primary" type="submit" loading={creating}>{creating ? t('settings.connections.creatingMailbox') : t('settings.connections.createMailbox')}</Button>
    </div>
  </form>
</Dialog>

<HistoryDownloadDialog
  bind:open={historyOpen}
  mailboxId={historyTarget?.id || ''}
  mailboxName={historyTarget?.name || ''}
  allowNone
  onDone={async () => {
    await loadAll();
    if (historyTarget?.id) watchMailboxSync(historyTarget.id);
  }}
/>
