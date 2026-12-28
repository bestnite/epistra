#!/usr/bin/env node
// Local mock server for the Mail SPA. Standard library only.
// Serves the built `dist/` SPA (Vite `pnpm build`) plus a stateful in-memory
// API fixture so every screen can be exercised without the real backend.
// Control endpoints:
//   POST /__mock/mode/{auth|login|setup|recovery}   switch auth/setup fixture
//   POST /__mock/reset                              reset mutable fixtures
//   GET  /__mock/state                              inspect current mode

import http from 'node:http';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const WEB_ROOT = path.resolve(__dirname, '..');
const DIST_DIR = path.join(WEB_ROOT, 'dist');
const PORT = Number(process.env.MOCK_PORT || 8787);
const HOST = process.env.MOCK_HOST || '127.0.0.1';

const PNG_1X1 = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+/p9sAAAAASUVORK5CYII=', 'base64');

function iso(offsetMs = 0) { return new Date(Date.now() + offsetMs).toISOString(); }
function clone(v) { return JSON.parse(JSON.stringify(v)); }
function uid(prefix) { return `${prefix}-${Math.random().toString(36).slice(2, 10)}`; }

// ---------------------------------------------------------------- fixtures
let mode = 'auth';
let sessionAuth = true;
let setupComplete = true;
let setupUnlocked = false;
let setupCsrf = '';
let workersPaused = false;
let pendingListener = null;
let listenerDeadline = '';
let instanceDataDir = '/var/lib/mail';
let instancePublicUrl = 'https://mail.example.test';
let instanceAllowlist = [{ service: 'ntfy', host: 'ntfy.example.com', port: 443 }];
let instanceListener = { host: '127.0.0.1', port: PORT };
const defaultAIConfig = {
  provider: 'openai',
  baseUrl: '',
  model: '',
  thinking: 'default',
  systemPrompt: 'Summarize the message in {{language}}.',
  composePrompt: 'Write the email body in {{language}}.',
  polishPrompt: 'Correct spelling and grammar without changing the meaning.',
  apiKeyConfigured: false
};
let aiConfig = { ...defaultAIConfig };
const uiLocales = ['zh-CN', 'zh-TW', 'en', 'ja', 'ko', 'es', 'fr', 'de', 'pt-BR', 'ru'];
const aiSummaries = new Map();

const providerState = {
  gmail: { configured: true, clientId: 'demo-gmail-client-id', hasSecret: true, callbackUrl: 'https://mail.example.test/api/oauth/callback/gmail' },
  graph: { configured: false, clientId: '', hasSecret: false, callbackUrl: 'https://mail.example.test/api/oauth/callback/outlook' }
};

function makeFolders(mbId, counts) {
  const defs = [
    ['inbox', '收件箱', 'inbox', counts.inbox, counts.inboxKnown],
    ['sent', '已发送', 'sent', 0, true],
    ['drafts', '草稿箱', 'drafts', 1, true],
    ['archive', '归档', 'archive', 0, true],
    ['junk', '垃圾邮件', 'junk', 0, true],
    ['trash', '废纸篓', 'trash', 0, true]
  ];
  return defs.map(([key, name, role, unread, known], i) => ({
    id: `${mbId}-${key}`,
    mailboxId: mbId,
    providerId: key === 'inbox' ? 'INBOX' : key.charAt(0).toUpperCase() + key.slice(1),
    name,
    role,
    unreadCount: unread,
    totalCount: role === 'inbox' ? 12 : 3,
    countsKnown: known,
    sortOrder: i + 1,
    updatedAt: iso(-60000)
  }));
}

function makeMailboxes() {
  return [
    {
      id: 'mb-personal', name: '个人邮箱', provider: 'imap', email: 'me@example.com',
      displayName: '林晓', sortOrder: 1, state: 'active', hasCredential: true,
      lastSuccessAt: iso(-4 * 60000), nextRunAt: iso(60 * 1000), possibleGap: false,
      folders: makeFolders('mb-personal', { inbox: 4, inboxKnown: true }),
      config: {
        sentPolicy: 'append', sentFolderId: 'Sent',
        folderMapping: { inbox: 'INBOX', sent: 'Sent', drafts: 'Drafts', archive: 'Archive', junk: 'Junk', trash: 'Trash' },
        imap: { host: 'imap.example.com', port: 993, tlsMode: 'tls', username: 'me@example.com' },
        smtp: { host: 'smtp.example.com', port: 465, tlsMode: 'tls', username: 'me@example.com' }
      },
      hasPassword: true,
      createdAt: iso(-86400000 * 30)
    },
    {
      id: 'mb-work', name: '工作邮箱', provider: 'gmail', email: 'lin@studio.example',
      displayName: 'Lin Xiao', sortOrder: 2, state: 'active', hasCredential: true,
      lastSuccessAt: iso(-11 * 60000), nextRunAt: iso(2 * 60000), possibleGap: true,
      gapNote: '同步游标重置，更早的邮件可能需要通过服务商搜索获取。',
      initialSync: true,
      folders: makeFolders('mb-work', { inbox: 2, inboxKnown: false }),
      config: { sentPolicy: 'provider', sentFolderId: 'Sent' },
      createdAt: iso(-86400000 * 12)
    }
  ];
}

function makeMessages() {
  const now = Date.now();
  const base = [
    { id: 'msg-1', mailboxId: 'mb-personal', folder: 'inbox', subject: '欢迎使用本地邮件', fromName: '邮箱团队', fromAddress: 'team@mail.example', unread: true, flagged: false, snippet: '你的本地邮箱已经完成初始同步，所有邮件与附件都保存在自己的存储中。', receivedAt: iso(-18 * 60000) },
    { id: 'msg-2', mailboxId: 'mb-personal', folder: 'inbox', subject: 'GitHub 安全提醒：新设备登录', fromName: 'GitHub', fromAddress: 'notifications@github.com', unread: true, flagged: true, snippet: '我们检测到你的账户在新设备上登录。如果这是你本人操作，无需进一步处理。', receivedAt: iso(-46 * 60000), hasAttachments: true, listId: 'github.notifications' },
    { id: 'msg-3', mailboxId: 'mb-personal', folder: 'inbox', subject: '本周项目进度与下周计划', fromName: '林晓', fromAddress: 'lin@studio.example', unread: false, flagged: false, snippet: '本周完成了编辑器与阅读器的联调，下周重点处理通知路由与导入导出。', receivedAt: iso(-2 * 3600000), hasAttachments: true },
    { id: 'msg-4', mailboxId: 'mb-personal', folder: 'inbox', subject: '【发票】12 月服务费已开具', fromName: '财务部', fromAddress: 'billing@vendor.example', unread: false, flagged: false, snippet: '您的 12 月服务费发票已开具，可在附件中查看 PDF 文件。', receivedAt: iso(-5 * 3600000), hasAttachments: true },
    { id: 'msg-5', mailboxId: 'mb-personal', folder: 'inbox', subject: '限时优惠：年末清仓 5 折起', fromName: 'Deals', fromAddress: 'promo@deals.example', unread: true, flagged: false, junk: true, snippet: '仅限本周！精选好物低至五折，点击链接立即查看。', receivedAt: iso(-8 * 3600000) },
    { id: 'msg-6', mailboxId: 'mb-personal', folder: 'inbox', subject: '账户安全：请立即验证身份', fromName: 'PayPal 安全中心', fromAddress: 'security@paypa1-login.example', unread: true, flagged: false, phishing: true, snippet: '您的账户存在异常登录，请在 24 小时内点击链接完成验证。', receivedAt: iso(-11 * 3600000) },
    { id: 'msg-7', mailboxId: 'mb-personal', folder: 'inbox', subject: '回复：设计评审意见', fromName: '陈默', fromAddress: 'chen@design.example', unread: false, flagged: false, snippet: '同意第二版方案，细节我们周三会上再确认。', receivedAt: iso(-1 * 86400000) },
    { id: 'msg-8', mailboxId: 'mb-personal', folder: 'inbox', subject: '招聘信息：高级前端工程师', fromName: 'HR', fromAddress: 'jobs@recruit.example', unread: false, flagged: false, snippet: '看到你的资料很匹配，方便聊聊新的机会吗？', receivedAt: iso(-2 * 86400000) },
    { id: 'msg-9', mailboxId: 'mb-personal', folder: 'inbox', subject: '会议邀请：周三 10:00 产品评审', fromName: 'Calendar', fromAddress: 'calendar@example.com', unread: false, flagged: false, snippet: '议程包含编辑器体验、通知路由和移动端适配。', receivedAt: iso(-3 * 86400000), hasAttachments: true },
    { id: 'msg-10', mailboxId: 'mb-personal', folder: 'inbox', subject: '2025 年度总结归档', fromName: '行政部', fromAddress: 'admin@example.com', unread: false, flagged: false, snippet: '年度总结已归档，请查阅。', receivedAt: iso(-9 * 86400000) },
    { id: 'msg-11', mailboxId: 'mb-personal', folder: 'archive', subject: '2025 账单归档', fromName: '财务部', fromAddress: 'billing@vendor.example', unread: false, flagged: false, snippet: '归档的年度账单记录。', receivedAt: iso(-40 * 86400000) },
    { id: 'msg-12', mailboxId: 'mb-personal', folder: 'sent', subject: 'Re: 部署计划', fromName: '林晓', fromAddress: 'me@example.com', unread: false, flagged: false, snippet: '部署窗口定在周四晚上 10 点。', receivedAt: iso(-2 * 86400000) },
    { id: 'msg-13', mailboxId: 'mb-work', folder: 'inbox', subject: '生产环境告警已恢复', fromName: 'Ops Alerts', fromAddress: 'alerts@ops.example', unread: true, flagged: false, snippet: '告警已恢复，服务指标回到正常范围。请查看事件时间线。', receivedAt: iso(-25 * 60000), listId: 'ops.example.com' },
    { id: 'msg-14', mailboxId: 'mb-work', folder: 'inbox', subject: '客户合同续签提醒', fromName: '销售部', fromAddress: 'sales@partner.example', unread: false, flagged: true, snippet: '合同将于下月到期，请确认续签条款与报价。', receivedAt: iso(-4 * 3600000), hasAttachments: true },
    { id: 'msg-15', mailboxId: 'mb-work', folder: 'inbox', subject: 'Weekly digest: product updates', fromName: 'Digest', fromAddress: 'digest@updates.example', unread: false, flagged: false, snippet: 'This week: new editor, better search, and faster sync.', receivedAt: iso(-1 * 86400000), listId: 'updates.example.com' },
    { id: 'msg-16', mailboxId: 'mb-work', folder: 'sent', subject: 'Re: 部署计划', fromName: 'Lin Xiao', fromAddress: 'lin@studio.example', unread: false, flagged: false, snippet: 'Sounds good, thanks!', receivedAt: iso(-3 * 86400000) }
  ];
  return base.map((m, i) => {
    const mb = m.mailboxId === 'mb-work' ? { name: '工作邮箱', email: 'lin@studio.example' } : { name: '个人邮箱', email: 'me@example.com' };
    const folderId = `${m.mailboxId}-${m.folder === 'drafts' ? 'drafts' : m.folder}`;
    return {
      ...m,
      providerId: `prov-${m.id}`,
      threadId: `thread-${Math.ceil((i + 1) / 2)}`,
      threadKey: `p:thread-${Math.ceil((i + 1) / 2)}`,
      folderIds: [folderId],
      mailboxName: mb.name,
      mailboxEmail: mb.email,
      to: [{ name: mb.name === '工作邮箱' ? 'Lin Xiao' : '林晓', email: mb.email }],
      cc: m.id === 'msg-2' ? [{ name: '安全团队', email: 'security@example.com' }] : [],
      replyTo: m.id === 'msg-4' ? 'ap@vendor.example' : undefined,
      junk: Boolean(m.junk), phishing: Boolean(m.phishing),
      hasAttachments: Boolean(m.hasAttachments),
      cachedAt: iso(-60000),
      dateHeader: new Date(m.receivedAt).toUTCString(),
      readReceipt: m.id === 'msg-2'
    };
  });
}

function initialState() {
  return {
    mailboxes: makeMailboxes(),
    messages: makeMessages(),
    drafts: new Map(),
    uploads: new Map(),
    messagesCacheCleared: 0,
    unsubscribeActions: new Map(),
    unsubscribeAttempts: new Map(),
    receiptSent: new Map(),
    sendAttempts: new Map(),
    attemptsByKey: new Map(),
    mcpTokens: [],
    exports: [],
    privacy: {
      global: [
        { type: 'sender_domain', value: 'trusted.example', decision: 'allow' },
        { type: 'resource_origin', value: 'https://images.example.com', decision: 'allow' },
        { type: 'sender', value: 'newsletter@blocked.example', decision: 'block' }
      ],
      mailbox: {
        'mb-work': [{ type: 'sender_domain', value: 'cdn.partner.example', decision: 'allow' }]
      }
    },
    rules: [
      { id: 'rule-1', enabled: true, mailboxId: '', matchFromAddresses: [], matchFromDomains: ['github.com'], matchListIds: [], matchSubjectContains: [], action: 'notify', destinationIds: ['dest-ntfy'], position: 1 },
      { id: 'rule-2', enabled: true, mailboxId: 'mb-work', matchFromAddresses: [], matchFromDomains: [], matchListIds: ['ops.example.com'], matchSubjectContains: [], action: 'mute', destinationIds: [], position: 2 },
      { id: 'rule-3', enabled: false, mailboxId: 'mb-personal', matchFromAddresses: [], matchFromDomains: [], matchListIds: [], matchSubjectContains: ['发票'], action: 'notify', destinationIds: ['dest-hook'], position: 3 }
    ],
    destinations: [
      { id: 'dest-ntfy', name: '手机 ntfy 提醒', kind: 'ntfy', enabled: true, privacyMax: 'mailbox', endpoint: 'https://ntfy.sh', endpointHost: 'ntfy.sh', topic: 'mail-demo-7x2k', priority: 3, titleFormat: '{mailbox} · {subject}', clickLink: false, hasToken: true, token: 'tk_mock_secret_123', hasSecret: false },
      { id: 'dest-hook', name: '工作 Webhook', kind: 'webhook', enabled: true, privacyMax: 'generic', endpoint: 'https://hooks.example.com/mail', endpointHost: 'hooks.example.com', hasSecret: true, secret: 'whsec_mock_secret_456', header: 'X-Mail-Signature', hasToken: false, titleFormat: '{subject}', clickLink: true }
    ],
    jobs: [
      { id: 'job-1', destinationId: 'dest-hook', destinationName: '工作 Webhook', mailboxId: 'mb-work', mailboxName: '工作邮箱', messageId: 'msg-13', status: 'failed', attempts: 3, maxAttempts: 3, lastHttpStatus: 502, lastError: 'upstream returned 502 Bad Gateway', nextAttemptAt: null, createdAt: iso(-3600000), updatedAt: iso(-1800000) },
      { id: 'job-2', destinationId: 'dest-ntfy', destinationName: '手机 ntfy 提醒', mailboxId: 'mb-work', mailboxName: '工作邮箱', messageId: 'msg-14', status: 'pending', attempts: 1, maxAttempts: 3, nextAttemptAt: iso(5 * 60000), createdAt: iso(-1200000), updatedAt: iso(-600000) },
      { id: 'job-3', destinationId: 'dest-ntfy', destinationName: '手机 ntfy 提醒', mailboxId: 'mb-personal', mailboxName: '个人邮箱', messageId: 'msg-2', status: 'sent', attempts: 1, maxAttempts: 3, createdAt: iso(-7200000), updatedAt: iso(-7100000) }
    ]
  };
}

let state = initialState();
let globalOverrides = {};
let mailboxOverrides = {};

