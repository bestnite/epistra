import { apiFetchBlob, apiRequest, enc, uploadMultipart, withQuery, type QueryParams } from './client';
import { apiHooks, type ResourceChange } from './runtime';
import type { AuthenticationResponseJSON, RegistrationResponseJSON } from '@simplewebauthn/browser';
import type {
  AIConfig,
  AIConfigInput,
  AIComposePolishInput,
  AIComposeTextResponse,
  AIComposeWriteInput,
  ConnectionsResponse,
  ConvertPreview,
  DatabaseConfigInput,
  Destination,
  DestinationInput,
  Draft,
  DraftCreateResult,
  DraftMoveResult,
  Folder,
  ImportPreview,
  InstanceResponse,
  MailboxCreateInput,
  MailboxDiscovery,
  MailboxTestResult,
  MailboxView,
  MCPToken,
  MFAStatus,
  MessageDetail,
  MessagePage,
  MessageRow,
  MutationEnqueueInput,
  MutationJobsResponse,
  MutationsResponse,
  NotificationJobView,
  WebPushSubscribeInput,
  PasskeyLoginBeginResponse,
  PasskeyRegisterBeginResponse,
  PasskeyRegisterFinishResponse,
  PrivacyExceptionsResponse,
  SearchCondition,
  ProviderSearchRequest,
  ProviderSearchResponse,
  ReceiptResult,
  RecoveryStatus,
  Rule,
  RuleInput,
  RulePreview,
  RulePreviewRequest,
  SendAttempt,
  TelegramChatsResult,
  SendResultResponse,
  SessionInfo,
  SettingsResponse,
  SetupMasterKeyResult,
  SetupStatus,
  SetupValidateInput,
  SetupValidateResult,
  SignatureValue,
  StatusResponse,
  StatusSummary,
  SummarizeInput,
  SummaryStateResponse,
  TotpSetupResponse,
  UnsubscribeAttempt,
  UnsubscribeConfirmResult,
  UnsubscribePrepareResult,
  Upload,
  ValidationCheck
} from './types';

export interface DraftUpdateInput {
  expectedVersion: number;
  mailboxId?: string;
  mode?: string;
  to?: { name?: string; email: string }[];
  cc?: { name?: string; email: string }[];
  bcc?: { name?: string; email: string }[];
  fromName?: string;
  fromEmail?: string;
  subject?: string;
  replyTo?: string;
  priority?: 'normal' | 'high' | 'low' | '';
  requestReceipt?: boolean;
  inReplyTo?: string;
  references?: string;
  bodyHtml?: string;
  bodyText?: string;
  quoteHtml?: string;
  quoteText?: string;
  inlineUploadIds?: string[];
  attachmentIds?: string[];
  signatureAuto?: boolean;
  unsubscribeDraft?: boolean;
}

export interface DraftCreateInput extends Omit<DraftUpdateInput, 'expectedVersion'> {
  mailboxId: string;
}

export interface RemoteGrantFailure {
  origin: string;
  reason: string;
}

export interface RemoteGrantResult {
  message?: MessageDetail['message'];
  viewer?: MessageDetail['viewer'];
  temporaryGrant?: boolean;
  failedOrigins?: RemoteGrantFailure[];
}

const GET = <T>(path: string, query?: QueryParams) => apiRequest<T>('GET', path, { query });
const POST = <T>(path: string, body?: unknown, query?: QueryParams) => apiRequest<T>('POST', path, { body, query });

