// Hand-written request/response types matching ARCHITECTURE.md §6. These are
// kept in one module so switching to generated `schema.d.ts` types is local.

import type {
  PublicKeyCredentialCreationOptionsJSON,
  PublicKeyCredentialRequestOptionsJSON
} from '@simplewebauthn/browser';

export interface FieldError {
  field: string;
  message: string;
  location?: string;
}

export interface ApiErrorBody {
  status?: number;
  title?: string;
  detail?: string;
  message?: string;
  errors?: FieldError[];
}

export interface Address {
  name?: string;
  email: string;
}

export type ProviderKind = 'gmail' | 'graph' | 'imap';
export type MailboxState = 'active' | 'paused' | 'needs_reauth' | 'error';
export type FolderRole = 'inbox' | 'sent' | 'drafts' | 'trash' | 'junk' | 'archive' | 'other';

export interface Folder {
  id: string;
  mailboxId: string;
  providerId: string;
  name: string;
  parentId?: string;
  role: FolderRole;
  unreadCount: number;
  totalCount: number;
  countsKnown: boolean;
  sortOrder: number;
  updatedAt?: string;
}

export interface IMAPConfig {
  host: string;
  port: number;
  tlsMode: string;
  username: string;
  reuseSmtpCredentials?: boolean;
  sentPolicy?: string;
  sentFolderId?: string;
}

export interface SMTPConfig {
  host: string;
  port: number;
  tlsMode: string;
  username: string;
  reuseImapCredentials?: boolean;
}