// ---------------------------------------------------------------- settings registry
function sdef(key, section, kind, def, scopes = ['global', 'mailbox'], extra = {}) {
  return { key, section, kind, default: def, scopes, labelKey: `settings.${key}.label`, descriptionKey: `settings.${key}.description`, activation: 'immediate', ...extra };
}
const EMPTY_SIG = { html: '', text: '', inlineUploadIds: [] };
const REGISTRY = [
  sdef('appearance.language', 'appearance', 'string', 'zh-CN', undefined, { enum: ['zh-CN', 'zh-TW', 'en', 'ja', 'ko', 'es', 'fr', 'de', 'pt-BR', 'ru'] }),
  sdef('appearance.theme', 'appearance', 'string', 'system', undefined, { enum: ['system', 'light', 'dark'] }),
  sdef('appearance.density', 'appearance', 'string', 'comfortable', undefined, { enum: ['comfortable', 'compact'] }),
  sdef('appearance.layout', 'appearance', 'string', 'auto', undefined, { enum: ['auto', 'split', 'single'] }),
  sdef('appearance.pageSize', 'appearance', 'int', 50, undefined, { min: 10, max: 200, unit: 'rows' }),
  sdef('appearance.dateFormat', 'appearance', 'string', 'yyyy-MM-dd HH:mm', undefined, { enum: ['yyyy-MM-dd HH:mm', 'MMM d, yyyy HH:mm', 'dd/MM/yyyy HH:mm'] }),
  sdef('appearance.relativeDates', 'appearance', 'bool', true),
  sdef('appearance.timeZone', 'appearance', 'string', ''),
  sdef('sync.intervalMinutes', 'sync', 'int', 5, undefined, { min: 1, max: 1440, unit: 'minutes' }),
  sdef('sync.headerIndexMinutes', 'sync', 'int', 30, undefined, { min: 5, max: 1440, unit: 'minutes' }),
  sdef('sync.scanOverlapMinutes', 'sync', 'int', 5, undefined, { min: 0, max: 60, unit: 'minutes', advanced: true }),
  sdef('sync.reconcileIntervalMinutes', 'sync', 'int', 60, undefined, { min: 5, max: 1440, unit: 'minutes', advanced: true }),
  sdef('reading.mode', 'reading', 'string', 'sanitized', undefined, { enum: ['sanitized', 'simplified', 'text'] }),
  sdef('reading.markReadDelaySeconds', 'reading', 'int', 2, undefined, { min: 0, max: 120, unit: 'seconds' }),
  sdef('reading.markReadPolicy', 'reading', 'string', 'delay', undefined, { enum: ['delay', 'manual'] }),
  sdef('privacy.remoteDefault', 'privacy', 'string', 'block', undefined, { enum: ['block', 'allow'] }),
  sdef('privacy.warnSuspiciousLinks', 'privacy', 'bool', true),
  sdef('privacy.askBeforeExternalLinks', 'privacy', 'bool', false),
  sdef('privacy.receiptPolicy', 'privacy', 'string', 'never', undefined, { enum: ['never', 'ask'] }),
  sdef('privacy.exceptions', 'privacy', 'exceptions', { global: [], byMailbox: {} }),
  sdef('reader.showUnsubscribe', 'reader', 'bool', true),
  sdef('reader.showCodeCopy', 'reader', 'bool', true),
  sdef('reader.showSenderActions', 'reader', 'bool', true),
  sdef('reader.showSummaryAction', 'reader', 'bool', true),
  sdef('reader.oneClickUnsubscribe', 'reader', 'bool', true),
  sdef('reader.codeDetection', 'reader', 'bool', true),
  sdef('compose.mode', 'compose', 'string', 'rich', undefined, { enum: ['rich', 'plain'] }),
  sdef('compose.quoteReplies', 'compose', 'bool', true),
  sdef('compose.autosaveDelaySeconds', 'compose', 'int', 2, ['global'], { min: 0, max: 30, unit: 'seconds' }),
  sdef('compose.signature', 'compose', 'signature', { html: '<p>祝好，<br><strong>林晓</strong></p>', text: '祝好，\n林晓', inlineUploadIds: [] }, undefined, { multiline: true }),
  sdef('compose.defaultMailboxId', 'compose', 'string', '', ['global']),
  sdef('notifications.enabled', 'notifications', 'bool', false, undefined, { activation: 'reload' }),
  sdef('notifications.unreadOnly', 'notifications', 'bool', true),
  sdef('notifications.fallbackDestinationIds', 'notifications', 'string_list', []),
  sdef('notifications.catchUpHours', 'notifications', 'int', 24, undefined, { min: 1, max: 168, unit: 'hours' }),
  sdef('limits.maxConcurrentRequests', 'limits', 'int', 4, ['global'], { min: 1, max: 64, unit: 'requests' }),
  sdef('limits.maxPerHost', 'limits', 'int', 2, ['global'], { min: 1, max: 16, unit: 'requests' }),
  sdef('limits.requestTimeoutSeconds', 'limits', 'int', 20, ['global'], { min: 1, max: 120, unit: 'seconds' }),
  sdef('limits.uploadBudgetMB', 'limits', 'int', 25, ['global'], { min: 1, max: 200, unit: 'MB' }),
  sdef('limits.retryBudget', 'limits', 'int', 3, ['global'], { min: 0, max: 10, unit: 'retries' }),
  sdef('limits.historyRetentionDays', 'limits', 'int', 90, ['global'], { min: 1, max: 365, unit: 'days' }),
  sdef('security.sessionLifetimeHours', 'security', 'int', 168, ['global'], { min: 1, max: 720, unit: 'hours' }),
  sdef('security.requireReauthForSensitive', 'security', 'bool', true, ['global'])
];
const DEF_BY_KEY = Object.fromEntries(REGISTRY.map((d) => [d.key, d]));

function mailboxKnown(id) { return state.mailboxes.some((m) => m.id === id); }

function resolvedMap(mailboxId) {
  const g = globalOverrides;
  const m = mailboxId ? (mailboxOverrides[mailboxId] || {}) : {};
  const items = {};
  const definitions = [];
  for (const def of REGISTRY) {
    const hasG = Object.prototype.hasOwnProperty.call(g, def.key);
    const hasM = mailboxId && def.scopes.includes('mailbox') && Object.prototype.hasOwnProperty.call(m, def.key);
    const value = hasM ? m[def.key] : hasG ? g[def.key] : def.default;
    const source = hasM ? 'mailbox' : hasG ? 'global' : 'default';
    const item = { key: def.key, value, source, default: def.default };
    if (hasG) item.global = g[def.key];
    if (hasM) item.mailbox = m[def.key];
    items[def.key] = item;
    definitions.push({ ...def, value, source });
  }
  return {
    mailboxId: mailboxId || undefined,
    definitions,
    snapshot: { mailboxId: mailboxId || undefined, items },
    overrides: {
      global: clone(g),
      mailbox: mailboxId ? clone(mailboxOverrides[mailboxId] || {}) : {}
    }
  };
}

function settingsValue(mailboxId, key) {
  return resolvedMap(mailboxId || undefined).snapshot.items[key]?.value;
}

function readerSettings(mailboxId) {
  const { items } = resolvedMap(mailboxId).snapshot;
  const get = (key, fallback) => items[key]?.value ?? fallback;
  return {
    showUnsub: get('reader.showUnsubscribe', true), showCode: get('reader.showCodeCopy', true),
    showSender: get('reader.showSenderActions', true), showSummaryAction: get('reader.showSummaryAction', true),
    oneClick: get('reader.oneClickUnsubscribe', true),
    codeDetect: get('reader.codeDetection', true), markReadPolicy: get('reading.markReadPolicy', 'delay'),
    markReadDelay: get('reading.markReadDelaySeconds', 2), askExternal: get('privacy.askBeforeExternalLinks', false),
    warnLinks: get('privacy.warnSuspiciousLinks', true), receiptPolicy: get('privacy.receiptPolicy', 'never'),
    dateFormat: get('appearance.dateFormat', 'yyyy-MM-dd HH:mm'), relativeDates: get('appearance.relativeDates', true),
    timeZone: get('appearance.timeZone', '')
  };
}

const liveClients = new Set();
function emitLive(event) {
  for (const res of liveClients) res.write(`data: ${JSON.stringify(event)}\n\n`);
}

function editableDrafts(mailboxId) {
  return [...state.drafts.values()].filter((d) => d.status === 'draft' && (!mailboxId || d.mailboxId === mailboxId));
}

// ---------------------------------------------------------------- helpers
function send(res, status, data, headers = {}) {
  if (res.writableEnded) return;
  const body = data === undefined ? '' : Buffer.isBuffer(data) ? data : JSON.stringify(data);
  res.writeHead(status, {
    'Cache-Control': 'no-store',
    ...(Buffer.isBuffer(data) ? {} : { 'Content-Type': 'application/json; charset=utf-8' }),
    ...headers
  });
  res.end(body);
}
function sendError(res, status, title, detail = '', extra = {}) {
  send(res, status, { status, title, detail, ...extra });
}
async function readBody(req) {
  const chunks = [];
  for await (const c of req) chunks.push(c);
  const buf = Buffer.concat(chunks);
  const ct = req.headers['content-type'] || '';
  if (ct.includes('application/json')) {
    if (!buf.length) return null;
    try { return JSON.parse(buf.toString('utf8')); } catch { return null; }
  }
  return buf;
}

function fieldsFromMultipart(buf, contentType) {
  const m = /boundary=(?:"([^"]+)"|([^;]+))/i.exec(contentType || '');
  if (!m) return { fields: {}, file: null };
  const boundary = `--${m[1] || m[2]}`;
  const raw = buf.toString('latin1');
  const parts = raw.split(boundary).slice(1, -1);
  const fields = {};
  let file = null;
  for (const part of parts) {
    const idx = part.indexOf('\r\n\r\n');
    if (idx < 0) continue;
    const head = part.slice(0, idx);
    let data = part.slice(idx + 4);
    if (data.endsWith('\r\n')) data = data.slice(0, -2);
    const nameM = /name="([^"]+)"/.exec(head);
    const fileM = /filename="([^"]*)"/.exec(head);
    const ctM = /Content-Type:\s*([^\r\n]+)/i.exec(head);
    if (!nameM) continue;
    if (fileM) file = { field: nameM[1], filename: fileM[1] || 'file.bin', contentType: (ctM?.[1] || 'application/octet-stream').trim(), buffer: Buffer.from(data, 'latin1') };
    else fields[nameM[1]] = data;
  }
  return { fields, file };
}