function mutationRequestId(): string {
  try {
    if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') return crypto.randomUUID();
  } catch {
    // Fall through to the time-based fallback.
  }
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}-${Math.random().toString(36).slice(2, 10)}`;
}
const PUT = <T>(path: string, body?: unknown) => apiRequest<T>('PUT', path, { body });
const PATCH = <T>(path: string, body?: unknown) => apiRequest<T>('PATCH', path, { body });
const DELETE = <T>(path: string, query?: QueryParams) => apiRequest<T>('DELETE', path, { query });

// Only successful writes invalidate reads. Writes are never coalesced or replayed.
async function changed<T>(request: Promise<T>, change: ResourceChange | ((data: T) => ResourceChange | void)): Promise<T> {
  const epoch = apiHooks.sessionEpoch();
  const result = await request;
  if (epoch === apiHooks.sessionEpoch()) {
    const event = typeof change === 'function' ? change(result) : change;
    if (event) apiHooks.onChange(event);
  }
  return result;
}

function savedSettings(settings: SettingsResponse): ResourceChange {
  return { kind: 'settings', mailboxId: settings.mailboxId || undefined, settings };
}

function sent({ attempt }: SendResultResponse): ResourceChange | void {
  if (attempt?.status === 'accepted') return { kind: 'drafts', draftDelta: -1, op: 'sent' };
}

const pages = new Map<string, Promise<MessagePage>>();
export function invalidatePageRequests() {
  pages.clear();
}

function messagePage(query: QueryParams) {
  const key = withQuery('/api/messages', query);
  const pending = pages.get(key);
  if (pending) return pending;
  const request = GET<MessagePage>(key).finally(() => {
    if (pages.get(key) === request) pages.delete(key);
  });
  pages.set(key, request);
  return request;
}

export const api = {
  setup: {
    status: () => GET<SetupStatus>('/api/setup/status'),
    unlock: (code: string) => POST<{ csrfToken: string; sessionId?: string; expiresAt?: string }>('/api/setup/unlock', { code }),
    password: (password: string) => POST<{ ok: boolean }>('/api/setup/password', { password }),
    validate: (input: SetupValidateInput) => POST<SetupValidateResult>('/api/setup/validate', input),
    masterKey: (input: { mode: 'generate' | 'import'; masterKey?: string }) =>
      POST<SetupMasterKeyResult>('/api/setup/master-key', input),
    activate: () => POST<{ ok: boolean }>('/api/setup/activate')
  },
  auth: {
    login: (password: string, totpCode?: string) =>
      POST<SessionInfo>('/api/auth/login', totpCode ? { password, totpCode } : { password }),
    logout: () => POST<{ ok: boolean }>('/api/auth/logout'),
    session: () => GET<SessionInfo>('/api/session'),
    reauth: (password: string) => POST<{ freshUntil: string }>('/api/auth/reauth', { password }),
    changePassword: (currentPassword: string, newPassword: string) =>
      POST<{ ok: boolean }>('/api/auth/password', { currentPassword, newPassword }),
    sessions: () => GET<{ sessions: { id: string; current: boolean; userAgent?: string; createdAt?: string; lastSeenAt?: string; expiresAt?: string }[] }>('/api/auth/sessions'),
    revokeSession: (id: string) => DELETE<{ ok: boolean }>(`/api/auth/sessions/${enc(id)}`),
    renewRecoveryCredential: (currentPassword: string) =>
      POST<{ recoveryCredential: string }>('/api/auth/recovery-credential/renew', { currentPassword }),
    passkeyLoginBegin: () => POST<PasskeyLoginBeginResponse>('/api/auth/passkey/login/begin', {}),
    passkeyLoginFinish: (challengeId: string, credential: AuthenticationResponseJSON) =>
      POST<SessionInfo>('/api/auth/passkey/login/finish', { challengeId, credential }),
    mfa: () => GET<MFAStatus>('/api/auth/mfa'),
    totpSetup: () => POST<TotpSetupResponse>('/api/auth/totp/setup', {}),
    totpEnable: (secret: string, code: string) => POST<{ ok: boolean }>('/api/auth/totp/enable', { secret, code }),
    totpDisable: () => POST<{ ok: boolean }>('/api/auth/totp/disable', {}),
    passkeyRegisterBegin: (name?: string) =>
      POST<PasskeyRegisterBeginResponse>('/api/auth/passkey/register/begin', name ? { name } : {}),
    passkeyRegisterFinish: (challengeId: string, credential: RegistrationResponseJSON) =>
      POST<PasskeyRegisterFinishResponse>('/api/auth/passkey/register/finish', { challengeId, credential }),
    deletePasskey: (id: string) => DELETE<{ ok: boolean }>(`/api/auth/passkeys/${enc(id)}`)
  },
  recovery: {
    unlock: (credential: string) => POST<{ csrfToken: string }>('/api/recovery/unlock', { credential }),
    status: () => GET<RecoveryStatus>('/api/recovery/status'),
    test: (database: DatabaseConfigInput) =>
      POST<SetupValidateResult>('/api/recovery/test', { database }),
    apply: (database: DatabaseConfigInput) =>
      POST<{ ok: boolean }>('/api/recovery/apply', { database }),
    masterKey: (masterKey: string) =>
      POST<{ ok: boolean; ready?: boolean }>('/api/recovery/master-key', { masterKey })
  },
  connections: {
    get: () => GET<ConnectionsResponse>('/api/connections'),
    putProvider: (provider: 'gmail' | 'graph', input: { clientId: string; clientSecret?: string }) =>
      PUT<{ provider: string; configured: boolean; callbackUrl: string }>(`/api/connections/${provider}`, input),
    deleteProvider: (provider: 'gmail' | 'graph') => DELETE<{ ok: boolean }>(`/api/connections/${provider}`),
    authorize: (provider: 'gmail' | 'graph', mailboxId?: string) =>
      POST<{ authorizeUrl: string }>(`/api/connections/${provider}/authorize`, mailboxId ? { mailboxId } : {})
  },
  mailboxes: {
    list: () => GET<MailboxView[]>('/api/mailboxes'),
    get: (id: string) => GET<MailboxView>(`/api/mailboxes/${enc(id)}`),
    test: (input: MailboxCreateInput | Record<string, unknown>) => POST<MailboxTestResult>('/api/mailboxes/test', input),
    discover: (email: string) => POST<MailboxDiscovery>('/api/mailboxes/discover', { email }),
    create: (input: MailboxCreateInput) => changed(POST<MailboxView>('/api/mailboxes', input), { kind: 'mailboxes' }),
    patch: (id: string, input: Record<string, unknown>) => changed(PATCH<MailboxView>(`/api/mailboxes/${enc(id)}`, input), { kind: 'mailboxes', mailboxId: id }),
    remove: (id: string, opts?: { force?: boolean; discard?: boolean }) =>
      changed(DELETE<{ ok?: boolean; unresolvedAttempts?: number; draftCount?: number } & Record<string, unknown>>(`/api/mailboxes/${enc(id)}`, opts), { kind: 'purge', mailboxId: id, op: 'remove' }),
    pause: (id: string) => changed(POST<{ ok?: boolean }>(`/api/mailboxes/${enc(id)}/pause`), { kind: 'mailboxes', mailboxId: id }),
    resume: (id: string) => changed(POST<{ ok?: boolean }>(`/api/mailboxes/${enc(id)}/resume`), { kind: 'mailboxes', mailboxId: id }),
    reconnect: (id: string) => changed(POST<{ authorizeUrl?: string; ok?: boolean }>(`/api/mailboxes/${enc(id)}/reconnect`), { kind: 'mailboxes', mailboxId: id }),
    clearCache: (id: string) => changed(POST<{ cleared?: number; ok?: boolean }>(`/api/mailboxes/${enc(id)}/clear-cache`), { kind: 'purge', mailboxId: id }),
    refresh: (id: string) => POST<{ started: boolean; coalesced?: boolean; skipped?: boolean; reason?: string }>(`/api/mailboxes/${enc(id)}/refresh`),
    archiveStart: (id: string, body: { mode: 'all' } | { mode: 'since'; since: string }) =>
      POST<{ progress?: import('./types').ArchiveProgress | null }>(`/api/mailboxes/${enc(id)}/archive/start`, body),
    archivePause: (id: string) =>
      POST<{ progress?: import('./types').ArchiveProgress | null }>(`/api/mailboxes/${enc(id)}/archive/pause`),
    archiveResume: (id: string) =>
      POST<{ progress?: import('./types').ArchiveProgress | null }>(`/api/mailboxes/${enc(id)}/archive/resume`),
    archiveDismiss: (id: string) =>
      POST<{ progress?: import('./types').ArchiveProgress | null }>(`/api/mailboxes/${enc(id)}/archive/dismiss`),
    headerIndex: (id: string) =>
      GET<{ progress?: import('./types').HeaderIndexProgress | null }>(`/api/mailboxes/${enc(id)}/header-index`),
    headerIndexStart: (id: string, body: { mode?: 'missing' | 'full' } = {}) =>
      POST<{ progress?: import('./types').HeaderIndexProgress | null }>(`/api/mailboxes/${enc(id)}/header-index`, body),
    headerIndexPause: (id: string) =>
      POST<{ progress?: import('./types').HeaderIndexProgress | null }>(`/api/mailboxes/${enc(id)}/header-index/pause`),
    headerIndexResume: (id: string) =>
      POST<{ progress?: import('./types').HeaderIndexProgress | null }>(`/api/mailboxes/${enc(id)}/header-index/resume`),
    sync: (id: string) => GET<{ mailboxId: string; states: import('./types').SyncState[]; paused: boolean; possibleGap: boolean; progress?: import('./types').SyncProgress }>(`/api/mailboxes/${enc(id)}/sync`),
    folders: (id: string) => GET<{ folders: Folder[]; countsKnown: boolean }>(`/api/mailboxes/${enc(id)}/folders`),
    folderOlder: (id: string, folderId: string, pageToken?: string, limit?: number) =>
      GET<MessagePage>(`/api/mailboxes/${enc(id)}/folders/${enc(folderId)}/older`, { pageToken, limit })
  },
  messages: {
    list: (query: {
      mailboxId?: string;
      folderId?: string;
      folderRole?: string;
      filter?: string;
      q?: string;
      beforeTime?: string;
      beforeId?: string;
      limit?: number;
      fallback?: boolean;
      threaded?: boolean;
    }) => messagePage(query),
    get: (id: string) => GET<MessageDetail>(`/api/messages/${enc(id)}`),
    mutate: (input: {
      ids: string[];
      op: 'read' | 'unread' | 'flag' | 'unflag' | 'archive' | 'trash' | 'junk' | 'not_junk' | 'move' | 'add_label' | 'remove_label';
      folderId?: string;
    }, mailboxId?: string) => changed(POST<{ results: import('./types').MutationResult[] }>('/api/messages/mutate', input), ({ results }) => {
      const ids = results.filter((r) => r.ok).map((r) => r.id);
      if (ids.length) return { kind: 'messages', mailboxId, ids, op: input.op };
    }),
    eml: (id: string) => apiFetchBlob(`/api/messages/${enc(id)}/eml`),
    attachment: (id: string, partId: string) => apiFetchBlob(`/api/messages/${enc(id)}/attachments/${enc(partId)}`),
    remoteImage: (id: string, imageId: string | number, signal?: AbortSignal) =>
      apiFetchBlob(`/api/messages/${enc(id)}/remote-images/${enc(String(imageId))}`, signal),
    remoteGrant: (
      id: string,
      target:
        | { type: 'origin'; origin: string }
        | { type: 'sender'; email: string }
        | { type: 'sender_domain'; domain: string },
      imageIds?: Array<string | number>
    ) =>
      POST<RemoteGrantResult>(`/api/messages/${enc(id)}/remote-grant`, {
        target,
        imageIds
      }),
    remoteGrantOrigins: (id: string, origins: string[]) =>
      POST<RemoteGrantResult>(`/api/messages/${enc(id)}/remote-grant`, { origins }),
    remoteRevoke: (id: string) => DELETE<{ ok: boolean }>(`/api/messages/${enc(id)}/remote-grant`),
    summary: (id: string) => GET<SummaryStateResponse>(`/api/messages/${enc(id)}/summary`),
    summarize: (id: string, input: SummarizeInput = {}) => POST<SummaryStateResponse>(`/api/messages/${enc(id)}/summary`, input)
  },
  mutations: {
    enqueue: (input: MutationEnqueueInput) =>
      POST<MutationsResponse>('/api/messages/mutations', {
        ...input,
        requestId: input.requestId || mutationRequestId()
      }),
    list: (query?: { mailboxId?: string; includeTerminal?: boolean; limit?: number }) =>
      GET<MutationJobsResponse>('/api/messages/mutations', query)
  },
  privacy: {
    exceptions: (mailboxId?: string) => GET<PrivacyExceptionsResponse>('/api/privacy/exceptions', { mailboxId }),
    putException: (input: {
      scope: 'global' | 'mailbox';
      mailboxId?: string;
      type: 'sender' | 'sender_domain' | 'resource_origin';
      value: string;
      decision: 'allow' | 'block';
      confirmBroadDomain?: boolean;
    }) => changed(PUT<PrivacyExceptionsResponse>('/api/privacy/exceptions', input), { kind: 'settings', mailboxId: input.mailboxId, op: 'privacy' }),
    deleteException: (query: { scope: string; mailboxId?: string; type: string; value: string }) =>
      changed(DELETE<PrivacyExceptionsResponse>('/api/privacy/exceptions', query), { kind: 'settings', mailboxId: query.mailboxId, op: 'privacy' }),
    clearExceptions: (input: { scope: 'global' | 'mailbox'; mailboxId?: string; type?: string }) =>
      changed(POST<PrivacyExceptionsResponse>('/api/privacy/exceptions/clear', input), { kind: 'settings', mailboxId: input.mailboxId, op: 'privacy' })
  },
  search: {
    local: (query: {
      q?: string;
      mailboxId?: string;
      folderId?: string;
      from?: string;
      to?: string;
      cc?: string;
      subject?: string;
      hasAttachment?: boolean;
      match?: 'all' | 'any';
      since?: string;
      before?: string;
      unread?: boolean;
      flagged?: boolean;
      conditions?: SearchCondition[];
      limit?: number;
      cursor?: { beforeTime: string; beforeId: string };
    }) =>
      GET<{
        messages: MessageRow[];
        nextCursor?: { beforeTime: string; beforeId: string };
        total?: number;
      }>('/api/search/local', {
        q: query.q,
        mailboxId: query.mailboxId,
        folderId: query.folderId,
        from: query.from,
        to: query.to,
        cc: query.cc,
        subject: query.subject,
        attachment: query.hasAttachment,
        match: query.match,
        since: query.since,
        before: query.before,
        unread: query.unread,
        flagged: query.flagged,
        conditions: query.conditions?.length ? JSON.stringify(query.conditions) : undefined,
        limit: query.limit,
        // The backend accepts either an opaque cursor or beforeTime/beforeId.
        // Forward the structured cursor as the individual query fields.
        beforeTime: query.cursor?.beforeTime,
        beforeId: query.cursor?.beforeId
      }),
    providers: (input: ProviderSearchRequest) => POST<ProviderSearchResponse>('/api/search/providers', input)
  },
  unsubscribe: {
    prepare: (messageId: string, method: 'one_click' | 'https' | 'mailto', uriIndex?: number) =>
      changed(POST<UnsubscribePrepareResult>(`/api/messages/${enc(messageId)}/unsubscribe/prepare`, uriIndex === undefined ? { method } : { method, uriIndex }),
        (result) => result.kind === 'draft' ? { kind: 'drafts', draftDelta: 1 } : undefined),
    confirm: (actionId: string) => POST<UnsubscribeConfirmResult>(`/api/unsubscribe/${enc(actionId)}/confirm`),
    attempts: (messageId: string) => GET<{ attempts: UnsubscribeAttempt[] }>(`/api/messages/${enc(messageId)}/unsubscribe/attempts`)
  },
  receipts: {
    decide: (messageId: string, decision: 'send' | 'decline') =>
      changed(POST<ReceiptResult>(`/api/messages/${enc(messageId)}/receipt`, { decision }), { kind: 'messages', ids: [messageId], op: 'receipt' })
  },
  drafts: {
    list: (mailboxId?: string, summary?: boolean) => GET<{ drafts: Draft[] }>('/api/drafts', { mailboxId, summary }),
    count: (mailboxId?: string) => GET<{ count: number }>('/api/drafts/count', { mailboxId }),
    create: (input: DraftCreateInput) => changed(POST<DraftCreateResult>('/api/drafts', input), { kind: 'drafts', draftDelta: 1 }),
    createFromMessage: (messageId: string, action: 'reply' | 'reply_all' | 'forward' | 'new', mailboxId?: string, mode?: string) =>
      changed(POST<DraftCreateResult>(`/api/messages/${enc(messageId)}/drafts`, { action, mailboxId, mode }), { kind: 'drafts', draftDelta: 1 }),
    get: (id: string) => GET<{ draft: Draft; uploads: Upload[] }>(`/api/drafts/${enc(id)}`),
    update: (id: string, input: DraftUpdateInput) => PUT<Draft>(`/api/drafts/${enc(id)}`, input),
    duplicate: (id: string, expectedVersion?: number) => changed(POST<{ draft: Draft }>(`/api/drafts/${enc(id)}/duplicate`, { expectedVersion }), { kind: 'drafts', draftDelta: 1 }),
    move: (id: string, input: { expectedVersion: number; mailboxId: string }) =>
      POST<DraftMoveResult>(`/api/drafts/${enc(id)}/move`, input),
    remove: (id: string) => changed(DELETE<{ ok: boolean }>(`/api/drafts/${enc(id)}`), { kind: 'drafts', draftDelta: -1 }),
    convertPreview: (id: string, to: 'plain' | 'rich') => POST<ConvertPreview>(`/api/drafts/${enc(id)}/convert-preview`, { to }),
    send: (id: string, expectedVersion: number, idempotencyKey: string) =>
      changed(POST<SendResultResponse>(`/api/drafts/${enc(id)}/send`, { expectedVersion, idempotencyKey }), sent)
  },
  uploads: {
    upload: (
      file: File,
      opts: {
        mailboxId: string;
        draftId?: string;
        inline: boolean;
        onProgress?: (percent: number) => void;
        signal?: AbortSignal;
      }
    ) => {
      const form = new FormData();
      form.append('file', file, file.name);
      form.append('mailboxId', opts.mailboxId);
      if (opts.draftId) form.append('draftId', opts.draftId);
      form.append('inline', opts.inline ? 'true' : 'false');
      return uploadMultipart<{ upload: Upload }>('/api/uploads', form, {
        onProgress: opts.onProgress,
        signal: opts.signal
      }).then((r) => r.upload);
    },
    remove: (id: string) => DELETE<{ ok: boolean }>(`/api/uploads/${enc(id)}`),
    contentBlob: (id: string) => apiFetchBlob(`/api/uploads/${enc(id)}/content`)
  },
  attempts: {
    list: (query: { mailboxId?: string; draftId?: string; unresolved?: boolean; limit?: number }) =>
      GET<{ attempts: SendAttempt[] }>('/api/attempts', query),
    get: (id: string) => changed(GET<{ attempt: SendAttempt }>(`/api/attempts/${enc(id)}`), ({ attempt }) =>
      attempt?.status === 'accepted' ? { kind: 'drafts', op: 'sent' } : undefined),
    retry: (id: string, idempotencyKey: string, confirmUnknown = false) =>
      changed(POST<SendResultResponse>(`/api/attempts/${enc(id)}/retry`, { idempotencyKey, confirmUnknown }), sent)
  },
  settings: {
    get: (mailboxId?: string) => GET<SettingsResponse>('/api/settings', { mailboxId }),
    put: (input: { scope: 'global' | 'mailbox'; ownerId?: string; mailboxId?: string; values: Record<string, unknown> }) =>
      changed(PUT<SettingsResponse>('/api/settings', input), savedSettings),
    deleteOverride: (scope: 'global' | 'mailbox', ownerId: string, key: string) =>
      changed(DELETE<SettingsResponse>(`/api/settings/${enc(scope)}/${enc(ownerId)}/${enc(key)}`), savedSettings),
    reset: (input: { scope: 'global' | 'mailbox'; ownerId: string; keys?: string[] }) =>
      changed(POST<SettingsResponse>('/api/settings/reset', input), savedSettings),
    exportData: (includeExceptions: boolean) => GET<Record<string, unknown>>('/api/settings/export', { includeExceptions }),
    importPreview: (document: unknown, options: Record<string, unknown>) =>
      POST<ImportPreview>('/api/settings/import/preview', { document, options }),
    importApply: (document: unknown, options: Record<string, unknown>) =>
      changed(POST<ImportPreview>('/api/settings/import', { document, options }), { kind: 'settings' })
  },
  notifications: {
    destinations: () => GET<{ destinations: Destination[] }>('/api/notifications/destinations'),
    createDestination: (input: DestinationInput) => POST<Destination>('/api/notifications/destinations', input),
    updateDestination: (id: string, input: Omit<DestinationInput, 'token' | 'secret'>) =>
      PUT<Destination>(`/api/notifications/destinations/${enc(id)}`, input),
    setDestinationSecret: (id: string, input: { token?: string; secret?: string; header?: string; clear?: boolean }) =>
      POST<Destination>(`/api/notifications/destinations/${enc(id)}/secret`, input),
    deleteDestination: (id: string) => DELETE<{ ok: boolean }>(`/api/notifications/destinations/${enc(id)}`),
    testDestination: (id: string) => POST<{ ok: boolean; status?: number; error?: string }>(`/api/notifications/destinations/${enc(id)}/test`),
    telegramChats: (input: { destinationId?: string; token?: string }) =>
      POST<TelegramChatsResult>('/api/notifications/telegram/chats', input),
    webPushKey: () => GET<{ publicKey: string }>('/api/notifications/webpush/key'),
    subscribeWebPush: (input: WebPushSubscribeInput) => POST<Destination>('/api/notifications/webpush/subscribe', input),
    rules: () => GET<{ rules: Rule[] }>('/api/notifications/rules'),
    createRule: (input: RuleInput) => POST<Rule>('/api/notifications/rules', input),
    updateRule: (id: string, input: RuleInput) => PUT<Rule>(`/api/notifications/rules/${enc(id)}`, input),
    deleteRule: (id: string) => DELETE<{ ok: boolean }>(`/api/notifications/rules/${enc(id)}`),
    orderRules: (ids: string[]) => PUT<{ rules?: Rule[]; ok?: boolean }>('/api/notifications/rules/order', { ids }),
    previewRule: (input: RulePreviewRequest) => POST<RulePreview>('/api/notifications/rules/preview', input),
    jobs: (query: { mailboxId?: string; destinationId?: string; status?: string; limit?: number }) =>
      GET<{ jobs: NotificationJobView[] }>('/api/notifications/jobs', query),
    replayJob: (id: string) => POST<{ ok?: boolean; job?: NotificationJobView }>(`/api/notifications/jobs/${enc(id)}/replay`, { confirm: true }),
    cancelJob: (id: string) => POST<{ ok?: boolean }>(`/api/notifications/jobs/${enc(id)}/cancel`),
    events: (query: { mailboxId?: string; limit?: number }) => GET<{ events: unknown[] }>('/api/notifications/events', query)
  },
  status: () => GET<StatusResponse>('/api/status'),
  statusSummary: () => GET<StatusSummary>('/api/status/summary'),
  maintenance: {
    pauseWorkers: () => POST<{ workersPaused: boolean }>('/api/maintenance/pause-workers'),
    resumeWorkers: () => POST<{ workersPaused: boolean }>('/api/maintenance/resume-workers'),
    clearCache: (mailboxId?: string) => changed(POST<{ cleared: number }>('/api/maintenance/clear-cache', mailboxId ? { mailboxId } : {}), { kind: 'purge', mailboxId }),
    rebuildCache: (mailboxId?: string) => changed(POST<{ rebuilding: boolean; started?: number; coalesced?: string[] }>('/api/maintenance/rebuild-cache', mailboxId ? { mailboxId } : {}), { kind: 'purge', mailboxId }),
    clearBodyCache: (mailboxId?: string) => changed(POST<{ cleared: number }>('/api/maintenance/clear-body-cache', mailboxId ? { mailboxId } : {}), { kind: 'purge', mailboxId, op: 'body' })
  },
  instance: {
    get: () => GET<InstanceResponse>('/api/instance'),
    putNetwork: (input: { publicBaseUrl?: string; privateAllowlist?: { service: string; host: string; port: number }[] }) =>
      PUT<InstanceResponse>('/api/instance/network', input),
    listenerTest: (host: string, port: number) => POST<{ ok: boolean; message?: string }>('/api/instance/listener/test', { host, port }),
    listenerApply: (host: string, port: number) =>
      POST<{ ok: boolean; listener?: { host: string; port: number }; deadline?: string; url?: string }>('/api/instance/listener/apply', { host, port }),
    listenerConfirm: () => POST<{ ok: boolean; listener?: { host: string; port: number } }>('/api/instance/listener/confirm'),
    putDataDir: (dataDir: string) => PUT<{ ok: boolean; dataDir: string; filesCopied: number }>('/api/instance/data-dir', { dataDir })
  },
  database: {
    test: (input: DatabaseConfigInput) =>
      POST<{ ok: boolean; checks: ValidationCheck[] }>('/api/database/test', input),
    apply: (input: DatabaseConfigInput) =>
      POST<{ ok: boolean; checks?: ValidationCheck[] }>('/api/database/apply', input)
  },
  security: {
    rotateMasterKey: (input: { mode: 'generate' | 'import'; masterKey?: string }) =>
      POST<{ ok: boolean; fingerprint?: string }>('/api/security/master-key/rotate', input)
  },
  mcp: {
    tokens: () => GET<{ tokens: MCPToken[] }>('/api/mcp/tokens'),
    createToken: (input: { name?: string; scopes: string[] }) =>
      POST<{ token: string; mcpToken: MCPToken }>('/api/mcp/tokens', input),
    revokeToken: (id: string) => DELETE<{ ok: boolean }>(`/api/mcp/tokens/${enc(id)}`)
  },
  ai: {
    getConfig: () => GET<AIConfig>('/api/ai/config'),
    putConfig: (input: AIConfigInput) => PUT<AIConfig>('/api/ai/config', input),
    composeWrite: (input: AIComposeWriteInput, signal?: AbortSignal) =>
      apiRequest<AIComposeTextResponse>('POST', '/api/ai/compose/write', { body: input, signal }),
    composePolish: (input: AIComposePolishInput, signal?: AbortSignal) =>
      apiRequest<AIComposeTextResponse>('POST', '/api/ai/compose/polish', { body: input, signal })
  },
  activeView: {
    put: (
      viewId: string,
      input: { scope: 'unified-inbox' } | { scope: 'folder'; mailboxId: string; folderId: string }
    ) => apiRequest<void>('PUT', `/api/active-view/${enc(viewId)}`, { body: input }),
    remove: (viewId: string, opts?: { keepalive?: boolean }): Promise<void> => {
      if (!opts?.keepalive) return apiRequest<void>('DELETE', `/api/active-view/${enc(viewId)}`);
      const headers: Record<string, string> = { Accept: 'application/json' };
      const token = apiHooks.getCsrf();
      if (token) headers['X-CSRF-Token'] = token;
      return fetch(`/api/active-view/${enc(viewId)}`, {
        method: 'DELETE',
        credentials: 'same-origin',
        keepalive: true,
        headers
      }).then(() => undefined, () => undefined);
    }
  }
};

export type SignatureSetting = SignatureValue;