export interface Mailbox {
  id: string;
  name: string;
  provider: ProviderKind;
  email: string;
  providerAccountId?: string;
  displayName: string;
  sortOrder: number;
  config?: {
    imap?: IMAPConfig;
    smtp?: SMTPConfig;
    folderMapping?: Record<string, string>;
    sentPolicy?: string;
  };
  state: MailboxState;
  statusMessage?: string;
  lastError?: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface DiscoveredMailServer {
  host: string;
  port: number;
  tlsMode: string;
  username?: string;
}

export interface MailboxDiscovery {
  imap?: DiscoveredMailServer;
  smtp?: DiscoveredMailServer;
  source: string;
}

export interface MailboxView extends Mailbox {
  hasCredential: boolean;
  lastSuccessAt?: string;
  nextRunAt?: string;
  lastAttemptAt?: string;
  possibleGap: boolean;
  gapNote?: string;
  folders?: Folder[];
  sync?: SyncState[];
  initialSync?: boolean;
  progress?: SyncProgress;
  running?: boolean;
}

export interface Draft {
  id: string;
  mailboxId: string;
  version: number;
  mode: 'rich' | 'plain';
  subject: string;
  preview?: string;
  to: Address[];
  cc: Address[];
  bcc: Address[];
  fromName?: string;
  fromEmail?: string;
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
  status: string;
  signatureAuto?: boolean;
  unsubscribeDraft?: boolean;
  createdAt: string;
  updatedAt: string;
}

export interface DraftCreateResult extends Draft {
  uploads?: Upload[];
  signature?: { html: string; text: string };
}

export interface DraftMoveResult {
  draft: Draft;
  uploads: Upload[];
  uploadIdMap?: Record<string, string>;
}

export interface Upload {
  id: string;
  mailboxId: string;
  draftId?: string;
  filename: string;
  contentType: string;
  size: number;
  inline: boolean;
  sha256?: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface SendRecipientOutcome {
  address: string;
  status: 'accepted' | 'rejected' | 'unknown';
  reason?: string;
}

export interface SendAttempt {
  id: string;
  mailboxId: string;
  draftId: string;
  draftVersion: number;
  idempotencyKey: string;
  retryOf?: string;
  status: 'pending' | 'accepted' | 'partial' | 'rejected' | 'unknown';
  warning?: string;
  error?: string;
  failedRecipients?: Record<string, string>;
  recipientOutcomes?: SendRecipientOutcome[];
  providerMessageId?: string;
  createdAt: string;
  updatedAt: string;
}

export interface CapabilitySet {
  provider: string;
  labels: boolean;
  move: boolean;
  archive: boolean;
  trash: boolean;
  junk?: boolean;
  flags: boolean;
  search: boolean;
  bodySearch: boolean;
  oneClickUnsubscribe: boolean;
  oneClickReason?: string;
  readReceipts: boolean;
  rawDownload: boolean;
  maxSendBytes: number;
}

export interface MessageMeta {
  id: string;
  mailboxId: string;
  providerId: string;
  threadId?: string;
  threadKey?: string;
  folderIds: string[];
  subject: string;
  fromName?: string;
  fromAddress: string;
  replyTo?: string;
  to?: Address[];
  cc?: Address[];
  listId?: string;
  snippet?: string;
  receivedAt: string;
  dateHeader?: string;
  unread: boolean;
  flagged: boolean;
  junk?: boolean;
  phishing?: boolean;
  hasAttachments?: boolean;
  size?: number;
  cachedAt?: string;
}

export interface MessageRow extends MessageMeta {
  mailboxName: string;
  mailboxEmail: string;
}

export interface MessageThread {
  key: string;
  mailboxId: string;
  threadKey: string;
  latestId: string;
  messageCount: number;
  unreadCount: number;
  flaggedCount: number;
  hasAttachments: boolean;
  messages: MessageRow[];
}

export interface MessagePage {
  messages: MessageRow[];
  threads?: MessageThread[];
  nextCursor?: { beforeTime: string; beforeId: string };
  source?: string;
  exhausted?: boolean;
  providerErrors?: { mailboxId: string; mailboxName?: string; mailboxEmail?: string; error: string }[];
  nextPageToken?: string;
  warning?: string;
  partial?: boolean;
}

export interface RemoteSite {
  origin: string;
  host: string;
  count: number;
  eligible: boolean;
  decision: 'block' | 'allow' | 'default' | string;
  reasons: string[];
  oneTimeGranted: boolean;
}

export interface RemoteImage {
  id: string | number;
  origin: string;
  url?: string;
  blocked: boolean;
  reason?: string;
  cached?: boolean;
}

export interface ViewerLink {
  id: string | number;
  href: string;
  text?: string;
  displayHost: string;
  actualHost: string;
  hostMismatch: boolean;
  numericHost: boolean;
  suspicious: boolean;
  scheme: string;
}

export interface ViewerAttachment {
  partId: string;
  filename: string;
  contentType: string;
  size: number;
  inline: boolean;
}

export interface ViewerHeader {
  name: string;
  value: string;
}

export interface UnsubscribeOption {
  method: 'one_click' | 'https' | 'mailto';
  label?: string;
  host?: string;
  address?: string;
  reason?: string;
  eligible: boolean;
  uriIndex?: number;
}

export interface ViewerRemote {
  blocked: boolean;
  defaultPolicy: 'block' | 'allow' | string;
  sites: RemoteSite[];
  images: RemoteImage[];
  eligibility?: string;
  authEvidence?: string;
}

export interface ViewerShortcuts {
  unsubscribe: {
    visible: boolean;
    options: UnsubscribeOption[];
    blockedReason?: string;
    listId?: string;
    sender?: string;
    warning?: string;
    oneClickReason?: string;
    bodyHintLinkIds?: number[];
    bodyHint?: boolean;
  };
  copyCode: {
    available: boolean;
    code?: string;
    source?: string;
  };
  receipt: {
    requested: boolean;
    target?: string;
    policy: 'never' | 'ask' | string;
    alreadySent: boolean;
    suppressedReason?: string;
    canSend: boolean;
  };
}

export interface MessageViewer {
  selectedMode: 'html' | 'simplified' | 'text' | string;
  modes: string[];
  html: string;
  simplifiedHtml: string;
  plainText: string;
  remote: ViewerRemote;
  links: ViewerLink[];
  attachments: ViewerAttachment[];
  headers: ViewerHeader[];
  shortcuts: ViewerShortcuts;
  capabilities: CapabilitySet;
  remoteContentDisabledReason?: string;
  canDownloadEml?: boolean;
}

export interface ReaderSettings {
  showUnsub: boolean;
  showCode: boolean;
  showSender: boolean;
  showSummaryAction: boolean;
  oneClick: boolean;
  codeDetect: boolean;
  markReadPolicy: string;
  markReadDelay: number;
  askExternal: boolean;
  warnLinks: boolean;
  receiptPolicy: string;
  dateFormat: string;
  relativeDates: boolean;
  timeZone: string;
}

export interface MessageDetail {
  message: MessageMeta & { mailboxName?: string; mailboxEmail?: string; cached?: boolean };
  viewer: MessageViewer;
  readerSettings?: ReaderSettings;
  temporaryGrant?: boolean;
}

export interface MutationResult {
  id: string;
  ok: boolean;
  error?: string;
  unsupported?: boolean;
}

export type MutationOp =
  | 'read'
  | 'unread'
  | 'flag'
  | 'unflag'
  | 'archive'
  | 'trash'
  | 'junk'
  | 'not_junk'
  | 'move'
  | 'add_label'
  | 'remove_label';

export interface MutationEnqueueInput {
  requestId?: string;
  ids?: string[];
  id?: string;
  op: MutationOp;
  folderId?: string;
}

export interface MutationEnqueueResult {
  id: string;
  status: 'queued' | 'rejected';
  jobId?: string;
  error?: string;
  unsupported?: boolean;
}

export interface MutationsResponse {
  requestId?: string;
  results: MutationEnqueueResult[];
}

export type MutationJobState =
  | 'pending'
  | 'running'
  | 'retry'
  | 'succeeded'
  | 'failed'
  | 'unknown'
  | 'superseded';

export interface MutationJob {
  id: string;
  requestId?: string;
  mailboxId: string;
  messageId: string;
  providerId: string;
  op: MutationOp | string;
  folderId?: string;
  state: MutationJobState | string;
  attempts: number;
  error?: string;
  unsupported?: boolean;
  nextAttemptAt?: string;
  createdAt: string;
  updatedAt: string;
  finishedAt?: string;
}

export interface MutationJobsResponse {
  jobs: MutationJob[];
}

export interface UnsubscribeAttempt {
  id: string;
  mailboxId?: string;
  messageId?: string;
  method: string;
  targetHost: string;
  status: 'pending' | 'accepted' | 'rejected' | 'unknown' | string;
  httpStatus?: number;
  detail?: string;
  createdAt: string;
  updatedAt?: string;
}

export type UnsubscribePrepareResult =
  | {
      kind: 'confirmation';
      actionId: string;
      method: string;
      targetHost: string;
      listId?: string;
      warning?: string;
      expiresAt?: string;
      label?: string;
    }
  | { kind: 'open'; url: string; host: string; warning?: string }
  | { kind: 'draft'; draftId: string };

export interface UnsubscribeConfirmResult {
  attempt: UnsubscribeAttempt;
  coalesced?: boolean;
}

export interface ReceiptResult {
  status: 'sent' | 'declined' | 'suppressed' | 'failed' | 'unknown' | 'already_sent' | string;
  detail?: string;
  attemptId?: string;
}

export interface SearchLocalResult {
  messages: MessageRow[];
  nextCursor?: { beforeTime: string; beforeId: string };
  total?: number;
}

export type SearchConditionField =
  | 'from'
  | 'to'
  | 'cc'
  | 'subject'
  | 'body'
  | 'date'
  | 'size'
  | 'unread'
  | 'flagged'
  | 'attachment';

export type SearchConditionOp =
  | 'contains'
  | 'not_contains'
  | 'equals'
  | 'not_equals'
  | 'begins_with'
  | 'ends_with'
  | 'before'
  | 'after'
  | 'larger'
  | 'smaller'
  | 'is'
  | 'is_not';

export interface SearchCondition {
  field: SearchConditionField;
  op: SearchConditionOp;
  value?: string;
}

export interface ProviderSearchQuery {
  from?: string;
  to?: string;
  cc?: string;
  subject?: string;
  text?: string;
  body?: boolean;
  hasAttachment?: boolean;
  matchAny?: boolean;
  since?: string;
  before?: string;
  unreadOnly?: boolean;
  flaggedOnly?: boolean;
  conditions?: SearchCondition[];
}

export interface ProviderSearchRequest {
  query: ProviderSearchQuery;
  mailboxes: { mailboxId: string; pageToken?: string }[];
  limit?: number;
}

export interface ProviderSearchGroup {
  mailboxId: string;
  mailboxName: string;
  status: 'ok' | 'error' | 'timeout' | string;
  error?: string;
  unsupported?: string[];
  partial?: boolean;
  warning?: string;
  messages: MessageRow[];
  nextPageToken?: string;
}

export interface ProviderSearchResponse {
  results: ProviderSearchGroup[];
}

export interface ConvertPreview {
  mode: 'plain' | 'rich' | string;
  text?: string;
  html?: string;
  lostFormatting?: { feature: string; count: number }[];
  inlineImages?: { uploadId: string; filename: string; size: number; available: boolean }[];
  movedAttachmentIds?: string[];
}

export interface SendResultResponse {
  attempt: SendAttempt;
}

export interface SettingsScope {
  scope: 'global' | 'mailbox';
  ownerId: string;
}

export interface SettingDefinition {
  key: string;
  section: string;
  labelKey?: string;
  descriptionKey?: string;
  kind: 'string' | 'int' | 'bool' | 'string_list' | 'json' | 'signature' | 'exceptions' | string;
  scopes: ('global' | 'mailbox')[];
  default: unknown;
  min?: number;
  max?: number;
  enum?: string[];
  unit?: string;
  activation?: string;
  multiline?: boolean;
  advanced?: boolean;
  // Some API variants embed resolved metadata alongside the definition.
  value?: unknown;
  source?: string;
  global?: unknown;
  mailbox?: unknown;
}

export interface ResolvedSetting {
  key: string;
  value: unknown;
  source: 'default' | 'global' | 'mailbox' | string;
  default?: unknown;
  global?: unknown;
  mailbox?: unknown;
}

export interface SettingsResponse {
  mailboxId?: string;
  definitions: SettingDefinition[];
  snapshot: { mailboxId?: string; items: Record<string, ResolvedSetting> };
  overrides?: {
    global?: Record<string, unknown>;
    mailbox?: Record<string, unknown>;
  };
}

export interface SignatureValue {
  html: string;
  text: string;
  inlineUploadIds: string[];
}

export interface PrivacyExceptionView {
  scope?: 'global' | 'mailbox' | string;
  mailboxId?: string;
  type: 'sender' | 'sender_domain' | 'resource_origin' | string;
  value: string;
  decision: 'allow' | 'block' | string;
  effectiveScope?: string;
}

export interface PrivacyExceptionsResponse {
  exceptions: PrivacyExceptionView[];
  global: PrivacyExceptionView[];
  mailbox: PrivacyExceptionView[];
  effective?: PrivacyExceptionView[];
}

export interface Destination {
  id: string;
  name: string;
  kind: 'ntfy' | 'webhook' | 'telegram' | 'webpush' | string;
  enabled: boolean;
  privacyMax: 'generic' | 'mailbox' | 'sender' | 'subject' | 'full' | string;
  topic?: string;
  clientId?: string;
  priority?: number;
  titleFormat?: string;
  clickLink?: boolean;
  chatId?: string;
  messageThreadId?: number;
  format?: 'html' | 'plain' | string;
  silent?: boolean;
  hasToken?: boolean;
  hasSecret?: boolean;
  endpointHost?: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface DestinationInput {
  name: string;
  kind: 'ntfy' | 'webhook' | 'telegram' | string;
  enabled: boolean;
  privacyMax: string;
  endpoint?: string;
  topic?: string;
  token?: string;
  priority?: number;
  titleFormat?: string;
  clickLink?: boolean;
  chatId?: string;
  messageThreadId?: number;
  format?: 'html' | 'plain' | string;
  silent?: boolean;
  secret?: string;
  header?: string;
}

export interface TelegramChat {
  id: string;
  type: string;
  title?: string;
  username?: string;
  messageThreadId?: number;
}

export interface TelegramChatsResult {
  botUsername?: string;
  chats: TelegramChat[];
  error?: string;
}

export interface WebPushSubscribeInput {
  clientId: string;
  name?: string;
  endpoint: string;
  keys: { p256dh: string; auth: string };
  enabled?: boolean;
  privacyMax?: string;
  titleFormat?: string;
}

export interface RuleTarget {
  destinationId: string;
  priority?: number;
  privacyMax?: string;
  titleFormat?: string;
  disableLink?: boolean;
  suppress?: boolean;
}

export interface Rule {
  id: string;
  position: number;
  enabled: boolean;
  mailboxId?: string;
  matchFromAddresses?: string[];
  matchFromDomains?: string[];
  matchListIds?: string[];
  matchSubjectContains?: string[];
  action: 'mute' | 'notify' | 'adjust' | string;
  targets?: RuleTarget[];
  destinationIds?: string[];
  createdAt?: string;
  updatedAt?: string;
}

export interface RuleInput {
  enabled: boolean;
  mailboxId?: string;
  matchFromAddresses?: string[];
  matchFromDomains?: string[];
  matchListIds?: string[];
  matchSubjectContains?: string[];
  action: 'mute' | 'notify' | 'adjust' | string;
  targets?: RuleTarget[];
  destinationIds?: string[];
}

export interface RulePreviewRequest {
  rule?: RuleInput;
  ruleId?: string;
  event: {
    mailboxId: string;
    from?: string;
    listId?: string;
    subject?: string;
    receivedAt?: string;
    unread?: boolean;
  };
  destinationIds?: string[];
}

export interface RulePreviewSelected {
  id: string;
  name: string;
  kind?: string;
  privacyMax?: string;
  priority?: number;
  titleFormat?: string;
  clickLink?: boolean;
  allowedFields?: string[];
  title?: string;
  body?: string;
}

export interface RulePreviewSkipped {
  id: string;
  name: string;
  reason: string;
}

export interface RulePreview {
  decision: 'notify' | 'mute' | 'none' | 'silent' | string;
  decidingRule?: Rule | { id?: string; position?: number; action?: string } | null;
  wouldBeOverriddenBy?: Rule | { id?: string; position?: number; action?: string } | null;
  selectedDestinations: RulePreviewSelected[];
  skippedTargets: RulePreviewSkipped[];
  payloadPreview?: {
    title?: string;
    body?: string;
    fields?: string[];
    payload?: unknown;
  } | null;
}

export interface NotificationJobView {
  id: string;
  eventId?: string;
  destinationId: string;
  destinationName?: string;
  mailboxId?: string;
  mailboxName?: string;
  messageId?: string;
  status: 'pending' | 'sending' | 'sent' | 'failed' | 'canceled' | string;
  attempts: number;
  maxAttempts: number;
  nextAttemptAt?: string;
  allowedFields?: string[];
  privacyLevel?: string;
  lastError?: string;
  lastHttpStatus?: number;
  payload?: unknown;
  createdAt?: string;
  updatedAt?: string;
  finishedAt?: string;
}

export interface SyncState {
  mailboxId: string;
  scope: string;
  folderId?: string;
  baselineDone?: boolean;
  lastSuccessAt?: string;
  lastAttemptAt?: string;
  lastError?: string;
  failureCount?: number;
  nextRunAt?: string;
  possibleGap?: boolean;
  gapNote?: string;
  updatedAt?: string;
}

export interface SyncProgress {
  phase: 'preparing' | 'baseline' | 'incremental' | 'rebuild' | string;
  processed: number;
  pages: number;
  total?: number;
  startedAt: string;
  updatedAt: string;
}

export interface CacheStats {
  messages: number;
  messageBytes: number;
  messageBodies: number;
  messageBodyBytes: number;
  messageImages?: number;
  messageImageBytes?: number;
  mailboxes: number;
  drafts: number;
  uploads: number;
  uploadBytes: number;
  pendingJobs: number;
  failedJobs: number;
  unresolvedAttempts?: number;
}

export interface PendingListener {
  host: string;
  port: number;
  url?: string;
  deadline?: string;
}

export interface StatusMailbox {
  id: string;
  name: string;
  provider: string;
  email: string;
  state: MailboxState | string;
  lastSuccessAt?: string;
  lastAttemptAt?: string;
  nextRunAt?: string;
  lastError?: string;
  possibleGap?: boolean;
  gapNote?: string;
  initialSync?: boolean;
  running?: boolean;
  progress?: SyncProgress;
  archive?: ArchiveProgress;
  headerIndex?: HeaderIndexProgress;
  realtime?: { state?: string; lastError?: string };
}

export interface ArchiveProgress {
  status: 'enumerating' | 'running' | 'paused' | 'done' | 'failed' | string;
  enumerationDone?: boolean;
  since?: string;
  total: number;
  processed: number;
  failed: number;
  pending: number;
  bytes: number;
  lastError?: string;
  startedAt?: string;
  updatedAt?: string;
  finishedAt?: string;
  folders?: Array<{
    folderId?: string;
    name?: string;
    total: number;
    processed: number;
    failed: number;
    pending: number;
    bytes: number;
  }>;
  failures?: Array<{ messageId: string; folderId?: string; error: string }>;
}

export interface HeaderIndexProgress {
  status: 'not_started' | 'indexing' | 'paused' | 'complete' | 'failed' | string;
  foldersTotal: number;
  foldersDone: number;
  failedFolders?: number;
  messagesIndexed: number;
  messagesTotal?: number;
  messagesProcessed?: number;
  currentFolder?: string;
  lastError?: string;
  startedAt?: string;
  updatedAt?: string;
  finishedAt?: string;
}

export interface StatusSummary {
  workersPaused: boolean;
  mailboxes: StatusMailbox[];
  pendingListener?: PendingListener | null;
  editableDraftCount: number;
}

export interface StatusResponse {
  version: string;
  startedAt?: string;
  setupComplete: boolean;
  database: { healthy: boolean; message?: string };
  workersPaused: boolean;
  mailboxes: StatusMailbox[];
  syncStates?: SyncState[];
  cache: CacheStats;
  notifications: { pendingJobs: number; failedJobs: number };
  pendingListener?: PendingListener | null;
}

export interface SessionInfo {
  authenticated: boolean;
  csrfToken?: string;
  session?: { id: string; expiresAt?: string; freshUntil?: string; kind?: string };
  sessionId?: string;
  expiresAt?: string;
  user?: { name: string };
  needsSetup?: boolean;
  setupDisabled?: boolean;
  authMethods?: AuthMethods;
}

export interface AuthMethods {
  totpEnabled: boolean;
  passkeyCount: number;
}

export interface PasskeyInfo {
  id: string;
  name: string;
  createdAt: string;
  lastUsedAt?: string;
}

export interface MFAStatus {
  totpEnabled: boolean;
  passkeys: PasskeyInfo[];
}

export interface TotpSetupResponse {
  secret: string;
  otpauthUri: string;
}

export interface PasskeyLoginBeginResponse {
  challengeId: string;
  options: PublicKeyCredentialRequestOptionsJSON;
}

export interface PasskeyRegisterBeginResponse {
  challengeId: string;
  options: PublicKeyCredentialCreationOptionsJSON;
}

export interface PasskeyRegisterFinishResponse {
  ok: boolean;
  passkey: PasskeyInfo;
}

export interface SetupStatus {
  needsSetup: boolean;
  setupUnlocked: boolean;
  setupDisabled: boolean;
  hasMasterKey: boolean;
  listener?: { host: string; port: number };
  publicBaseUrl?: string;
  dataDir?: string;
}

export interface ValidationCheck {
  name: string;
  ok: boolean;
  message: string;
}

export interface SetupValidateResult {
  ok: boolean;
  checks: ValidationCheck[];
  callbacks?: { gmail?: string; graph?: string };
}

export interface DatabaseConfigInput {
  sqlitePath?: string;
}

export interface SetupValidateInput {
  listener: { host: string; port: number };
  publicBaseUrl: string;
  dataDir: string;
  database: DatabaseConfigInput;
}

export interface SetupMasterKeyResult {
  recoveryCredential: string;
  fingerprint?: string;
}

export interface RecoveryStatus {
  database: {
    sqlitePath?: string;
  };
  healthy: boolean;
  message?: string;
  installationId?: string;
}

export interface ConnectionProvider {
  configured: boolean;
  clientId?: string;
  hasSecret: boolean;
  callbackUrl: string;
}

export interface ConnectionsResponse {
  providers: {
    gmail: ConnectionProvider;
    graph: ConnectionProvider;
  };
  mailboxes: MailboxView[];
}

export interface IMAPTestInput {
  host: string;
  port: number;
  tlsMode: string;
  username: string;
  password?: string;
  reuseImapCredentials?: boolean;
  reuseSmtpCredentials?: boolean;
}

export interface MailboxTestResult {
  imap?: { ok: boolean; error?: string; folders?: { providerId: string; name: string; role?: string }[] };
  smtp?: { ok: boolean; error?: string };
  folders?: { providerId: string; name: string; role?: string }[];
}

export interface MailboxCreateInput {
  name: string;
  email: string;
  displayName: string;
  imap: { host: string; port: number; tlsMode: string; username: string; password?: string };
  smtp: {
    host: string;
    port: number;
    tlsMode: string;
    username: string;
    reuseImapCredentials: boolean;
    password?: string;
  };
  sentPolicy: 'server' | 'append';
  sentFolderId?: string;
  folderMapping?: Record<string, string>;
}

export interface AllowlistEntry {
  service: string;
  host: string;
  port: number;
}

export interface InstanceResponse {
  listener: { host: string; port: number };
  pendingListener?: PendingListener | null;
  listenerDeadline?: string;
  publicBaseUrl: string;
  dataDir: string;
  database: {
    sqlitePath?: string;
  };
  allowlist: AllowlistEntry[];
  callbacks: { gmail?: string; graph?: string };
  oauth?: {
    gmail: { clientId?: string; hasSecret: boolean; callbackUrl?: string };
    graph: { clientId?: string; hasSecret: boolean; callbackUrl?: string };
  };
}

export interface ImportPreview {
  ok?: boolean;
  valid?: boolean;
  errors?: FieldError[];
  changes?: { key: string; from?: unknown; to?: unknown }[];
  settingsChanged?: { scope?: string; ownerId?: string; key: string; old?: unknown; new?: unknown; from?: unknown; to?: unknown }[];
  unresolvedReferences?: { kind?: string; value?: string; reason?: string; name?: string }[];
  unresolvedMailboxIds?: string[];
  unresolvedDestinationIds?: string[];
  unresolvedRules?: { id?: string; name?: string; reason?: string }[];
  unresolvedDestinations?: { id?: string; name?: string; reason?: string }[];
  disabledRules?: { id?: string; name?: string; reason?: string }[] | number;
  rulesDisabled?: number;
  newImageHosts?: string[];
  newAutomaticImageHosts?: string[];
  applied?: boolean;
  document?: unknown;
}

export interface ApiMessagePage {
  messages: MessageRow[];
  nextCursor?: { beforeTime: string; beforeId: string };
}

export type MCPScope = 'read' | 'triage' | 'compose' | 'send';

export interface MCPToken {
  id: string;
  name: string;
  tokenPrefix: string;
  scopes: MCPScope[];
  createdAt: string;
  lastUsedAt?: string;
}

export type AIProvider = 'openai' | 'anthropic';
export type AIThinking = 'default' | 'none' | 'low' | 'medium' | 'high' | 'xhigh' | 'max';

export interface AIConfig {
  provider: AIProvider;
  baseUrl: string;
  model: string;
  thinking: AIThinking;
  systemPrompt: string;
  composePrompt: string;
  polishPrompt: string;
  apiKeyConfigured: boolean;
  configured: boolean;
}

export interface AIConfigInput {
  provider?: AIProvider;
  baseUrl: string;
  model: string;
  thinking?: AIThinking;
  systemPrompt?: string;
  composePrompt?: string;
  polishPrompt?: string;
  apiKey?: string;
  clearApiKey?: boolean;
}

export interface AIComposeWriteInput {
  subject?: string;
  instruction?: string;
  quote?: string;
  uiLocale: string;
  format?: 'plain' | 'html';
}

export interface AIComposePolishInput {
  text: string;
  uiLocale: string;
  format?: 'plain' | 'html';
}

export interface AIComposeTextResponse {
  text: string;
}

export type SummaryState = 'idle' | 'running' | 'ready';

export type SummaryErrorCode = 'timeout' | 'upstream' | 'invalid_response' | 'unavailable' | 'invalid';

export interface SummaryResult {
  text: string;
  model: string;
  updatedAt: string;
}

export interface SummaryStateResponse {
  state: SummaryState;
  available: boolean;
  summary?: SummaryResult;
  startedAt?: string;
  error?: SummaryErrorCode | string;
}

export interface SummarizeInput {
  force?: boolean;
  uiLocale?: string;
}