function publicDest(d) {
  const { token, secret, header, ...rest } = d;
  return { ...rest, hasToken: Boolean(token), hasSecret: Boolean(secret) };
}
function publicMailbox(m) {
  return {
    ...clone(m),
    config: clone(m.config || {}),
    folders: m.folders ? clone(m.folders) : undefined
  };
}
function publicExceptions(mailboxId) {
  const withScope = (list, scope) => list.map((e) => ({ ...e, scope, effectiveScope: scope }));
  const global = withScope(state.privacy.global, 'global');
  const mailbox = mailboxId ? withScope(state.privacy.mailbox[mailboxId] || [], 'mailbox') : [];
  const all = [...global, ...mailbox].map((e) => ({ ...e, mailboxId: e.scope === 'mailbox' ? mailboxId : undefined }));
  return { exceptions: all, global, mailbox, effective: all };
}
function mailboxView(id) { return state.mailboxes.find((m) => m.id === id); }
function msgRow(m) {
  const { folder, readReceipt, ...row } = m;
  return clone(row);
}
function mockTextMatch(value, needle, op) {
  const v = String(value || '').toLowerCase();
  const n = String(needle || '').toLowerCase();
  const positive = op === 'equals' ? v === n : op === 'begins_with' ? v.startsWith(n) : op === 'ends_with' ? v.endsWith(n) : v.includes(n);
  return op.startsWith('not_') ? !positive : positive;
}
function mockCondition(cond) {
  const value = String(cond.value || '');
  switch (cond.field) {
    case 'subject': return (m) => mockTextMatch(m.subject, value, cond.op);
    case 'from': return (m) => mockTextMatch(m.fromAddress || '', value, cond.op);
    case 'to': return (m) => mockTextMatch((m.to || []).map((a) => `${a.name || ''} ${a.email || ''}`).join(' '), value, cond.op);
    case 'cc': return (m) => mockTextMatch((m.cc || []).map((a) => `${a.name || ''} ${a.email || ''}`).join(' '), value, cond.op);
    case 'date': {
      const day = new Date(`${value}T00:00:00Z`).getTime();
      return (m) => cond.op === 'before' ? new Date(m.receivedAt).getTime() < day : new Date(m.receivedAt).getTime() >= day + 86400000;
    }
    case 'size': {
      const size = Number(value);
      return (m) => cond.op === 'larger' ? Number(m.size || 0) > size : Number(m.size || 0) < size;
    }
    case 'unread': return (m) => cond.op === 'is' ? Boolean(m.unread) : !m.unread;
    case 'flagged': return (m) => cond.op === 'is' ? Boolean(m.flagged) : !m.flagged;
    case 'attachment': return (m) => cond.op === 'is' ? Boolean(m.hasAttachments) : !m.hasAttachments;
    case 'body': return () => true;
    default: return () => true;
  }
}
function applyMockConditions(rows, conditions, matchAny) {
  if (!Array.isArray(conditions) || !conditions.length) return rows;
  const matchers = conditions.map(mockCondition);
  return rows.filter((m) => matchAny ? matchers.some((fn) => fn(m)) : matchers.every((fn) => fn(m)));
}
function publicDraft(d) {
  return clone(d);
}
function applyMockSignature(mailboxId, mode, bodyHtml, bodyText) {
  const sig = settingsValue(mailboxId, 'compose.signature') || {};
  const inline = Array.isArray(sig.inlineUploadIds) ? [...sig.inlineUploadIds] : [];
  if (mode === 'plain') {
    const text = typeof sig.text === 'string' && sig.text.trim()
      ? sig.text.replace(/\n+$/, '')
      : stripHtml(sig.html || '').trim();
    if (!text) return { bodyHtml, bodyText, inlineUploadIds: [], signatureAuto: false };
    return {
      bodyHtml,
      bodyText: bodyText ? `${bodyText.replace(/\n+$/, '')}\n\n${text}` : text,
      inlineUploadIds: [],
      signatureAuto: true
    };
  }
  const html = typeof sig.html === 'string' && sig.html.trim()
    ? sig.html
    : (sig.text ? `<p>${escapeHtml(sig.text)}</p>` : '');
  if (!html.trim()) return { bodyHtml, bodyText, inlineUploadIds: [], signatureAuto: false };
  const wrapped = `<div data-mail-signature="auto" class="mail-signature-block">${html}</div>`;
  return {
    bodyHtml: bodyHtml ? `${bodyHtml.replace(/\n+$/, '')}\n${wrapped}` : wrapped,
    bodyText,
    inlineUploadIds: inline,
    signatureAuto: true
  };
}
function uploadsForDraft(draftId) {
  return [...state.uploads.values()].filter((u) => u.draftId === draftId).map((u) => { const { data, ...meta } = u; return meta; });
}
function checkDraftBody(d, input) { Object.assign(d, input); }
function escapeHtml(s) { return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;'); }
function stripHtml(html) {
  let text = String(html || '')
    .replace(/<br\s*\/?>/gi, '\n')
    .replace(/<\/(p|div|li|h[1-6])>/gi, '\n');
  let previous;
  do {
    previous = text;
    text = text.replace(/<[^>]+>/g, '');
  } while (text !== previous);
  return text
    .replace(/&nbsp;/g, ' ')
    .replace(/&lt;/g, '<').replace(/&gt;/g, '>').replace(/&amp;/g, '&')
    .replace(/\n{3,}/g, '\n\n').trim();
}

function buildDetail(id) {
  const m = state.messages.find((x) => x.id === id);
  if (!m) return null;
  const isP2 = m.id === 'msg-2';
  const isP13 = m.id === 'msg-13';
  const isRich = isP2 || isP13 || m.id === 'msg-1' || m.id === 'msg-3';
  const quote = `<p>你好，</p><p>${escapeHtml(m.snippet || '')}</p><p>请查看下面的详细信息，如有问题随时回复。</p>`;
  const html = isRich
    ? `<article><h2>${escapeHtml(m.subject)}</h2>${m.id === 'msg-2' ? '<p>我们检测到你的账户在 <strong>新设备</strong> 上登录。如果这是你本人操作，无需进一步处理。</p><p><a href="https://github.com/settings/sessions">查看活动会话</a> 或 <a href="http://192.168.10.24/verify">验证身份</a>。</p><p>本次登录验证码：<code>482913</code></p><ul><li>设备：Linux · Chromium</li><li>位置：上海</li></ul><img data-mail-image-id="1" alt="GitHub 安全插图" data-origin="https://cdn.example.com"><p>GitHub Security · 请勿回复此邮件</p></article>' : `<article>${quote}<p>本周完成：</p><ul><li>编辑器与阅读器联调</li><li>移动端布局适配</li><li>搜索与过滤</li></ul><blockquote>注意：下周初完成通知路由与导入导出。</blockquote>${isP13 ? '<p>时间线：<a href="https://status.ops.example/incidents/42">status.ops.example/incidents/42</a></p>' : ''}<p>祝好，<br><strong>林晓</strong></p></article>`}`
    : '';
  const plainText = html ? stripHtml(html) : `${m.snippet}\n\n${m.id === 'msg-4' ? '发票金额：¥1,280.00\n发票编号：INV-2026-0042' : '这是邮件的纯文本版本。'}\n\n--\n林晓`;
  const attachments = m.hasAttachments
    ? [
        { partId: 'att-1', filename: m.id === 'msg-4' ? '发票-2026-0042.pdf' : m.id === 'msg-2' ? 'security-report.pdf' : '项目计划.pdf', contentType: 'application/pdf', size: 184320, inline: false },
        { partId: 'att-2', filename: 'logo.png', contentType: 'image/png', size: 4096, inline: true }
      ]
    : [];
  const links = isP2
    ? [
        { id: 'lnk-1', href: 'https://github.com/settings/sessions', text: '查看活动会话', displayHost: 'github.com', actualHost: 'github.com', hostMismatch: false, numericHost: false, suspicious: false, scheme: 'https' },
        { id: 'lnk-2', href: 'http://192.168.10.24/verify', text: '验证身份', displayHost: 'github.com', actualHost: '192.168.10.24', hostMismatch: true, numericHost: true, suspicious: true, scheme: 'http' },
        { id: 'lnk-3', href: 'https://mail.example.test/unsubscribe', text: '管理订阅', displayHost: 'mail.example.test', actualHost: 'mail.example.test', hostMismatch: false, numericHost: false, suspicious: false, scheme: 'https' }
      ]
    : m.id === 'msg-13'
      ? [{ id: 'lnk-4', href: 'https://status.ops.example/incidents/42', text: 'status.ops.example/incidents/42', displayHost: 'status.ops.example', actualHost: 'status.ops.example', hostMismatch: false, numericHost: false, suspicious: false, scheme: 'https' }]
      : [];
  const options = isP2
    ? [
        { method: 'one_click', label: 'One-Click 退订', host: 'lists.github.com', eligible: true },
        { method: 'https', label: '打开退订页面', host: 'github.com', eligible: true },
        { method: 'mailto', label: '发送退订邮件', address: 'unsubscribe@github.com', eligible: true }
      ]
    : isP13
      ? [
          { method: 'one_click', label: 'One-Click 退订', host: 'lists.ops.example', eligible: true },
          { method: 'mailto', label: '发送退订邮件', address: 'unsubscribe@ops.example', eligible: true }
        ]
      : m.id === 'msg-15'
        ? [{ method: 'https', label: '打开退订页面', host: 'updates.example.com', eligible: true }]
        : [];
  const visibleUnsub = opts => opts.length > 0 && m.folder === 'inbox';
  return {
    message: { ...clone(msgRow(m)), cached: true },
    readerSettings: readerSettings(m.mailboxId),
    viewer: {
      selectedMode: m.id === 'msg-4' ? 'sanitized' : 'sanitized',
      modes: html ? ['html', 'simplified', 'text'] : ['simplified', 'text'],
      html,
      simplifiedHtml: html ? html.replace(/<blockquote>[\s\S]*?<\/blockquote>/g, '') : `<p>${escapeHtml(m.snippet)}</p>`,
      plainText,
      remote: {
        blocked: isRich,
        defaultPolicy: 'block',
        sites: isRich
          ? [
              { origin: 'https://cdn.example.com', host: 'cdn.example.com', count: 2, eligible: true, decision: 'block', reasons: ['policy_block'], oneTimeGranted: false },
              { origin: 'https://tracker.ads.example', host: 'tracker.ads.example', count: 1, eligible: false, decision: 'block', reasons: ['sender_unverified'], oneTimeGranted: false }
            ]
          : [],
        images: isRich
          ? [
              { id: 1, origin: 'https://cdn.example.com', blocked: true, reason: 'policy_block' },
              { id: 2, origin: 'https://tracker.ads.example', blocked: true, reason: 'ineligible' }
            ]
          : [],
        eligibility: isRich ? 'sender_unverified' : undefined
      },
      links,
      attachments,
      headers: [
        { name: 'From', value: `${m.fromName || ''} <${m.fromAddress}>` },
        { name: 'To', value: `${m.to.map((a) => a.name ? `${a.name} <${a.email}>` : a.email).join(', ')}` },
        { name: 'Subject', value: m.subject },
        { name: 'Date', value: m.dateHeader || new Date(m.receivedAt).toUTCString() },
        { name: 'Message-ID', value: `<${m.id}@mail.example>` },
        { name: 'List-Unsubscribe', value: m.id === 'msg-2' ? '<mailto:unsubscribe@github.com>, <https://github.com/notifications/unsubscribe>' : m.id === 'msg-13' ? '<https://lists.ops.example/unsub>, <mailto:unsubscribe@ops.example>' : '' },
        { name: 'List-Unsubscribe-Post', value: m.id === 'msg-2' || m.id === 'msg-13' ? 'List-Unsubscribe=One-Click' : '' },
        { name: 'DKIM-Signature', value: 'v=1; a=rsa-sha256; d=github.com; s=mail; bh=…; b=…' },
        { name: 'Authentication-Results', value: isRich ? 'mx.example; spf=pass smtp.mailfrom=github.com; dkim=none' : 'mx.example; spf=pass; dkim=pass header.d=example.com' }
      ],
      shortcuts: {
        unsubscribe: {
          visible: visibleUnsub(options),
          options,
          blockedReason: m.id === 'msg-5' ? 'junk_mail' : undefined,
          listId: m.listId,
          sender: m.fromAddress,
          bodyHint: isP2
        },
        copyCode: isP2 ? { available: true, code: '482913', source: '验证码' } : { available: false },
        receipt: {
          requested: isP2,
          target: isP2 ? 'receipts@example.com' : undefined,
          policy: isP2 ? 'ask' : 'never',
          alreadySent: Boolean(state.receiptSent.get(m.id)),
          suppressedReason: isP2 ? undefined : 'policy_never',
          canSend: isP2 && !state.receiptSent.get(m.id)
        }
      },
      capabilities: {
        provider: m.mailboxId === 'mb-work' ? 'gmail' : 'imap',
        labels: m.mailboxId === 'mb-personal',
        move: true,
        archive: true,
        trash: true,
        junk: true,
        flags: true,
        search: true,
        bodySearch: m.mailboxId === 'mb-personal',
        oneClickUnsubscribe: m.mailboxId === 'mb-personal',
        oneClickReason: m.mailboxId === 'mb-personal' ? undefined : 'provider_unsupported',
        readReceipts: true,
        rawDownload: true,
        maxSendBytes: 26214400
      }
    }
  };
}

// ---------------------------------------------------------------- API handlers
async function handleApi(req, res, url) {
  const p = url.pathname;
  const method = req.method || 'GET';
  const q = url.searchParams;
  const body = ['POST', 'PUT', 'PATCH', 'DELETE'].includes(method) ? await readBody(req) : null;
  const jsonBody = (body && !Buffer.isBuffer(body)) ? body : {};

  // Auth / session / setup / recovery
  if ((p === '/api/session' || p === '/api/auth/session') && method === 'GET') {
    return send(res, 200, sessionAuth
      ? { authenticated: true, csrfToken: 'mock-csrf-token', session: { id: 'sess-current', kind: 'password', expiresAt: iso(86400000), freshUntil: iso(600000) }, user: { name: '林晓' }, needsSetup: false, setupDisabled: true }
      : { authenticated: false, needsSetup: !setupComplete, setupDisabled: setupComplete });
  }
  if (p === '/api/setup/status') {
    return send(res, 200, {
      needsSetup: !setupComplete, setupUnlocked, setupDisabled: setupComplete, hasMasterKey: setupComplete,
      listener: instanceListener, publicBaseUrl: instancePublicUrl, dataDir: instanceDataDir
    });
  }
  if (p === '/api/setup/unlock') {
    if (!jsonBody.code || String(jsonBody.code).length < 3) return sendError(res, 401, 'invalid_code', 'Invalid setup unlock code');
    setupUnlocked = true; setupCsrf = 'mock-setup-csrf';
    return send(res, 200, { csrfToken: setupCsrf, expiresAt: iso(3600000) });
  }
  if (p === '/api/setup/password') {
    if (!jsonBody.password || String(jsonBody.password).length < 12) return sendError(res, 422, 'validation_failed', 'Password too short', { errors: [{ field: 'password', message: 'at least 12 characters' }] });
    return send(res, 200, { ok: true });
  }
  if (p === '/api/setup/validate') {
    return send(res, 200, {
      ok: true,
      checks: [
        { name: 'listener', ok: true, message: `Listener can bind ${jsonBody.listener?.host || '127.0.0.1'}:${jsonBody.listener?.port || PORT}` },
        { name: 'database', ok: true, message: 'Database reachable and schema compatible' },
        { name: 'dataDir', ok: true, message: 'Data directory is writable' }
      ],
      callbacks: { gmail: `${jsonBody.publicBaseUrl || instancePublicUrl}/api/oauth/callback/gmail`, graph: `${jsonBody.publicBaseUrl || instancePublicUrl}/api/oauth/callback/outlook` }
    });
  }
  if (p === '/api/setup/master-key') {
    return send(res, 200, { recoveryCredential: 'rec_mock_7KQ2-9F4D-XM3A-1PLZ', fingerprint: 'SHA256:mock-master-key-fingerprint' });
  }
  if (p === '/api/setup/activate') {
    setupComplete = true; setupUnlocked = false; mode = 'login'; sessionAuth = false;
    return send(res, 200, { ok: true });
  }
  if (p === '/api/auth/login') {
    if (!jsonBody.password) return sendError(res, 401, 'invalid_credentials', 'Password is required');
    sessionAuth = true; mode = 'auth';
    return send(res, 200, { authenticated: true, csrfToken: 'mock-csrf-token', session: { id: 'sess-current', expiresAt: iso(86400000), freshUntil: iso(600000) }, user: { name: '林晓' } });
  }
  if (p === '/api/auth/logout') { sessionAuth = false; return send(res, 200, { ok: true }); }
  if (p === '/api/auth/reauth') {
    if (!jsonBody.password) return sendError(res, 401, 'invalid_password', 'Password is required');
    return send(res, 200, { freshUntil: iso(600000) });
  }
  if (p === '/api/auth/password') {
    if (!jsonBody.currentPassword || !jsonBody.newPassword || String(jsonBody.newPassword).length < 12) return sendError(res, 422, 'validation_failed', 'Invalid password', { errors: [{ field: 'newPassword', message: 'at least 12 characters' }] });
    return send(res, 200, { ok: true });
  }
  if (p === '/api/auth/sessions' && method === 'GET') {
    return send(res, 200, { sessions: [
      { id: 'sess-current', current: true, userAgent: 'Mozilla/5.0 (X11; Linux x86_64) Chromium/143.0', createdAt: iso(-4 * 86400000), lastSeenAt: iso(-60000), expiresAt: iso(7 * 86400000) },
      { id: 'sess-mobile', current: false, userAgent: 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_2) Safari/604.1', createdAt: iso(-2 * 86400000), lastSeenAt: iso(-2 * 3600000), expiresAt: iso(5 * 86400000) }
    ] });
  }
  if (/^\/api\/auth\/sessions\/[^/]+$/.test(p) && method === 'DELETE') return send(res, 200, { ok: true });
  if (p === '/api/mcp/tokens' && method === 'GET') {
    return send(res, 200, { tokens: state.mcpTokens.map((x) => ({ ...x, scopes: [...x.scopes] })) });
  }
  if (p === '/api/mcp/tokens' && method === 'POST') {
    const scopes = Array.isArray(jsonBody.scopes) && jsonBody.scopes.length ? jsonBody.scopes : ['read'];
    const allowed = ['read', 'triage', 'compose', 'send'];
    if (scopes.some((scope) => !allowed.includes(scope))) {
      return sendError(res, 422, 'validation_failed', 'Validation failed', { errors: [{ field: 'scopes', message: 'scope is not supported' }] });
    }
    const raw = `mcp_mock_${Math.random().toString(36).slice(2)}${Math.random().toString(36).slice(2)}`;
    const meta = {
      id: uid('mtok'),
      name: String(jsonBody.name || '').trim() || 'MCP client',
      tokenPrefix: raw.slice(0, 16),
      scopes: allowed.filter((scope) => scopes.includes(scope)),
      createdAt: iso()
    };
    state.mcpTokens.unshift(meta);
    return send(res, 200, { token: raw, mcpToken: meta });
  }
  const mcpTokenMatch = /^\/api\/mcp\/tokens\/([^/]+)$/.exec(p);
  if (mcpTokenMatch && method === 'DELETE') {
    const id = decodeURIComponent(mcpTokenMatch[1]);
    state.mcpTokens = state.mcpTokens.filter((x) => x.id !== id);
    return send(res, 200, { ok: true });
  }
  if (p === '/api/auth/recovery-credential/renew') {
    if (!jsonBody.currentPassword) return sendError(res, 401, 'invalid_password', 'Password required');
    return send(res, 200, { recoveryCredential: 'rec_mock_NEW9-2K7P-LQ4X-8ZVD' });
  }
  if (p === '/api/recovery/unlock') {
    if (!jsonBody.credential) return sendError(res, 401, 'invalid_recovery', 'Recovery credential required');
    return send(res, 200, { csrfToken: 'mock-recovery-csrf' });
  }
  if (p === '/api/recovery/status') {
    return send(res, 200, { database: { sqlitePath: '/var/lib/mail/mail.db' }, healthy: true, message: 'Database is healthy', installationId: 'inst_mock_01' });
  }
  if (p === '/api/recovery/test') return send(res, 200, { ok: true, checks: [{ name: 'connectivity', ok: true, message: 'Database reachable' }] });
  if (p === '/api/recovery/apply') return send(res, 200, { ok: true });

  // Setup state data only for authenticated/mock
  if (p === '/api/events' && method === 'GET') {
    res.writeHead(200, { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-store' });
    res.write(': connected\n\n');
    liveClients.add(res);
    res.on('close', () => liveClients.delete(res));
    return;
  }
  if (p === '/api/connections') {
    if (method === 'GET') return send(res, 200, { providers: clone(providerState), mailboxes: state.mailboxes.map(publicMailbox) });
    return send(res, 200, { ok: true });
  }
  if (p.startsWith('/api/connections/')) {
    const parts = p.split('/');
    const provider = parts[3];
    if (p.endsWith('/authorize')) {
      return send(res, 200, { authorizeUrl: `/settings/connections?connected=${provider}` });
    }
    if (method === 'PUT' && providerState[provider]) {
      providerState[provider].clientId = jsonBody.clientId || providerState[provider].clientId;
      providerState[provider].configured = Boolean(providerState[provider].clientId);
      if (jsonBody.clientSecret) { providerState[provider].hasSecret = true; providerState[provider].secret = jsonBody.clientSecret; }
      return send(res, 200, { provider, configured: providerState[provider].configured, callbackUrl: providerState[provider].callbackUrl });
    }
    if (method === 'DELETE' && providerState[provider]) {
      providerState[provider] = { ...providerState[provider], configured: false, clientId: '', hasSecret: false, secret: '' };
      return send(res, 200, { ok: true });
    }
  }

  if (p === '/api/mailboxes' && method === 'GET') {
    return send(res, 200, state.mailboxes.map(publicMailbox));
  }
  if (p === '/api/mailboxes/discover') {
    const email = String(jsonBody.email || '').trim();
    if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) {
      return sendError(res, 422, 'validation_failed', 'email is invalid');
    }
    const domain = email.split('@').pop().toLowerCase();
    if (domain === 'gmail.com' || domain === 'googlemail.com') {
      return send(res, 200, {
        imap: { host: 'imap.gmail.com', port: 993, tlsMode: 'tls' },
        smtp: { host: 'smtp.gmail.com', port: 465, tlsMode: 'tls' },
        source: 'provider'
      });
    }
    if (domain === 'outlook.com' || domain === 'hotmail.com') {
      return send(res, 200, {
        imap: { host: 'outlook.office365.com', port: 993, tlsMode: 'tls' },
        smtp: { host: 'smtp-mail.outlook.com', port: 587, tlsMode: 'starttls' },
        source: 'provider'
      });
    }
    return send(res, 200, {
      imap: { host: `imap.${domain}`, port: 993, tlsMode: 'tls' },
      smtp: { host: `smtp.${domain}`, port: 465, tlsMode: 'tls' },
      source: 'guess'
    });
  }
  if (p === '/api/mailboxes/test') {
    const imapOk = Boolean(jsonBody.imap?.host && jsonBody.imap?.username && jsonBody.imap?.password);
    const smtpOk = Boolean(jsonBody.smtp?.host && (jsonBody.smtp?.reuseImapCredentials || (jsonBody.smtp?.username && jsonBody.smtp?.password)));
    const folders = imapOk ? [
      { providerId: 'INBOX', name: 'INBOX', role: 'inbox' },
      { providerId: 'Sent Messages', name: 'Sent Messages', role: 'sent' },
      { providerId: 'Drafts', name: 'Drafts', role: 'drafts' },
      { providerId: 'Trash', name: 'Trash', role: 'trash' },
      { providerId: 'Junk', name: 'Junk', role: 'junk' },
      { providerId: 'Archive', name: 'Archive', role: 'archive' }
    ] : [];
    return send(res, 200, {
      imap: { ok: imapOk, error: imapOk ? undefined : 'IMAP authentication failed', folders },
      smtp: { ok: smtpOk, error: smtpOk ? undefined : 'SMTP authentication failed' },
      folders
    });
  }
  if (p === '/api/mailboxes' && method === 'POST') {
    const nb = {
      id: uid('mb'), name: jsonBody.name || '新邮箱', email: jsonBody.email || 'new@example.com',
      displayName: jsonBody.displayName || jsonBody.name || '新邮箱', provider: 'imap', sortOrder: state.mailboxes.length + 1,
      state: 'active', hasCredential: true, lastSuccessAt: undefined, nextRunAt: iso(60000), possibleGap: false,
      initialSync: true, folders: makeFolders('mb-new', { inbox: 0, inboxKnown: true }),
      config: { sentPolicy: jsonBody.sentPolicy || 'server', sentFolderId: jsonBody.sentFolderId, folderMapping: jsonBody.folderMapping || {}, imap: { ...jsonBody.imap, password: undefined }, smtp: { ...jsonBody.smtp, password: undefined } },
      createdAt: iso()
    };
    state.mailboxes.push(nb);
    return send(res, 201, publicMailbox(nb));
  }
  let mbMatch = /^\/api\/mailboxes\/([^/]+)$/.exec(p);
  if (mbMatch) {
    const id = decodeURIComponent(mbMatch[1]);
    const mb = mailboxView(id);
    if (!mb) return sendError(res, 404, 'not_found', 'Mailbox not found');
    if (method === 'GET') return send(res, 200, publicMailbox(mb));
    if (method === 'PATCH') {
      if (jsonBody.name !== undefined) mb.name = jsonBody.name;
      if (jsonBody.displayName !== undefined) mb.displayName = jsonBody.displayName;
      if (jsonBody.sortOrder !== undefined) mb.sortOrder = Number(jsonBody.sortOrder);
      mb.updatedAt = iso();
      mb.config = mb.config || {};
      if (jsonBody.sentPolicy !== undefined) mb.config.sentPolicy = jsonBody.sentPolicy;
      if (jsonBody.sentFolderId !== undefined) mb.config.sentFolderId = jsonBody.sentFolderId;
      if (jsonBody.folderMapping !== undefined) mb.config.folderMapping = jsonBody.folderMapping;
      return send(res, 200, publicMailbox(mb));
    }
    if (method === 'DELETE') {
      const force = q.get('force') === '1' || q.get('force') === 'true' || q.get('discard') === '1' || q.get('discard') === 'true';
      if (id === 'mb-work' && !force) {
        return sendError(res, 409, 'mailbox_busy', 'Mailbox has unresolved send attempts or local drafts', { unresolvedAttempts: 1, draftCount: 1 });
      }
      state.mailboxes = state.mailboxes.filter((m) => m.id !== id);
      state.messages = state.messages.filter((m) => m.mailboxId !== id);
      return send(res, 200, { ok: true });
    }
  }
  mbMatch = /^\/api\/mailboxes\/([^/]+)\/(folders|pause|resume|reconnect|clear-cache|refresh|sync)$/.exec(p);
  if (mbMatch) {
    const id = decodeURIComponent(mbMatch[1]);
    const action = mbMatch[2];
    const mb = mailboxView(id);
    if (!mb) return sendError(res, 404, 'not_found', 'Mailbox not found');
    if (action === 'folders') return send(res, 200, { folders: mb.folders || [], countsKnown: true });
    if (action === 'pause') { mb.state = 'paused'; return send(res, 200, { ok: true }); }
    if (action === 'resume') { mb.state = 'active'; return send(res, 200, { ok: true }); }
    if (action === 'reconnect') {
      if (mb.provider === 'gmail' || mb.provider === 'graph') return send(res, 200, { authorizeUrl: `/settings/connections?connected=${mb.provider}` });
      return send(res, 200, { ok: true });
    }
    if (action === 'clear-cache') { return send(res, 200, { cleared: 14, ok: true }); }
    if (action === 'refresh') {
      mb.lastSuccessAt = iso();
      mb.initialSync = false;
      emitLive({ kind: 'mailbox-changed', mailboxId: id, reason: 'sync-finished' });
      return send(res, 200, { started: true });
    }
    if (action === 'sync') return send(res, 200, { mailboxId: id, states: [{ folderId: `${id}-inbox`, status: 'idle', lastSyncAt: mb.lastSuccessAt }], paused: mb.state === 'paused', possibleGap: Boolean(mb.possibleGap) });
  }
  const olderMatch = /^\/api\/mailboxes\/([^/]+)\/folders\/([^/]+)\/older$/.exec(p);
  if (olderMatch) {
    const mailboxId = decodeURIComponent(olderMatch[1]);
    const folderId = decodeURIComponent(olderMatch[2]);
    const mb = mailboxView(mailboxId);
    const rows = state.messages.filter((m) => m.mailboxId === mailboxId && (m.folderIds || []).includes(folderId)).map(msgRow);
    const token = q.get('pageToken');
    if (!rows.length) return send(res, 200, { messages: [] });
    return send(res, 200, { messages: token ? [] : rows.slice(0, 2), nextPageToken: token ? undefined : 'older-page-2', warning: token ? undefined : '服务商仅返回了最近的部分缓存消息。' });
  }

  // Messages
  if (p === '/api/messages' && method === 'GET') {
    const mailboxId = q.get('mailboxId') || '';
    const folderId = q.get('folderId') || '';
    const folderRole = q.get('folderRole') || 'inbox';
    const filter = q.get('filter') || 'all';
    const limit = Math.max(1, Math.min(500, Number(q.get('limit') || settingsValue(mailboxId, 'appearance.pageSize') || 50)));
    let rows = state.messages.slice();
    if (folderId) rows = rows.filter((m) => (m.folderIds || []).includes(folderId) || `${m.mailboxId}-${m.folder}` === folderId);
    else if (mailboxId) rows = rows.filter((m) => m.mailboxId === mailboxId && m.folder === folderRole);
    else rows = rows.filter((m) => m.folder === folderRole);
    if (filter === 'unread') rows = rows.filter((m) => m.unread);
    if (filter === 'flagged') rows = rows.filter((m) => m.flagged);
    rows.sort((a, b) => (b.receivedAt || '').localeCompare(a.receivedAt || ''));
    const beforeTime = q.get('beforeTime');
    const beforeId = q.get('beforeId');
    const threaded = q.get('threaded') === '1' || q.get('threaded') === 'true';
    if (!threaded && beforeTime && beforeId) {
      const idx = rows.findIndex((m) => m.id === beforeId);
      rows = idx >= 0 ? rows.slice(idx + 1) : rows.filter((m) => m.receivedAt < beforeTime);
    }
    if (threaded) {
      const groups = new Map();
      for (const m of rows) {
        const key = `${m.mailboxId}\u0000${m.threadKey || `p:${m.threadId || m.id}`}`;
        if (!groups.has(key)) groups.set(key, []);
        groups.get(key).push(m);
      }
      const allThreads = [...groups.entries()].map(([key, members]) => {
        const sorted = members.slice().sort((a, b) => String(a.receivedAt).localeCompare(String(b.receivedAt)) || String(a.id).localeCompare(String(b.id)));
        const latest = sorted[sorted.length - 1];
        return {
          key,
          mailboxId: latest.mailboxId,
          threadKey: latest.threadKey || `p:${latest.threadId || latest.id}`,
          latestId: latest.id,
          messageCount: sorted.length,
          unreadCount: sorted.filter((m) => m.unread).length,
          flaggedCount: sorted.filter((m) => m.flagged).length,
          hasAttachments: sorted.some((m) => m.hasAttachments),
          messages: sorted.map(msgRow),
          _latest: latest
        };
      }).filter(({ _latest }) => !beforeTime || !beforeId || _latest.receivedAt < beforeTime ||
        (_latest.receivedAt === beforeTime && _latest.id < beforeId));
      const pageThreads = allThreads.slice(0, limit).map(({ _latest, ...thread }) => thread);
      const lastThread = allThreads[Math.min(limit, allThreads.length) - 1];
      return send(res, 200, {
        messages: [],
        threads: pageThreads,
        exhausted: q.get('fallback') === 'true' && allThreads.length <= limit,
        nextCursor: lastThread
          ? { beforeTime: lastThread._latest.receivedAt, beforeId: lastThread._latest.id }
          : undefined,
        source: 'cache'
      });
    }
    const page = rows.slice(0, limit).map(msgRow);
    const more = rows.length > limit;
    return send(res, 200, {
      messages: page,
      nextCursor: more ? { beforeTime: page[page.length - 1].receivedAt, beforeId: page[page.length - 1].id } : undefined,
      source: 'cache'
    });
  }
  const applyMockMutation = (id, op, folderId) => {
    const m = state.messages.find((x) => x.id === id);
    if (!m) return false;
    if (op === 'read') m.unread = false;
    else if (op === 'unread') m.unread = true;
    else if (op === 'flag') m.flagged = true;
    else if (op === 'unflag') m.flagged = false;
    else if (op === 'archive') { m.folder = 'archive'; if (!m.folderIds.includes(`${m.mailboxId}-archive`)) m.folderIds = [`${m.mailboxId}-archive`]; }
    else if (op === 'trash') { m.folder = 'trash'; m.folderIds = [`${m.mailboxId}-trash`]; }
    else if (op === 'junk') { m.folder = 'junk'; m.folderIds = [`${m.mailboxId}-junk`]; m.junk = true; }
    else if (op === 'not_junk') { m.folder = 'inbox'; m.folderIds = [`${m.mailboxId}-inbox`]; m.junk = false; }
    else if (op === 'move' && folderId) { m.folderIds = [folderId]; m.folder = folderId.endsWith('-archive') ? 'archive' : m.folder; }
    return true;
  };
  if (p === '/api/messages/mutate' && method === 'POST') {
    const ids = jsonBody.ids || [];
    const op = jsonBody.op;
    const results = [];
    for (const id of ids) {
      const ok = applyMockMutation(id, op, jsonBody.folderId);
      results.push(ok ? { id, ok: true } : { id, ok: false, error: 'message not found' });
    }
    return send(res, 200, { results });
  }
  if (p === '/api/messages/mutations' && method === 'POST') {
    const ids = Array.isArray(jsonBody.ids) && jsonBody.ids.length ? jsonBody.ids : jsonBody.id ? [jsonBody.id] : [];
    const requestId = jsonBody.requestId || uid('req');
    const results = [];
    let queued = 0;
    for (const id of ids) {
      if (!applyMockMutation(id, jsonBody.op, jsonBody.folderId)) {
        results.push({ id, status: 'rejected', error: 'message not found' });
        continue;
      }
      queued++;
      results.push({ id, status: 'queued', jobId: uid('mut') });
    }
    return send(res, queued > 0 ? 202 : 200, { requestId, results });
  }
  if (p === '/api/messages/mutations' && method === 'GET') {
    return send(res, 200, { jobs: [] });
  }
  const detailMatch = /^\/api\/messages\/([^/]+)$/.exec(p);
  if (detailMatch && method === 'GET') {
    const id = decodeURIComponent(detailMatch[1]);
    const detail = buildDetail(id);
    if (!detail) return sendError(res, 404, 'not_found', 'Message not found');
    return send(res, 200, detail);
  }
  const emlMatch = /^\/api\/messages\/([^/]+)\/eml$/.exec(p);
  if (emlMatch) {
    const id = decodeURIComponent(emlMatch[1]);
    const m = state.messages.find((x) => x.id === id);
    if (!m) return sendError(res, 404, 'not_found', 'Message not found');
    const eml = `From: ${m.fromName} <${m.fromAddress}>\r\nTo: ${m.to.map((a) => a.email).join(', ')}\r\nSubject: ${m.subject}\r\nMessage-ID: <${m.id}@mail.example>\r\nDate: ${new Date(m.receivedAt).toUTCString()}\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n${m.snippet}\r\n`;
    return send(res, 200, Buffer.from(eml, 'utf8'), { 'Content-Type': 'message/rfc822', 'Content-Disposition': `attachment; filename="${m.id}.eml"` });
  }
  const attMatch = /^\/api\/messages\/([^/]+)\/attachments\/([^/]+)$/.exec(p);
  if (attMatch) {
    const data = Buffer.from(`Mock attachment content for ${decodeURIComponent(attMatch[2])}\n`, 'utf8');
    return send(res, 200, data, { 'Content-Type': 'application/octet-stream', 'Content-Disposition': `attachment; filename="${decodeURIComponent(attMatch[2])}.bin"` });
  }
  const remoteGrantMatch = /^\/api\/messages\/([^/]+)\/remote-grant$/.exec(p);
  if (remoteGrantMatch) {
    const id = decodeURIComponent(remoteGrantMatch[1]);
    if (method === 'DELETE') return send(res, 200, { ok: true });
    const origins = new Set(jsonBody.origins ?? [jsonBody.target?.origin]);
    const detail = buildDetail(id);
    if (detail) {
      const { sites, images } = detail.viewer.remote;
      for (const site of sites) {
        if (!site.eligible || !origins.has(site.origin)) continue;
        site.oneTimeGranted = true;
        site.decision = 'allow';
        for (const img of images) if (img.origin === site.origin) img.blocked = false;
      }
      detail.viewer.remote.blocked = images.some((img) => img.blocked);
    }
    return send(res, 200, detail);
  }

  // Drafts
  if (p === '/api/drafts/count' && method === 'GET') {
    return send(res, 200, { count: editableDrafts(q.get('mailboxId')).length });
  }
  if (p === '/api/drafts' && method === 'GET') {
    const mailboxId = q.get('mailboxId') || '';
    const summary = q.get('summary') === 'true';
    const drafts = editableDrafts(mailboxId).map((d) => {
      if (!summary) return publicDraft(d);
      const { bodyText, bodyHtml, quoteHtml, quoteText, ...row } = d;
      const preview = (bodyText?.trim() || stripHtml(bodyHtml || '')).replace(/\s+/g, ' ').trim();
      return { ...row, preview: Array.from(preview).slice(0, 400).join('') };
    });
    return send(res, 200, { drafts });
  }
  if (p === '/api/drafts' && method === 'POST') {
    const mailboxId = jsonBody.mailboxId || state.mailboxes[0]?.id || 'mb-personal';
    if (!mailboxKnown(mailboxId)) return sendError(res, 422, 'validation_failed', 'Mailbox does not exist', { errors: [{ field: 'mailboxId', message: 'mailbox does not exist' }] });
    const mode = (jsonBody.mode || settingsValue(mailboxId, 'compose.mode')) === 'plain' ? 'plain' : 'rich';
    const sig = jsonBody.unsubscribeDraft
      ? { bodyHtml: jsonBody.bodyHtml || '', bodyText: jsonBody.bodyText || '', inlineUploadIds: jsonBody.inlineUploadIds || [], signatureAuto: Boolean(jsonBody.signatureAuto) }
      : applyMockSignature(mailboxId, mode, jsonBody.bodyHtml || '', jsonBody.bodyText || '');
    const d = {
      id: uid('draft'), mailboxId, version: 1, mode,
      subject: jsonBody.subject || '', to: jsonBody.to || [], cc: jsonBody.cc || [], bcc: jsonBody.bcc || [],
      fromName: jsonBody.fromName || '', fromEmail: jsonBody.fromEmail || '',
      replyTo: jsonBody.replyTo || '', bodyHtml: sig.bodyHtml || '', bodyText: sig.bodyText || '',
      priority: jsonBody.priority || '', requestReceipt: Boolean(jsonBody.requestReceipt),
      quoteHtml: jsonBody.quoteHtml || '', quoteText: jsonBody.quoteText || '', inReplyTo: jsonBody.inReplyTo || undefined,
      references: jsonBody.references || undefined, inlineUploadIds: sig.inlineUploadIds || [], attachmentIds: jsonBody.attachmentIds || [],
      status: 'draft', signatureAuto: sig.signatureAuto, unsubscribeDraft: Boolean(jsonBody.unsubscribeDraft),
      createdAt: iso(), updatedAt: iso()
    };
    state.drafts.set(d.id, d);
    const { html = '', text = '' } = settingsValue(mailboxId, 'compose.signature') || {};
    return send(res, 201, { ...publicDraft(d), uploads: uploadsForDraft(d.id), signature: { html, text } });
  }
  let dMatch = /^\/api\/drafts\/([^/]+)$/.exec(p);
  if (dMatch) {
    const id = decodeURIComponent(dMatch[1]);
    const d = state.drafts.get(id);
    if (!d) return sendError(res, 404, 'not_found', 'Draft not found');
    if (method === 'GET') return send(res, 200, { draft: publicDraft(d), uploads: uploadsForDraft(id) });
    if (method === 'PUT') {
      if (jsonBody.expectedVersion !== undefined && Number(jsonBody.expectedVersion) !== d.version) {
        return sendError(res, 409, 'revision_conflict', 'Draft changed on the server', { serverVersion: d.version });
      }
      const next = { ...jsonBody };
      delete next.expectedVersion;
      Object.assign(d, next, { version: d.version + 1, updatedAt: iso() });
      return send(res, 200, publicDraft(d));
    }
    if (method === 'DELETE') { state.drafts.delete(id); return send(res, 200, { ok: true }); }
  }
  dMatch = /^\/api\/drafts\/([^/]+)\/(duplicate|convert-preview|send)$/.exec(p);
  if (dMatch) {
    const id = decodeURIComponent(dMatch[1]);
    const action = dMatch[2];
    const d = state.drafts.get(id);
    if (!d) return sendError(res, 404, 'not_found', 'Draft not found');
    if (action === 'duplicate') {
      const copy = { ...clone(d), id: uid('draft'), version: 1, createdAt: iso(), updatedAt: iso() };
      state.drafts.set(copy.id, copy);
      for (const u of state.uploads.values()) if (u.draftId === id) state.uploads.set(uid('upl'), { ...u, id: uid('upl'), draftId: copy.id });
      return send(res, 201, { draft: publicDraft(copy) });
    }
    if (action === 'convert-preview') {
      const to = jsonBody.to === 'plain' ? 'plain' : 'rich';
      if (to === 'plain') {
        const text = stripHtml(d.bodyHtml || '') || (d.bodyText || '');
        return send(res, 200, {
          mode: 'plain', text,
          lostFormatting: [{ feature: 'bold', count: 2 }, { feature: 'link', count: 1 }, { feature: 'blockquote', count: 1 }],
          inlineImages: (d.inlineUploadIds || []).map((uid2, i) => {
            const u = state.uploads.get(uid2);
            return { uploadId: uid2, filename: u?.filename || `image-${i + 1}.png`, size: u?.size || 18432, available: true };
          })
        });
      }
      const text = d.bodyText || stripHtml(d.bodyHtml || '');
      const html = d.bodyHtml || `<p>${escapeHtml(text).replace(/\n/g, '<br>')}</p>`;
      return send(res, 200, { mode: 'rich', html, text });
    }
    if (action === 'send') {
      if (Number(jsonBody.expectedVersion) !== d.version) return sendError(res, 409, 'revision_conflict', 'Draft changed on the server', { serverVersion: d.version });
      const key = jsonBody.idempotencyKey || uid('key');
      if (state.attemptsByKey.has(key)) return send(res, 200, { attempt: clone(state.attemptsByKey.get(key)) });
      const all = [...(d.to || []), ...(d.cc || []), ...(d.bcc || [])].map((a) => a.email).filter(Boolean);
      const partialRecipients = all.filter((a) => a.includes('bounce'));
      const rejectAll = all.some((a) => a.includes('reject'));
      const unknownAll = all.some((a) => a.includes('unknown'));
      let status = 'accepted';
      let failedRecipients = {};
      let recipientOutcomes = all.map((a) => ({ address: a, status: 'accepted' }));
      if (rejectAll) {
        status = 'rejected';
        failedRecipients = Object.fromEntries(all.map((a) => [a, '550 5.1.1 Recipient rejected']));
        recipientOutcomes = all.map((a) => ({ address: a, status: 'rejected', reason: '550 5.1.1 Recipient rejected' }));
      } else if (partialRecipients.length) {
        status = 'partial';
        failedRecipients = Object.fromEntries(partialRecipients.map((a) => [a, '550 5.1.1 Mailbox unavailable']));
        recipientOutcomes = all.map((a) => partialRecipients.includes(a) ? { address: a, status: 'rejected', reason: '550 5.1.1 Mailbox unavailable' } : { address: a, status: 'accepted' });
      } else if (unknownAll) {
        status = 'unknown';
        failedRecipients = Object.fromEntries(all.map((a) => [a, 'Connection reset after DATA']));
        recipientOutcomes = all.map((a) => ({ address: a, status: 'unknown', reason: 'Connection reset after DATA' }));
      }
      const attempt = {
        id: uid('att'), mailboxId: d.mailboxId, draftId: d.id, draftVersion: d.version, idempotencyKey: key,
        status, warning: status === 'partial' ? '部分收件人被服务商拒绝，其余收件人已接受。' : status === 'accepted' ? '服务商已接受发送请求，但不保证已投递。' : undefined,
        error: status === 'rejected' ? '服务商拒绝了该邮件' : status === 'unknown' ? '发送结果未知，可能已发出也可能未发出。' : undefined,
        failedRecipients, recipientOutcomes, createdAt: iso(), updatedAt: iso()
      };
      state.sendAttempts.set(attempt.id, attempt);
      state.attemptsByKey.set(key, attempt);
      if (status === 'accepted') d.status = 'sent';
      return send(res, 200, { attempt: clone(attempt) });
    }
  }
  let mToDraft = /^\/api\/messages\/([^/]+)\/drafts$/.exec(p);
  if (mToDraft && method === 'POST') {
    const msgId = decodeURIComponent(mToDraft[1]);
    const m = state.messages.find((x) => x.id === msgId);
    if (!m) return sendError(res, 404, 'not_found', 'Message not found');
    const action = jsonBody.action || 'reply';
    const mailboxId = jsonBody.mailboxId || m.mailboxId;
    const id = uid('draft');
    const subject = action === 'forward' ? `Fwd: ${m.subject}` : m.subject.startsWith('Re:') ? m.subject : `Re: ${m.subject}`;
    const d = {
      id, mailboxId, version: 1, mode: jsonBody.mode === 'plain' ? 'plain' : 'rich',
      subject, to: action === 'forward' ? [] : [{ name: m.fromName, email: m.fromAddress }],
      cc: action === 'reply_all' ? (m.cc || []) : [], bcc: [], replyTo: '',
      bodyHtml: '', bodyText: '', quoteHtml: `<blockquote><p>${escapeHtml(m.snippet || '')}</p></blockquote>`,
      quoteText: `> ${m.snippet || ''}`, inReplyTo: `<${m.id}@mail.example>`,
      inlineUploadIds: [], attachmentIds: action === 'forward' && m.hasAttachments ? ['upl-forward-1'] : [],
      status: 'draft', signatureAuto: true, unsubscribeDraft: false, createdAt: iso(), updatedAt: iso()
    };
    state.drafts.set(d.id, d);
    return send(res, 201, publicDraft(d));
  }

  // Uploads
  if (p === '/api/uploads' && method === 'POST') {
    const ct = req.headers['content-type'] || '';
    const { fields, file } = Buffer.isBuffer(body) ? fieldsFromMultipart(body, ct) : { fields: {}, file: null };
    const id = uid('upl');
    const data = file?.buffer?.length ? file.buffer : PNG_1X1;
    const upload = {
      id, mailboxId: fields.mailboxId || 'mb-personal', draftId: fields.draftId || undefined,
      filename: file?.filename || 'image.png', contentType: file?.contentType || 'image/png', size: data.length,
      inline: fields.inline === 'true', createdAt: iso(), data
    };
    state.uploads.set(id, upload);
    const { data: _omit, ...meta } = upload;
    return send(res, 201, { upload: meta });
  }
  let uMatch = /^\/api\/uploads\/([^/]+)\/content$/.exec(p);
  if (uMatch) {
    const u = state.uploads.get(decodeURIComponent(uMatch[1]));
    if (!u) return send(res, 200, PNG_1X1, { 'Content-Type': 'image/png' });
    return send(res, 200, u.data || PNG_1X1, { 'Content-Type': u.contentType || 'image/png' });
  }
  uMatch = /^\/api\/uploads\/([^/]+)$/.exec(p);
  if (uMatch && method === 'DELETE') { state.uploads.delete(decodeURIComponent(uMatch[1])); return send(res, 200, { ok: true }); }

  // Unsubscribe + receipts
  let unsub = /^\/api\/messages\/([^/]+)\/unsubscribe\/(prepare|attempts)$/.exec(p);
  if (unsub) {
    const messageId = decodeURIComponent(unsub[1]);
    if (unsub[2] === 'prepare') {
      const method = jsonBody.method || 'https';
      const host = messageId === 'msg-2' ? 'lists.github.com' : 'lists.ops.example';
      if (method === 'one_click') {
        const actionId = uid('act');
        state.unsubscribeActions.set(actionId, { messageId, method, targetHost: host, createdAt: iso() });
        return send(res, 200, { kind: 'confirmation', actionId, method: 'one_click', targetHost: host, listId: messageId === 'msg-2' ? 'github.notifications' : 'ops.example.com', warning: '将向验证过的退订地址发送 POST 请求；结果可能是接受、拒绝或未知。', expiresAt: iso(600000) });
      }
      if (method === 'https') return send(res, 200, { kind: 'open', url: `https://${messageId === 'msg-2' ? 'github.com' : 'ops.example'}/unsubscribe`, host: messageId === 'msg-2' ? 'github.com' : 'ops.example' });
      const d = {
        id: uid('draft'), mailboxId: messageId === 'msg-2' ? 'mb-personal' : 'mb-work', version: 1, mode: 'plain',
        subject: 'Unsubscribe', to: [{ email: messageId === 'msg-2' ? 'unsubscribe@github.com' : 'unsubscribe@ops.example' }], cc: [], bcc: [],
        replyTo: '', bodyHtml: '', bodyText: 'unsubscribe', quoteHtml: '', quoteText: '', inlineUploadIds: [], attachmentIds: [],
        status: 'draft', signatureAuto: false, createdAt: iso(), updatedAt: iso()
      };
      state.drafts.set(d.id, d);
      return send(res, 200, { kind: 'draft', draftId: d.id });
    }
    return send(res, 200, { attempts: clone(state.unsubscribeAttempts.get(messageId) || []) });
  }
  let unsubConfirm = /^\/api\/unsubscribe\/([^/]+)\/confirm$/.exec(p);
  if (unsubConfirm && method === 'POST') {
    const actionId = decodeURIComponent(unsubConfirm[1]);
    const action = state.unsubscribeActions.get(actionId);
    if (!action) return sendError(res, 422, 'action_expired', 'Action expired or already used');
    state.unsubscribeActions.delete(actionId);
    const list = state.unsubscribeAttempts.get(action.messageId) || [];
    const statuses = ['accepted', 'rejected', 'unknown'];
    const idx = state.unsubscribeActions.size % 3;
    const attempt = { id: uid('uatt'), mailboxId: action.messageId === 'msg-2' ? 'mb-personal' : 'mb-work', messageId: action.messageId, method: action.method, targetHost: action.targetHost, status: statuses[0], httpStatus: 200, detail: 'Request accepted', createdAt: iso(), updatedAt: iso() };
    list.unshift(attempt);
    state.unsubscribeAttempts.set(action.messageId, list);
    return send(res, 200, { attempt: clone(attempt), coalesced: false });
  }
  let receiptM = /^\/api\/messages\/([^/]+)\/receipt$/.exec(p);
  if (receiptM && method === 'POST') {
    const id = decodeURIComponent(receiptM[1]);
    if (jsonBody.decision === 'decline') return send(res, 200, { status: 'declined' });
    if (state.receiptSent.get(id)) return send(res, 200, { status: 'already_sent', detail: 'Receipt already sent' });
    state.receiptSent.set(id, true);
    const m = state.messages.find((x) => x.id === id);
    if (m) m.readReceipt = false;
    return send(res, 200, { status: 'sent', attemptId: uid('rcpt') });
  }

  // Search
  if (p === '/api/search/local' && method === 'GET') {
    let rows = state.messages.slice();
    const mailboxId = q.get('mailboxId') || '';
    if (mailboxId) rows = rows.filter((m) => m.mailboxId === mailboxId);
    const folderId = q.get('folderId') || '';
    if (folderId) rows = rows.filter((m) => (m.folderIds || []).includes(folderId));
    const from = (q.get('from') || '').toLowerCase();
    const to = (q.get('to') || '').toLowerCase();
    const cc = (q.get('cc') || '').toLowerCase();
    const subject = (q.get('subject') || '').toLowerCase();
    const term = (q.get('q') || '').toLowerCase();
    const textFilters = [
      from && ((m) => (m.fromAddress || '').toLowerCase().includes(from) || (m.fromName || '').toLowerCase().includes(from)),
      to && ((m) => (m.to || []).some((a) => a.email.toLowerCase().includes(to))),
      cc && ((m) => (m.cc || []).some((a) => a.email.toLowerCase().includes(cc) || (a.name || '').toLowerCase().includes(cc))),
      subject && ((m) => (m.subject || '').toLowerCase().includes(subject)),
      term && ((m) => [m.subject, m.snippet, m.fromName, m.fromAddress, ...(m.to || []).map((a) => a.email), ...(m.cc || []).map((a) => a.email)].join(' ').toLowerCase().includes(term))
    ].filter(Boolean);
    if (textFilters.length) {
      const matchAny = q.get('match') === 'any';
      rows = rows.filter((m) => matchAny ? textFilters.some((fn) => fn(m)) : textFilters.every((fn) => fn(m)));
    }
    if (q.get('attachment') === '1' || q.get('attachment') === 'true') rows = rows.filter((m) => m.hasAttachments);
    if (q.get('unread') === '1' || q.get('unread') === 'true') rows = rows.filter((m) => m.unread);
    if (q.get('flagged') === '1' || q.get('flagged') === 'true') rows = rows.filter((m) => m.flagged);
    let conditions = [];
    try { conditions = JSON.parse(q.get('conditions') || '[]'); } catch { conditions = []; }
    rows = applyMockConditions(rows, conditions, q.get('match') === 'any');
    rows.sort((a, b) => b.receivedAt.localeCompare(a.receivedAt));
    const total = rows.length;
    return send(res, 200, { messages: rows.slice(0, Math.min(200, Number(q.get('limit') || 50))).map(msgRow), total });
  }
  if (p === '/api/search/providers' && method === 'POST') {
    const query = jsonBody.query || {};
    const requestMailboxes = jsonBody.mailboxes || state.mailboxes.map((m) => ({ mailboxId: m.id }));
    const limit = Math.min(50, Number(jsonBody.limit || 50));
    const results = [];
    for (const item of requestMailboxes) {
      const mb = mailboxView(item.mailboxId);
      if (!mb) { results.push({ mailboxId: item.mailboxId, mailboxName: item.mailboxId, status: 'error', error: 'mailbox not found', messages: [], unsupported: [] }); continue; }
      const text = [query.text, query.subject, query.from, query.to, query.cc].filter(Boolean).join(' ').toLowerCase();
      if (text.includes('timeout')) {
        results.push({ mailboxId: mb.id, mailboxName: mb.name, status: 'timeout', error: 'Provider did not respond within 15s', messages: [], unsupported: [], partial: false });
        continue;
      }
      if (mb.provider !== 'imap' && text.includes('error')) {
        results.push({ mailboxId: mb.id, mailboxName: mb.name, status: 'error', error: 'Provider rejected the search (403)', messages: [], unsupported: [] });
        continue;
      }
      let rows = state.messages.filter((m) => m.mailboxId === mb.id).slice();
      const providerFilters = [
        query.from && ((m) => (m.fromAddress || '').toLowerCase().includes(String(query.from).toLowerCase()) || (m.fromName || '').toLowerCase().includes(String(query.from).toLowerCase())),
        query.to && ((m) => (m.to || []).some((a) => a.email.toLowerCase().includes(String(query.to).toLowerCase()))),
        query.cc && ((m) => (m.cc || []).some((a) => a.email.toLowerCase().includes(String(query.cc).toLowerCase()) || (a.name || '').toLowerCase().includes(String(query.cc).toLowerCase()))),
        query.subject && ((m) => (m.subject || '').toLowerCase().includes(String(query.subject).toLowerCase())),
        query.text && ((m) => [m.subject, m.snippet, m.fromName, m.fromAddress].join(' ').toLowerCase().includes(String(query.text).toLowerCase()))
      ].filter(Boolean);
      if (providerFilters.length) {
        rows = rows.filter((m) => query.matchAny ? providerFilters.some((fn) => fn(m)) : providerFilters.every((fn) => fn(m)));
      }
      if (query.hasAttachment) rows = rows.filter((m) => m.hasAttachments);
      if (query.unreadOnly) rows = rows.filter((m) => m.unread);
      if (query.flaggedOnly) rows = rows.filter((m) => m.flagged);
      rows = applyMockConditions(rows, query.conditions || [], Boolean(query.matchAny));
      const unsupported = [];
      if (query.body && mb.provider !== 'imap') unsupported.push('body');
      if (query.from && mb.provider !== 'imap') unsupported.push('from');
      const pageToken = item.pageToken;
      const pageSize = Math.min(limit, 2);
      const start = pageToken === 'p2' ? pageSize : 0;
      const page = rows.slice(start, start + pageSize).map(msgRow);
      const hasMore = rows.length > start + pageSize;
      results.push({
        mailboxId: mb.id, mailboxName: mb.name, status: 'ok',
        unsupported,
        partial: Boolean(query.text && query.text.includes('partial') && mb.provider !== 'imap'),
        warning: mb.provider !== 'imap' && query.text && query.text.includes('partial') ? 'Partial results: provider may omit older messages.' : undefined,
        messages: page,
        nextPageToken: hasMore ? 'p2' : undefined
      });
    }
    return send(res, 200, { results });
  }

  // Privacy exceptions
  if (p === '/api/privacy/exceptions') {
    const mailboxId = q.get('mailboxId') || jsonBody?.mailboxId || '';
    if (method === 'GET') return send(res, 200, publicExceptions(mailboxId));
    if (method === 'PUT') {
      const scope = jsonBody.scope === 'mailbox' ? 'mailbox' : 'global';
      const type = jsonBody.type;
      let value = String(jsonBody.value || '').trim().toLowerCase();
      const decision = jsonBody.decision === 'block' ? 'block' : 'allow';
      if (!value) return sendError(res, 422, 'validation_failed', 'Value required', { errors: [{ field: 'value', message: 'value is required' }] });
      if (type === 'sender' && !/^[^@\s]+@[^@\s]+\.[^@\s]+$/.test(value)) return sendError(res, 422, 'validation_failed', 'Invalid sender', { errors: [{ field: 'value', message: 'sender must be an email address' }] });
      if (type === 'sender_domain') {
        value = value.replace(/^@+/, '');
        if (value === 'co.uk' || value === 'com' || value === 'github.io') return sendError(res, 422, 'validation_failed', 'Public suffix cannot be used', { errors: [{ field: 'value', message: 'public suffix is not allowed as a sender domain' }] });
        if (!/^[a-z0-9.-]+\.[a-z]{2,}$/.test(value)) return sendError(res, 422, 'validation_failed', 'Invalid domain', { errors: [{ field: 'value', message: 'domain must include a dot' }] });
        if (jsonBody.confirmBroadDomain !== true) return sendError(res, 422, 'validation_failed', 'Broad domain confirmation required', { errors: [{ field: 'confirmBroadDomain', message: 'confirmBroadDomain is required' }] });
      }
      if (type === 'resource_origin') {
        try { const u = new URL(value); if (u.protocol !== 'https:') throw new Error('https'); value = u.origin; } catch { return sendError(res, 422, 'validation_failed', 'Invalid origin', { errors: [{ field: 'value', message: 'origin must be an https URL' }] }); }
      }
      const list = scope === 'mailbox' ? (state.privacy.mailbox[jsonBody.mailboxId] ||= []) : state.privacy.global;
      const existing = list.find((e) => e.type === type && e.value === value);
      if (existing) existing.decision = decision; else list.push({ type, value, decision });
      return send(res, 200, publicExceptions(scope === 'mailbox' ? jsonBody.mailboxId : ''));
    }
    if (method === 'DELETE') {
      const scope = q.get('scope') === 'mailbox' ? 'mailbox' : 'global';
      const mailboxId = q.get('mailboxId') || '';
      const list = scope === 'mailbox' ? (state.privacy.mailbox[mailboxId] || []) : state.privacy.global;
      const next = list.filter((e) => !(e.type === q.get('type') && e.value === q.get('value')));
      if (scope === 'mailbox') state.privacy.mailbox[mailboxId] = next; else state.privacy.global = next;
      return send(res, 200, publicExceptions(mailboxId));
    }
  }
  if (p === '/api/privacy/exceptions/clear' && method === 'POST') {
    const scope = jsonBody.scope === 'mailbox' ? 'mailbox' : 'global';
    const mailboxId = jsonBody.mailboxId || '';
    const filterType = jsonBody.type;
    if (scope === 'mailbox') {
      const list = state.privacy.mailbox[mailboxId] || [];
      state.privacy.mailbox[mailboxId] = filterType ? list.filter((e) => e.type !== filterType) : [];
    } else {
      state.privacy.global = filterType ? state.privacy.global.filter((e) => e.type !== filterType) : [];
    }
    return send(res, 200, publicExceptions(mailboxId));
  }

  // Settings
  if (p === '/api/ai/config') {
    const view = () => ({
      ...aiConfig,
      configured: Boolean(aiConfig.baseUrl && aiConfig.model)
    });
    if (method === 'GET') return send(res, 200, view());
    if (method === 'PUT') {
      const baseUrl = String(jsonBody.baseUrl ?? aiConfig.baseUrl).trim();
      const model = String(jsonBody.model ?? aiConfig.model).trim();
      if (baseUrl && !/^https?:\/\//.test(baseUrl)) {
        return sendError(res, 422, 'validation_failed', 'Invalid AI configuration', { errors: [{ field: 'baseUrl', message: 'Base URL must start with http:// or https://' }] });
      }
      const provider = String(jsonBody.provider ?? aiConfig.provider);
      if (!['openai', 'anthropic'].includes(provider)) {
        return sendError(res, 422, 'validation_failed', 'Invalid AI configuration', { errors: [{ field: 'provider', message: 'Select a supported AI provider' }] });
      }
      const thinking = String(jsonBody.thinking ?? aiConfig.thinking);
      if (!['default', 'none', 'low', 'medium', 'high', 'xhigh', 'max'].includes(thinking)) {
        return sendError(res, 422, 'validation_failed', 'Invalid AI configuration', { errors: [{ field: 'thinking', message: 'Select a supported thinking level' }] });
      }
      aiConfig = {
        ...aiConfig,
        baseUrl,
        model,
        provider,
        thinking,
        systemPrompt: jsonBody.systemPrompt !== undefined ? String(jsonBody.systemPrompt) : aiConfig.systemPrompt,
        composePrompt: jsonBody.composePrompt !== undefined ? String(jsonBody.composePrompt) : aiConfig.composePrompt,
        polishPrompt: jsonBody.polishPrompt !== undefined ? String(jsonBody.polishPrompt) : aiConfig.polishPrompt
      };
      if (jsonBody.clearApiKey) aiConfig.apiKeyConfigured = false;
      else if (jsonBody.apiKey) aiConfig.apiKeyConfigured = true;
      emitLive({ kind: 'ai-config-changed' });
      return send(res, 200, view());
    }
  }
  if (p === '/api/ai/compose/write' && method === 'POST') {
    if (!(aiConfig.baseUrl && aiConfig.model)) return sendError(res, 409, 'ai_not_configured', 'AI is not configured');
    const uiLocale = String(jsonBody.uiLocale || '');
    if (!uiLocales.includes(uiLocale)) {
      return sendError(res, 422, 'validation_failed', 'Invalid compose request', { errors: [{ field: 'uiLocale', message: 'Select a supported interface language' }] });
    }
    const subject = String(jsonBody.subject || '').trim();
    const instruction = String(jsonBody.instruction || '').trim();
    const format = String(jsonBody.format || 'plain');
    if (!['plain', 'html'].includes(format)) {
      return sendError(res, 422, 'validation_failed', 'Invalid compose request', { errors: [{ field: 'format', message: 'Select a supported body format' }] });
    }
    if (!subject && !instruction) {
      return sendError(res, 422, 'validation_failed', 'Invalid compose request', { errors: [{ field: 'instruction', message: 'Enter a writing request or a subject' }] });
    }
    if (format === 'html') {
      return send(res, 200, { text: `<p>这是模拟生成的<strong>邮件正文</strong>。</p><p>主题：${escapeHtml(subject || '（未填写）')}</p><p>要求：${escapeHtml(instruction || '根据主题撰写')}</p>` });
    }
    return send(res, 200, { text: `这是模拟生成的邮件正文。\n\n主题：${subject || '（未填写）'}\n要求：${instruction || '根据主题撰写'}` });
  }
  if (p === '/api/ai/compose/polish' && method === 'POST') {
    if (!(aiConfig.baseUrl && aiConfig.model)) return sendError(res, 409, 'ai_not_configured', 'AI is not configured');
    const uiLocale = String(jsonBody.uiLocale || '');
    if (!uiLocales.includes(uiLocale)) {
      return sendError(res, 422, 'validation_failed', 'Invalid compose request', { errors: [{ field: 'uiLocale', message: 'Select a supported interface language' }] });
    }
    const text = String(jsonBody.text || '');
    const format = String(jsonBody.format || 'plain');
    if (!['plain', 'html'].includes(format)) {
      return sendError(res, 422, 'validation_failed', 'Invalid compose request', { errors: [{ field: 'format', message: 'Select a supported body format' }] });
    }
    if (!text.trim()) {
      return sendError(res, 422, 'validation_failed', 'Invalid compose request', { errors: [{ field: 'text', message: 'Enter text to correct' }] });
    }
    const corrected = text.replace(/\bteh\b/g, 'the').replace(/\bHelo\b/g, 'Hello').replace(/  +/g, ' ');
    return send(res, 200, { text: corrected });
  }
  const summaryMatch = /^\/api\/messages\/([^/]+)\/summary$/.exec(p);
  if (summaryMatch) {
    const id = decodeURIComponent(summaryMatch[1]);
    const configured = Boolean(aiConfig.baseUrl && aiConfig.model);
    const uiLocale = method === 'GET' ? (q.get('uiLocale') || '') : String(jsonBody.uiLocale || '');
    if (!uiLocales.includes(uiLocale)) {
      return sendError(res, 422, 'validation_failed', 'Invalid summary request', { errors: [{ field: 'uiLocale', message: 'Select a supported interface language' }] });
    }
    const key = `${id}:${uiLocale}`;
    if (method === 'GET') {
      if (!configured) return send(res, 200, { state: 'idle', available: false });
      const stored = aiSummaries.get(key);
      return send(res, 200, stored
        ? { state: 'ready', available: true, summary: stored }
        : { state: 'idle', available: true });
    }
    if (method === 'POST') {
      if (!configured) return sendError(res, 409, 'ai_not_configured', 'AI summary is not configured');
      const summary = {
        text: '- 这是模拟生成的邮件摘要\n- 用于验证摘要按钮与摘要卡片流程',
        model: aiConfig.model,
        updatedAt: iso()
      };
      aiSummaries.set(key, summary);
      emitLive({ kind: 'summary-changed', messageId: id, state: 'ready' });
      return send(res, 200, { state: 'ready', available: true, summary });
    }
  }
  if (p === '/api/settings' && method === 'GET') {
    const mailboxId = q.get('mailboxId') || '';
    if (mailboxId && !mailboxKnown(mailboxId)) return sendError(res, 422, 'validation_failed', 'Mailbox does not exist', { errors: [{ field: 'mailboxId', message: 'mailbox does not exist' }] });
    return send(res, 200, resolvedMap(mailboxId));
  }
  if (p === '/api/settings' && method === 'PUT') {
    const scope = jsonBody.scope === 'mailbox' ? 'mailbox' : 'global';
    const values = jsonBody.values || {};
    const mailboxId = scope === 'mailbox' ? (jsonBody.mailboxId || jsonBody.ownerId || '') : '';
    if (scope === 'mailbox' && !mailboxKnown(mailboxId)) return sendError(res, 422, 'validation_failed', 'Mailbox does not exist', { errors: [{ field: 'mailboxId', message: 'mailbox does not exist' }] });
    const errors = [];
    const next = {};
    for (const [key, val] of Object.entries(values)) {
      const def = DEF_BY_KEY[key];
      if (!def) { errors.push({ field: key, message: 'unknown setting key' }); continue; }
      if (!def.scopes.includes(scope)) { errors.push({ field: key, message: `setting is not allowed at ${scope} scope` }); continue; }
      if (def.kind === 'int') {
        const n = Number(val);
        if (!Number.isInteger(n) || (def.min !== undefined && n < def.min) || (def.max !== undefined && n > def.max)) { errors.push({ field: key, message: 'out of range' }); continue; }
        next[key] = n;
      } else if (def.kind === 'bool') {
        if (typeof val !== 'boolean') { errors.push({ field: key, message: 'expected boolean' }); continue; }
        next[key] = val;
      } else if (def.kind === 'string_list') {
        if (!Array.isArray(val)) { errors.push({ field: key, message: 'expected list' }); continue; }
        next[key] = val;
      } else if (def.enum && !def.enum.includes(val)) {
        errors.push({ field: key, message: 'invalid option' });
      } else {
        next[key] = val;
      }
    }
    if (errors.length) return sendError(res, 422, 'validation_failed', 'One or more settings are invalid', { errors });
    if (scope === 'global') Object.assign(globalOverrides, next);
    else Object.assign(mailboxOverrides[mailboxId] ||= {}, next);
    return send(res, 200, resolvedMap(mailboxId));
  }
  if (p.startsWith('/api/settings/') && method === 'DELETE') {
    const parts = p.split('/');
    const scope = parts[3]; const owner = decodeURIComponent(parts[4] || ''); const key = decodeURIComponent(parts[5] || '');
    if (scope === 'mailbox') {
      if (mailboxOverrides[owner]) delete mailboxOverrides[owner][key];
    } else delete globalOverrides[key];
    return send(res, 200, resolvedMap(scope === 'mailbox' ? owner : ''));
  }
  if (p === '/api/settings/reset' && method === 'POST') {
    const scope = jsonBody.scope === 'mailbox' ? 'mailbox' : 'global';
    const owner = jsonBody.ownerId || '';
    const keys = Array.isArray(jsonBody.keys) && jsonBody.keys.length ? jsonBody.keys : null;
    const clear = (obj) => { if (!obj) return; if (keys) for (const k of keys) delete obj[k]; else for (const k of Object.keys(obj)) delete obj[k]; };
    if (scope === 'mailbox') clear(mailboxOverrides[owner]); else clear(globalOverrides);
    return send(res, 200, resolvedMap(scope === 'mailbox' ? owner : ''));
  }
  if (p === '/api/settings/export' && method === 'GET') {
    const includeExceptions = q.get('includeExceptions') === '1' || q.get('includeExceptions') === 'true';
    const doc = { version: 1, exportedAt: iso(), global: clone(globalOverrides), mailboxes: Object.entries(mailboxOverrides).filter(([, v]) => Object.keys(v).length).map(([id, values]) => ({ id, values: clone(values) })), rules: clone(state.rules) };
    if (includeExceptions) doc.exceptions = clone(state.privacy);
    return send(res, 200, doc);
  }
  if ((p === '/api/settings/import/preview' || p === '/api/settings/import') && method === 'POST') {
    const doc = jsonBody.document || jsonBody;
    if (!doc || typeof doc !== 'object' || doc.version !== 1) return send(res, 200, { valid: false, errors: [{ field: 'document', message: 'unsupported export version' }], settingsChanged: [], newAutomaticImageHosts: [], unresolvedMailboxIds: [], unresolvedDestinationIds: [], rulesDisabled: 0 });
    const opts = jsonBody.options || {};
    const mbMap = opts.mailboxMap || {};
    const destMap = opts.destinationMap || {};
    const changes = [];
    const unresolved = [];
    for (const [key, val] of Object.entries(doc.global || {})) changes.push({ scope: 'global', ownerId: 'global', key, old: globalOverrides[key], new: val });
    for (const m of doc.mailboxes || []) {
      if (mbMap[m.id] || mailboxKnown(m.id)) {
        const target = mbMap[m.id] || m.id;
        for (const [key, val] of Object.entries(m.values || {})) changes.push({ scope: 'mailbox', ownerId: target, key, old: mailboxOverrides[target]?.[key], new: val });
      } else unresolved.push(m.id);
    }
    const unresolvedDest = Object.keys(destMap).length === 0 && (doc.rules || []).some((r) => (r.destinationIds || []).some((id) => !state.destinations?.length));
    const rulesDisabled = (doc.rules || []).filter((r) => (r.destinationIds || []).some((id) => !destMappingExists(id, destMap))).length;
    if (p.endsWith('/preview')) {
      return send(res, 200, {
        valid: true, errors: [], settingsChanged: changes,
        newAutomaticImageHosts: opts.includeExceptions && doc.exceptions ? ['images.news.example', 'cdn.promo.example'] : [],
        unresolvedMailboxIds: unresolved.filter((id) => !mbMap[id]),
        unresolvedDestinationIds: unresolvedDestinationsFor(doc, destMap),
        rulesDisabled
      });
    }
    // apply simplified
    for (const [key, val] of Object.entries(doc.global || {})) if (DEF_BY_KEY[key]) globalOverrides[key] = val;
    for (const m of doc.mailboxes || []) {
      if (mbMap[m.id] || mailboxKnown(m.id)) {
        const target = mbMap[m.id] || m.id;
        for (const [key, val] of Object.entries(m.values || {})) if (DEF_BY_KEY[key]) (mailboxOverrides[target] ||= {})[key] = val;
      }
    }
    return send(res, 200, { valid: true, applied: true, errors: [], settingsChanged: changes, newAutomaticImageHosts: [], unresolvedMailboxIds: unresolved, unresolvedDestinationIds: [], rulesDisabled });
  }

  // Notifications
  if (p === '/api/notifications/webpush/key' && method === 'GET') {
    return send(res, 200, { publicKey: 'BGsX0fLhLEJH-Lzm5WOkQPJ3A32BLeszoPShOUXYmMKWT-NC4v4af5uO5-tKfA-eFivOM1drMV7Oy7ZAaDe_UfU' });
  }
  if (p === '/api/notifications/webpush/subscribe' && method === 'POST') {
    if (!jsonBody.clientId || !jsonBody.endpoint || !jsonBody.keys?.p256dh || !jsonBody.keys?.auth) {
      return sendError(res, 422, 'validation_failed', 'Invalid subscription', { errors: [{ field: 'keys', message: 'push subscription keys are invalid' }] });
    }
    let host = '';
    try { host = new URL(jsonBody.endpoint).host; } catch { /* keep empty */ }
    let d = state.destinations.find((x) => x.kind === 'webpush' && x.clientId === jsonBody.clientId)
      || state.destinations.find((x) => x.kind === 'webpush' && x.endpoint === jsonBody.endpoint);
    if (d) {
      Object.assign(d, {
        name: jsonBody.name || d.name, endpoint: jsonBody.endpoint, endpointHost: host,
        clientId: jsonBody.clientId, enabled: jsonBody.enabled !== undefined ? Boolean(jsonBody.enabled) : true,
        privacyMax: jsonBody.privacyMax || d.privacyMax, titleFormat: jsonBody.titleFormat ?? d.titleFormat
      });
    } else {
      d = {
        id: uid('dest'), name: jsonBody.name || 'Web Push', kind: 'webpush',
        enabled: jsonBody.enabled !== undefined ? Boolean(jsonBody.enabled) : true,
        privacyMax: jsonBody.privacyMax || 'full', clientId: jsonBody.clientId,
        endpoint: jsonBody.endpoint, endpointHost: host, titleFormat: jsonBody.titleFormat || ''
      };
      state.destinations.push(d);
    }
    return send(res, 200, publicDest(d));
  }
  if (p === '/api/notifications/destinations' && method === 'GET') return send(res, 200, { destinations: state.destinations.map(publicDest) });
  if (p === '/api/notifications/destinations' && method === 'POST') {
    if (!jsonBody.name) return sendError(res, 422, 'validation_failed', 'Name required', { errors: [{ field: 'name', message: 'name is required' }] });
    const kind = jsonBody.kind === 'webhook' ? 'webhook' : 'ntfy';
    if (kind === 'ntfy' && !jsonBody.topic) return sendError(res, 422, 'validation_failed', 'Topic required', { errors: [{ field: 'topic', message: 'topic is required' }] });
    if (kind === 'webhook' && !jsonBody.endpoint) return sendError(res, 422, 'validation_failed', 'Endpoint required', { errors: [{ field: 'endpoint', message: 'endpoint is required' }] });
    const d = {
      id: uid('dest'), name: jsonBody.name, kind, enabled: Boolean(jsonBody.enabled), privacyMax: jsonBody.privacyMax || 'full',
      endpoint: jsonBody.endpoint, endpointHost: jsonBody.endpoint ? (() => { try { return new URL(jsonBody.endpoint).host; } catch { return jsonBody.endpoint; } })() : undefined,
      topic: jsonBody.topic, priority: jsonBody.priority || 3, titleFormat: jsonBody.titleFormat, clickLink: Boolean(jsonBody.clickLink),
      hasToken: Boolean(jsonBody.token), token: jsonBody.token, hasSecret: Boolean(jsonBody.secret), secret: jsonBody.secret, header: jsonBody.header
    };
    state.destinations.push(d);
    return send(res, 201, publicDest(d));
  }
  let destM = /^\/api\/notifications\/destinations\/([^/]+)$/.exec(p);
  if (destM) {
    const id = decodeURIComponent(destM[1]);
    const d = state.destinations.find((x) => x.id === id);
    if (!d) return sendError(res, 404, 'not_found', 'Destination not found');
    if (method === 'PUT') { for (const k of ['name', 'kind', 'enabled', 'privacyMax', 'endpoint', 'topic', 'priority', 'titleFormat', 'clickLink']) if (jsonBody[k] !== undefined) d[k] = jsonBody[k]; if (d.endpoint) { try { d.endpointHost = new URL(d.endpoint).host; } catch { d.endpointHost = d.endpoint; } } return send(res, 200, publicDest(d)); }
    if (method === 'DELETE') { state.destinations = state.destinations.filter((x) => x.id !== id); return send(res, 200, { ok: true }); }
  }
  destM = /^\/api\/notifications\/destinations\/([^/]+)\/(secret|test)$/.exec(p);
  if (destM) {
    const id = decodeURIComponent(destM[1]);
    const action = destM[2];
    const d = state.destinations.find((x) => x.id === id);
    if (!d) return sendError(res, 404, 'not_found', 'Destination not found');
    if (action === 'secret') {
      if (jsonBody.clear) { d.token = undefined; d.secret = undefined; d.header = undefined; d.hasToken = false; d.hasSecret = false; }
      else {
        if (d.kind === 'ntfy' && jsonBody.token) { d.token = jsonBody.token; d.hasToken = true; }
        if (d.kind === 'webhook') { if (jsonBody.secret) { d.secret = jsonBody.secret; d.hasSecret = true; } if (jsonBody.header !== undefined) d.header = jsonBody.header; }
      }
      return send(res, 200, publicDest(d));
    }
    if (action === 'test') {
      if (d.name.includes('fail') || !d.enabled) return send(res, 200, { ok: false, status: d.enabled ? 502 : 409, error: d.enabled ? 'upstream returned 502 Bad Gateway (sanitized)' : 'Destination is disabled' });
      return send(res, 200, { ok: true, status: 200 });
    }
  }
  if (p === '/api/notifications/rules' && method === 'GET') return send(res, 200, { rules: [...state.rules].sort((a, b) => a.position - b.position).map(clone) });
  if (p === '/api/notifications/rules' && method === 'POST') {
    const hasMatcher = ['matchFromAddresses', 'matchFromDomains', 'matchListIds', 'matchSubjectContains'].some((k) => (jsonBody[k] || []).length);
    if (!hasMatcher) return sendError(res, 422, 'validation_failed', 'Matcher required', { errors: [{ field: 'matchFromDomains', message: 'at least one matcher is required' }] });
    if (jsonBody.action === 'notify' && !(jsonBody.destinationIds || []).length) return sendError(res, 422, 'validation_failed', 'Destination required', { errors: [{ field: 'destinationIds', message: 'at least one destination is required' }] });
    const r = { id: uid('rule'), enabled: jsonBody.enabled !== false, mailboxId: jsonBody.mailboxId || '', matchFromAddresses: jsonBody.matchFromAddresses || [], matchFromDomains: jsonBody.matchFromDomains || [], matchListIds: jsonBody.matchListIds || [], matchSubjectContains: jsonBody.matchSubjectContains || [], action: jsonBody.action === 'mute' ? 'mute' : 'notify', destinationIds: jsonBody.action === 'mute' ? [] : jsonBody.destinationIds || [], position: state.rules.length + 1 };
    state.rules.push(r);
    return send(res, 201, clone(r));
  }
  if (p === '/api/notifications/rules/order' && method === 'PUT') {
    const ids = jsonBody.ids || [];
    const reordered = [];
    ids.forEach((id, i) => { const r = state.rules.find((x) => x.id === id); if (r) { r.position = i + 1; reordered.push(r); } });
    for (const r of state.rules) if (!ids.includes(r.id)) { r.position = reordered.length + 1; reordered.push(r); }
    state.rules = reordered;
    return send(res, 200, { rules: clone(state.rules) });
  }
  if (p === '/api/notifications/rules/preview' && method === 'POST') {
    const rule = jsonBody.rule || state.rules.find((r) => r.id === jsonBody.ruleId) || state.rules[0] || {};
    const action = rule.action === 'mute' ? 'mute' : 'notify';
    const higher = state.rules.find((r) => r.enabled && r.position < (state.rules.find((x) => x.id === jsonBody.ruleId)?.position || 99) && r.action !== action);
    const destIds = action === 'mute' ? [] : (jsonBody.destinationIds || rule.destinationIds || []);
    const selected = state.destinations.filter((d) => destIds.includes(d.id) && d.enabled).map((d) => ({
      id: d.id, name: d.name, privacyMax: d.privacyMax,
      allowedFields: d.privacyMax === 'full' ? ['mailbox_label', 'from', 'to', 'subject', 'body_excerpt'] : d.privacyMax === 'generic' ? [] : ['mailbox_label', 'subject'],
      title: (d.titleFormat || '{subject}').replace('{mailbox}', '工作邮箱').replace('{subject}', jsonBody.event?.subject || '客户合同续签提醒'),
      body: '来自 sales@partner.example 的新邮件：客户合同续签提醒'
    }));
    const skipped = state.destinations.filter((d) => destIds.includes(d.id) && !d.enabled).map((d) => ({ id: d.id, name: d.name, reason: '目标已停用' }));
    return send(res, 200, {
      decision: action,
      decidingRule: action === 'notify' || action === 'mute' ? rule : undefined,
      wouldBeOverriddenBy: higher ? { ...higher } : undefined,
      selectedDestinations: selected,
      skippedTargets: skipped,
      payloadPreview: { fields: ['mailbox', 'subject', 'sender_domain'], payload: { title: selected[0]?.title || '新邮件', body: '工作邮箱 · sales@partner.example · 客户合同续签提醒', clickLink: false } }
    });
  }
  let ruleM = /^\/api\/notifications\/rules\/([^/]+)$/.exec(p);
  if (ruleM) {
    const id = decodeURIComponent(ruleM[1]);
    const r = state.rules.find((x) => x.id === id);
    if (!r) return sendError(res, 404, 'not_found', 'Rule not found');
    if (method === 'PUT') { for (const k of ['enabled', 'mailboxId', 'matchFromAddresses', 'matchFromDomains', 'matchListIds', 'matchSubjectContains', 'action', 'destinationIds']) if (jsonBody[k] !== undefined) r[k] = k === 'action' ? (jsonBody[k] === 'mute' ? 'mute' : 'notify') : jsonBody[k]; if (r.action === 'mute') r.destinationIds = []; return send(res, 200, clone(r)); }
    if (method === 'DELETE') { state.rules = state.rules.filter((x) => x.id !== id).map((x, i) => ({ ...x, position: i + 1 })); return send(res, 200, { ok: true }); }
  }
  if (p === '/api/notifications/jobs' && method === 'GET') {
    let jobs = state.jobs.slice();
    if (q.get('status')) jobs = jobs.filter((j) => j.status === q.get('status'));
    return send(res, 200, { jobs: jobs.slice(0, Math.max(1, Number(q.get('limit') || 50))).map(clone) });
  }
  let jobM = /^\/api\/notifications\/jobs\/([^/]+)\/(replay|cancel)$/.exec(p);
  if (jobM && method === 'POST') {
    const job = state.jobs.find((j) => j.id === decodeURIComponent(jobM[1]));
    if (!job) return sendError(res, 404, 'not_found', 'Job not found');
    if (jobM[2] === 'replay') { job.status = 'pending'; job.attempts = 0; job.lastError = null; job.nextAttemptAt = iso(1000); job.updatedAt = iso(); }
    else job.status = 'canceled';
    return send(res, 200, { ok: true, job: clone(job) });
  }
  if (p === '/api/notifications/events') return send(res, 200, { events: [] });

  if ((p === '/api/status' || p === '/api/status/summary') && method === 'GET') {
    const summary = {
      workersPaused, pendingListener: pendingListener || undefined,
      mailboxes: state.mailboxes.map((m) => ({
        id: m.id, name: m.name, email: m.email, provider: m.provider, state: m.state,
        initialSync: m.initialSync, lastAttemptAt: m.lastAttemptAt,
        lastSuccessAt: m.lastSuccessAt, nextRunAt: m.nextRunAt, lastError: m.lastError,
        possibleGap: Boolean(m.possibleGap), gapNote: m.gapNote,
        headerIndex: {
          status: 'complete',
          foldersTotal: m.provider === 'gmail' ? 1 : 4,
          foldersDone: m.provider === 'gmail' ? 1 : 4,
          messagesIndexed: state.messages.filter((msg) => msg.mailboxId === m.id).length
        }
      }))
    };
    if (p === '/api/status/summary') return send(res, 200, { ...summary, editableDraftCount: editableDrafts().length });
    return send(res, 200, {
      ...summary,
      version: '0.1.0-mock', startedAt: iso(-86400000),
      setupComplete: true,
      database: { healthy: true, message: 'SQLite WAL mode, 2.1 MB' },
      syncStates: [],
      cache: {
        messages: state.messages.length, messageBytes: state.messages.length * 18240, drafts: state.drafts.size,
        uploads: state.uploads.size, uploadBytes: [...state.uploads.values()].reduce((n, u) => n + (u.size || 0), 0),
        pendingJobs: state.jobs.filter((j) => j.status === 'pending' || j.status === 'sending').length,
        failedJobs: state.jobs.filter((j) => j.status === 'failed').length,
        unresolvedAttempts: [...state.sendAttempts.values()].filter((a) => a.status === 'unknown' || a.status === 'pending').length
      },
      notifications: { pendingJobs: state.jobs.filter((j) => j.status === 'pending').length, failedJobs: state.jobs.filter((j) => j.status === 'failed').length },
      listenerDeadline: listenerDeadline || undefined
    });
  }
  if (p === '/api/maintenance/pause-workers' && method === 'POST') { workersPaused = true; return send(res, 200, { workersPaused: true }); }
  if (p === '/api/maintenance/resume-workers' && method === 'POST') { workersPaused = false; return send(res, 200, { workersPaused: false }); }
  if (p === '/api/maintenance/clear-cache' && method === 'POST') {
    const target = jsonBody.mailboxId;
    const cleared = target ? state.messages.filter((m) => m.mailboxId === target).length : state.messages.length;
    if (target) state.messages = state.messages.filter((m) => m.mailboxId !== target); else state.messages = [];
    return send(res, 200, { cleared });
  }
  if (p === '/api/maintenance/rebuild-cache' && method === 'POST') {
    if (state.messages.length === 0) state.messages = makeMessages();
    return send(res, 200, { rebuilding: true });
  }

  if (p === '/api/instance' && method === 'GET') {
    return send(res, 200, {
      listener: instanceListener, pendingListener, listenerDeadline: listenerDeadline || undefined,
      publicBaseUrl: instancePublicUrl, dataDir: instanceDataDir,
      database: { sqlitePath: '/var/lib/mail/mail.db' },
      allowlist: clone(instanceAllowlist),
      callbacks: { gmail: `${instancePublicUrl}/api/oauth/callback/gmail`, graph: `${instancePublicUrl}/api/oauth/callback/outlook` },
      oauth: { gmail: { clientId: providerState.gmail.clientId, hasSecret: providerState.gmail.hasSecret, callbackUrl: `${instancePublicUrl}/api/oauth/callback/gmail` }, graph: { clientId: providerState.graph.clientId, hasSecret: providerState.graph.hasSecret, callbackUrl: `${instancePublicUrl}/api/oauth/callback/outlook` } }
    });
  }
  if (p === '/api/instance/network' && method === 'PUT') {
    if (jsonBody.publicBaseUrl !== undefined) {
      if (jsonBody.publicBaseUrl) { try { const u = new URL(jsonBody.publicBaseUrl); if (!['http:', 'https:'].includes(u.protocol)) throw new Error(); } catch { return sendError(res, 422, 'validation_failed', 'Invalid public URL', { errors: [{ field: 'publicBaseUrl', message: 'must be an http(s) URL' }] }); } }
      instancePublicUrl = jsonBody.publicBaseUrl || '';
      providerState.gmail.callbackUrl = `${instancePublicUrl}/api/oauth/callback/gmail`;
      providerState.graph.callbackUrl = `${instancePublicUrl}/api/oauth/callback/outlook`;
    }
    if (Array.isArray(jsonBody.privateAllowlist)) instanceAllowlist = jsonBody.privateAllowlist.map((e) => ({ service: e.service, host: e.host, port: Number(e.port) }));
    return send(res, 200, {
      listener: instanceListener, pendingListener, listenerDeadline: listenerDeadline || undefined, publicBaseUrl: instancePublicUrl, dataDir: instanceDataDir,
      database: { sqlitePath: '/var/lib/mail/mail.db' }, allowlist: clone(instanceAllowlist),
      callbacks: { gmail: `${instancePublicUrl}/api/oauth/callback/gmail`, graph: `${instancePublicUrl}/api/oauth/callback/outlook` },
      oauth: { gmail: { clientId: providerState.gmail.clientId, hasSecret: providerState.gmail.hasSecret, callbackUrl: `${instancePublicUrl}/api/oauth/callback/gmail` }, graph: { clientId: providerState.graph.clientId, hasSecret: providerState.graph.hasSecret, callbackUrl: `${instancePublicUrl}/api/oauth/callback/outlook` } }
    });
  }
  if (p === '/api/instance/listener/test' && method === 'POST') {
    const host = String(jsonBody.host || '').trim(); const port = Number(jsonBody.port);
    if (!host || !Number.isInteger(port) || port < 1 || port > 65535) return send(res, 422, 'validation_failed', 'Invalid listener', { errors: [{ field: 'host', message: 'host and port required' }] });
    return send(res, 200, { ok: true, message: `${host}:${port} is available (simulated bind test)` });
  }
  if (p === '/api/instance/listener/apply' && method === 'POST') {
    const host = String(jsonBody.host || '127.0.0.1'); const port = Number(jsonBody.port || PORT);
    instanceListener = { host, port };
    pendingListener = { host, port, requestedAt: iso() };
    listenerDeadline = iso(90000);
    return send(res, 200, { ok: true, listener: instanceListener, deadline: listenerDeadline, url: `http://${host === '0.0.0.0' ? '127.0.0.1' : host}:${port}` });
  }
  if (p === '/api/instance/listener/confirm' && method === 'POST') { pendingListener = null; listenerDeadline = ''; return send(res, 200, { ok: true, listener: instanceListener }); }
  if (p === '/api/instance/data-dir' && method === 'PUT') {
    if (!workersPaused) return sendError(res, 409, 'workers_running', 'Pause workers before moving the data directory');
    if (!jsonBody.dataDir) return sendError(res, 422, 'validation_failed', 'dataDir required', { errors: [{ field: 'dataDir', message: 'required' }] });
    instanceDataDir = jsonBody.dataDir;
    return send(res, 200, { ok: true, dataDir: instanceDataDir, filesCopied: 42 });
  }

  if (p === '/api/database/test' && method === 'POST') {
    return send(res, 200, { ok: true, checks: [
      { name: 'database_file', ok: true, message: 'SQLite file is readable' },
      { name: 'database_identity', ok: true, message: 'Installation identity matched' },
      { name: 'database_schema', ok: true, message: 'Schema version compatible' }
    ] });
  }
  if (p === '/api/database/apply' && method === 'POST') {
    return send(res, 200, { ok: true, checks: [
      { name: 'database_file', ok: true, message: 'SQLite file is readable' },
      { name: 'database_identity', ok: true, message: 'Installation identity matched' },
      { name: 'database_schema', ok: true, message: 'Schema version compatible' }
    ] });
  }
  if (p === '/api/security/master-key/rotate' && method === 'POST') {
    if (jsonBody.mode === 'import' && !jsonBody.masterKey) return sendError(res, 422, 'validation_failed', 'Master key required', { errors: [{ field: 'masterKey', message: 'required' }] });
    return send(res, 200, { ok: true, fingerprint: 'SHA256:mock-rotated-fingerprint' });
  }

  if (p === '/api/attempts' && method === 'GET') {
    let attempts = [...state.sendAttempts.values()];
    if (q.get('draftId')) attempts = attempts.filter((a) => a.draftId === q.get('draftId'));
    if (q.get('mailboxId')) attempts = attempts.filter((a) => a.mailboxId === q.get('mailboxId'));
    return send(res, 200, { attempts: attempts.map(clone) });
  }
  let attM = /^\/api\/attempts\/([^/]+)$/.exec(p);
  if (attM && method === 'GET') {
    const att = state.sendAttempts.get(decodeURIComponent(attM[1]));
    if (!att) return sendError(res, 404, 'not_found', 'Attempt not found');
    return send(res, 200, { attempt: clone(att) });
  }
  attM = /^\/api\/attempts\/([^/]+)\/retry$/.exec(p);
  if (attM && method === 'POST') {
    const old = state.sendAttempts.get(decodeURIComponent(attM[1]));
    if (!old) return sendError(res, 404, 'not_found', 'Attempt not found');
    if (old.status === 'unknown' && jsonBody.confirmUnknown !== true) return sendError(res, 409, 'unknown_outcome_confirmation_required', 'Unknown attempts require explicit confirmation');
    const next = { ...old, id: uid('att'), retryOf: old.id, status: 'accepted', error: undefined, warning: undefined, failedRecipients: {}, recipientOutcomes: (old.recipientOutcomes || []).map((o) => ({ ...o, status: 'accepted', reason: undefined })), idempotencyKey: jsonBody.idempotencyKey || uid('key'), createdAt: iso(), updatedAt: iso() };
    state.sendAttempts.set(next.id, next);
    return send(res, 200, { attempt: clone(next) });
  }

  // Unmatched API
  console.warn(`[mock] unhandled API ${method} ${p}`);
  return send(res, 200, {});
}

function destMappingExists(id, destMap) {
  if (destMap && destMap[id]) return true;
  return state.destinations?.some((d) => d.id === id) ?? true;
}
function unresolvedDestinationsFor(doc, destMap) {
  const ids = new Set([...(doc.destinations || [])].map((d) => d.id));
  for (const r of doc.rules || []) for (const d of r.destinationIds || []) ids.add(d);
  return [...ids].filter((id) => !destMappingExists(id, destMap));
}

// ---------------------------------------------------------------- HTTP server
const MIME = {
  '.html': 'text/html; charset=utf-8', '.js': 'text/javascript; charset=utf-8', '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8', '.svg': 'image/svg+xml', '.png': 'image/png', '.ico': 'image/x-icon',
  '.webmanifest': 'application/manifest+json',
  '.woff2': 'font/woff2', '.woff': 'font/woff', '.txt': 'text/plain; charset=utf-8'
};

function serveStatic(req, res, url) {
  let rel = decodeURIComponent(url.pathname);
  if (rel === '/' || rel === '') rel = '/index.html';
  let file = path.normalize(path.join(DIST_DIR, rel));
  if (!file.startsWith(DIST_DIR)) { res.writeHead(403); res.end('Forbidden'); return; }
  let stat = null;
  try { stat = fs.statSync(file); } catch { /* fallthrough */ }
  if (!stat || !stat.isFile()) {
    // SPA history fallback
    if (!path.extname(rel)) file = path.join(DIST_DIR, 'index.html');
    else { res.writeHead(404, { 'Content-Type': 'text/plain' }); res.end('Not found'); return; }
  }
  try {
    const data = fs.readFileSync(file);
    res.writeHead(200, { 'Content-Type': MIME[path.extname(file)] || 'application/octet-stream', 'Cache-Control': 'no-store' });
    if (req.method === 'HEAD') res.end(); else res.end(data);
  } catch {
    res.writeHead(404, { 'Content-Type': 'text/plain' });
    res.end('Not built. Run `pnpm build` in web/ first.');
  }
}

const server = http.createServer(async (req, res) => {
  try {
    const url = new URL(req.url || '/', `http://${req.headers.host || `${HOST}:${PORT}`}`);
    // mock control
    if (url.pathname === '/__mock/event' && req.method === 'POST') {
      const event = await readBody(req);
      if (event?.kind === 'disconnect') {
        for (const stream of liveClients) stream.end();
      } else emitLive(event);
      return send(res, 200, { clients: liveClients.size });
    }
    if (url.pathname === '/__mock/state') return send(res, 200, { mode, sessionAuth, setupComplete, workersPaused, drafts: state.drafts.size, messages: state.messages.length });
    if (url.pathname === '/__mock/reset' && req.method === 'POST') {
      state = initialState(); globalOverrides = {}; mailboxOverrides = {}; workersPaused = false; pendingListener = null; listenerDeadline = '';
      aiConfig = { ...defaultAIConfig }; aiSummaries.clear();
      instanceDataDir = '/var/lib/mail'; instancePublicUrl = 'https://mail.example.test'; instanceAllowlist = [{ service: 'ntfy', host: 'ntfy.example.com', port: 443 }]; instanceListener = { host: '127.0.0.1', port: PORT };
      return send(res, 200, { ok: true });
    }
    const modeM = /^\/__mock\/mode\/([a-z-]+)$/.exec(url.pathname);
    if (modeM && req.method === 'POST') {
      mode = modeM[1];
      sessionAuth = mode === 'auth';
      setupComplete = mode !== 'setup';
      setupUnlocked = false;
      if (mode === 'auth') workersPaused = false;
      return send(res, 200, { ok: true, mode, sessionAuth, setupComplete });
    }
    if (url.pathname === '/__mock/mode' && req.method === 'POST') {
      const body = await readBody(req);
      mode = body?.mode || 'auth'; sessionAuth = mode === 'auth'; setupComplete = mode !== 'setup';
      return send(res, 200, { ok: true, mode });
    }
    if (url.pathname.startsWith('/api/')) return await handleApi(req, res, url);
    if (url.pathname.startsWith('/open/')) {
      const token = decodeURIComponent(url.pathname.slice('/open/'.length));
      if (state.messages.some((m) => m.id === token)) {
        res.writeHead(302, { Location: `/?message=${encodeURIComponent(token)}` });
      } else {
        res.writeHead(302, { Location: '/?notice=message_unavailable' });
      }
      return res.end();
    }
    return serveStatic(req, res, url);
  } catch (err) {
    console.error('[mock] error', err);
    if (!res.headersSent) sendError(res, 500, 'mock_error', 'Internal server error');
    else res.end();
  }
});

server.listen(PORT, HOST, () => {
  console.log(`[mock] Mail SPA mock server on http://${HOST}:${PORT}  (dist: ${DIST_DIR})`);
});
