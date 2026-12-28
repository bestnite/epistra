<script lang="ts">
  import { onDestroy, onMount, tick } from 'svelte';
  import DOMPurify from 'dompurify';
  import {
    api, ApiError,
    type ConvertPreview, type Draft, type DraftMoveResult, type MailboxView, type SendAttempt, type SettingsResponse, type SignatureValue, type Upload
  } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode, lostFeatureLabel } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { resources } from '$lib/resources.svelte';
  import { router, type RouteState } from '$lib/router.svelte';
  import { takeComposePreload } from '$lib/compose-preload';
  import { cn, formatBytes, formatMailboxLabel, formatSenderLine, isEmail, safeNext, uuid } from '$lib/utils';
  import RichEditor from '$lib/components/RichEditor.svelte';
  import ComposeAI from '$lib/components/ComposeAI.svelte';
  import EmailChips from '$lib/components/EmailChips.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Textarea from '$lib/components/ui/Textarea.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import DropdownMenu, { type MenuItem } from '$lib/components/ui/DropdownMenu.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import ScrollArea from '$lib/components/ui/ScrollArea.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import {
    ArrowLeft, Send, Paperclip, ImagePlus, Pencil, Save, LoaderCircle, CircleAlert, CheckCircle2,
    X, Trash2, RotateCw, FileText, Image as ImageIcon, Upload as UploadIcon, Eye, Copy,
    MoreHorizontal, Ellipsis, TriangleAlert, ShieldAlert, PencilLine
  } from '@lucide/svelte';

  interface PendingUpload {
    key: string;
    kind: 'inline' | 'attachment';
    file: File;
    alt: string;
    pos: number;
    previewUrl: string;
    progress: number;
    status: 'uploading' | 'failed';
    error: string;
  }

  interface DraftPreload {
    draft: Draft;
    uploads?: Upload[];
  }

  interface LoadDraftOptions {
    preloaded?: DraftPreload | Promise<DraftPreload>;
    signature?: { html: string; text: string };
    isNew?: boolean;
  }

  let initialized = $state(false);
  let disposed = false;
  let loading = $state(true);
  let loadError = $state('');
  let busyText = $state('');

  let mailboxes = $state<MailboxView[]>([]);
  let draft = $state<Draft | null>(null);
  let version = $state(0);
  let activeDraftId = '';
  let mailboxId = $state('');
  let fromName = $state('');
  let fromEmail = $state('');
  let priority = $state<'normal' | 'high' | 'low'>('normal');
  let requestReceipt = $state(false);
  let mode = $state<'rich' | 'plain'>('rich');
  let to = $state<string[]>([]);
  let cc = $state<string[]>([]);
  let bcc = $state<string[]>([]);
  let showBcc = $state(false);
  let replyTo = $state('');
  let subject = $state('');
  let bodyHtml = $state('');
  let bodyText = $state('');
  let inlineUploadIds = $state<string[]>([]);
  let attachmentIds = $state<string[]>([]);
  let uploads = $state<Upload[]>([]);
  let imageUrls = $state<Record<string, string>>({});
  let inlineAlts = $state<Record<string, string>>({});
  let signatureAuto = $state(false);
  let signatureBaseline = $state<string | null>(null);
  let signatureOriginalText = $state('');
  let signatureOriginal = $state('');

  let richEditor = $state<any>(null);
  let bodyWrap = $state<HTMLDivElement | null>(null);
  let plainTextarea = $state<any>(null);
  let plainPolishSeq = 0;
  let plainPolishSnapshot: { key: string; scope: 'selection' | 'body'; start: number; end: number; fullText: string; suffix: string } | null = null;
  let attachmentInput = $state<HTMLInputElement | null>(null);
  let inlineInput = $state<HTMLInputElement | null>(null);

  let ready = $state(false);
  let dirty = $state(false);
  let lastSnapshot = '';
  let saving = $state(false);
  let savedAt = $state('');
  let saveError = $state('');
  let fieldErrors = $state<Record<string, string>>({});
  let autosaveDelay = $state(2);
  let signatureSenderId = '';
  let autosaveTimer: ReturnType<typeof setTimeout> | null = null;

  let pending = $state<PendingUpload[]>([]);
  let uploadSeq = 0;
  let uploadControllers = new Map<string, AbortController>();
  let ownedBlobUrls = new Set<string>();
  let previewCount = 0;
  let previewSeq = 0;
  let previewInFlight = new Map<string, { seq: number; done: Promise<void> }>();

  let toInvalid = $state(0);
  let ccInvalid = $state(0);
  let bccInvalid = $state(0);
  let firstInvalid = $state('');

  let convert = $state({
    open: false,
    target: 'plain' as 'plain' | 'rich',
    preview: null as ConvertPreview | null,
    keep: {} as Record<string, boolean>,
    busy: false,
    error: '',
    preparing: false
  });

  let conflict = $state({
    open: false,
    busy: '' as '' | 'reload' | 'copy',
    error: '',
    serverVersion: 0
  });

  let sigAsk = $state({
    open: false,
    nextId: '',
    newHtml: '',
    newText: '',
    busy: false,
    error: ''
  });

  let senderSwitching = $state(false);
  let senderError = $state('');
  let senderCustomOpen = $state(false);

  let discardOpen = $state(false);
  let discardBusy = $state(false);

  let leaveOpen = $state(false);
  let leaveBusy = $state(false);
  let pendingPopHref = '';

  let sending = $state(false);
  let sendError = $state<{ title: string; body?: string } | null>(null);
  let sendResult = $state<{ open: boolean; attempt: SendAttempt | null }>({ open: false, attempt: null });
  let retryConfirm = $state(false);
  let sendRetrying = $state(false);
  let draftRetired = $state<'' | 'sent' | 'discarded'>('');
  let attemptWatchSeq = 0;
  let attemptWatchTimer: ReturnType<typeof setTimeout> | null = null;
  let lastSendKey = '';
  let sendSeq = 0;
  let mediaQuery: MediaQueryList | null = null;
  let isNarrow = $state(false);

  const selectedMailbox = $derived(mailboxes.find((m) => m.id === mailboxId) || null);
  const defaultSenderName = $derived(selectedMailbox ? selectedMailbox.displayName || selectedMailbox.name : '');
  const defaultSenderEmail = $derived(selectedMailbox?.email || '');
  const effectiveSenderName = $derived(fromName.trim() || defaultSenderName);
  const effectiveSenderEmail = $derived(fromEmail.trim() || defaultSenderEmail);
  const fromLine = $derived.by(() => {
    if (!effectiveSenderName && !effectiveSenderEmail) return '';
    return formatSenderLine(effectiveSenderName, effectiveSenderEmail);
  });
  const fromNameError = $derived(/[\r\n]/.test(fromName) ? t('compose.fromNameNewline') : '');
  const fromEmailError = $derived.by(() => {
    if (/[\r\n]/.test(fromEmail)) return t('compose.fromEmailNewline');
    const value = fromEmail.trim();
    if (value && !isEmail(value)) return t('compose.fromEmailInvalid', { value });
    return '';
  });
  const priorityOptions = $derived([
    { value: 'normal', label: t('compose.priorityNormal') },
    { value: 'high', label: t('compose.priorityHigh') },
    { value: 'low', label: t('compose.priorityLow') }
  ]);
  const uploadMap = $derived.by(() => Object.fromEntries(uploads.map((u) => [u.id, u])) as Record<string, Upload>);
  const inlineUploads = $derived(inlineUploadIds.map((id) => uploadMap[id]).filter((u): u is Upload => Boolean(u)));
  const attachmentUploads = $derived(attachmentIds.map((id) => uploadMap[id]).filter((u): u is Upload => Boolean(u)));
  const uploadsBlocking = $derived(pending.length > 0 || inlineUploads.length !== inlineUploadIds.length || attachmentUploads.length !== attachmentIds.length);
  const uploadsBlockReason = $derived(
    pending.length > 0
      ? t('compose.sendBlockedPending')
      : inlineUploads.length !== inlineUploadIds.length || attachmentUploads.length !== attachmentIds.length
        ? t('compose.sendBlockedUploads')
        : ''
  );
  const mailboxOptions = $derived(mailboxes.map((m) => ({ value: m.id, label: formatMailboxLabel(m.name, m.email) })));
  const sendBlockReason = $derived.by(() => {
    if (sending) return t('compose.sending');
    if (!ready && draft) return t('compose.loadingDraft');
    if (senderSwitching) return t('compose.senderSwitching');
    if (!mailboxId || !draft) return t('compose.sendBlockedMailbox');
    if (fromNameError || fromEmailError) return fromNameError || fromEmailError;
    if (uploadsBlocking) return uploadsBlockReason || t('compose.sendBlockedUploads');
    if (toInvalid + ccInvalid + bccInvalid > 0) return t('compose.invalidRecipient', { value: firstInvalid || '…' });
    if (to.length === 0) return t('compose.toRequired');
    if (conflict.open) return t('compose.sendBlockedConflict');
    return '';
  });
  const sendDisabled = $derived(Boolean(sendBlockReason) || convert.busy || Boolean(convert.preparing));
  const convLost = $derived(convert.preview?.lostFormatting || []);
  const convInline = $derived(convert.preview?.inlineImages || []);

  onMount(() => {
    mediaQuery = window.matchMedia('(max-width: 820px)');
    isNarrow = mediaQuery.matches;
    const onMq = (e: MediaQueryListEvent) => { isNarrow = e.matches; };
    mediaQuery.addEventListener('change', onMq);
    window.addEventListener('beforeunload', onBeforeUnload);
    const releasePopGuard = router.setPopStateGuard(onBeforePopState);
    void init();
    return () => {
      mediaQuery?.removeEventListener('change', onMq);
      window.removeEventListener('beforeunload', onBeforeUnload);
      releasePopGuard();
      pendingPopHref = '';
    };
  });

  onDestroy(() => {
    disposed = true;
    bumpPreviewGeneration();
    sendSeq += 1;
    clearAttemptWatch();
    clearAutosave();
    pendingPopHref = '';
    for (const c of uploadControllers.values()) c.abort();
    uploadControllers.clear();
    for (const u of ownedBlobUrls) {
      try { URL.revokeObjectURL(u); } catch { /* ignore */ }
    }
    ownedBlobUrls.clear();
  });

  function onBeforeUnload(e: BeforeUnloadEvent) {
    if (dirty || saving || sending || senderSwitching) {
      e.preventDefault();
      e.returnValue = '';
    }
  }

  function onBeforePopState(_from: RouteState, to: RouteState): boolean {
    if (!initialized || !draft || !ready) return true;
    // A sender switch that is already writing to the server must finish before
    // the page can be left; no extra dialog is needed while it is in flight.
    if (senderSwitching) return false;
    if (!dirty && !saving && (draft.id || !hasComposeContent())) return true;
    if (leaveOpen) return false;
    pendingPopHref = to.href;
    leaveOpen = true;
    return false;
  }

  function snapshotValue(): string {
    return JSON.stringify({
      id: activeDraftId,
      mailboxId,
      fromName,
      fromEmail,
      priority,
      requestReceipt,
      mode,
      to,
      cc,
      bcc,
      replyTo,
      subject,
      bodyHtml,
      bodyText,
      inlineUploadIds,
      attachmentIds,
      signatureAuto,
      showBcc: false
    });
  }

  $effect(() => {
    const snap = snapshotValue();
    if (!ready || !draft) return;
    if (snap === lastSnapshot) return;
    lastSnapshot = snap;
    if (!draft.id && !hasComposeContent()) {
      dirty = false;
      savedAt = '';
      saveError = '';
      clearAutosave();
      return;
    }
    dirty = true;
    savedAt = '';
    scheduleAutosave();
  });

  $effect(() => {
    const _urlId = router.route.query.get('id') || '';
    if (!initialized) return;
    void _urlId;
  });

  // Browser navigation to another draft id while this page stays mounted.
  let lastUrlDraftId = '';
  $effect(() => {
    const id = router.route.query.get('id') || '';
    if (!initialized) return;
    if (id === lastUrlDraftId) return;
    lastUrlDraftId = id;
    if (id && id !== activeDraftId) {
      void loadDraft(id);
    }
  });

  function clearAutosave() {
    if (autosaveTimer) {
      clearTimeout(autosaveTimer);
      autosaveTimer = null;
    }
  }

  function scheduleAutosave() {
    clearAutosave();
    if (senderSwitching || autosaveDelay <= 0 || conflict.open) return;
    autosaveTimer = setTimeout(() => {
      autosaveTimer = null;
      if (dirty && ready && draft && !saving && !senderSwitching && !conflict.open) void saveDraft({ manual: false });
    }, autosaveDelay * 1000);
  }

  function scheduleAutosaveAfterFailure(err: unknown) {
    if (!dirty || !ready || !draft || senderSwitching || conflict.open) return;
    if (err instanceof ApiError) {
      // 409 (conflict dialog), 422 (field validation), 401 and other 4xx are not retryable by a timer.
      if (err.status >= 400 && err.status < 500) return;
    }
    scheduleAutosave();
  }

  function settingsValue(resp: SettingsResponse | null | undefined, key: string, fallback: unknown): unknown {
    const item = resp?.snapshot?.items?.[key];
    if (item && item.value !== undefined) return item.value;
    const def = resp?.definitions?.find((d) => d.key === key);
    if (def && def.value !== undefined) return def.value;
    return fallback;
  }

  function sortMailboxes(list: MailboxView[]): MailboxView[] {
    return [...list].sort((a, b) => (a.sortOrder || 0) - (b.sortOrder || 0));
  }

  function applyGlobalSettings(resp: SettingsResponse | null): string {
    if (!resp) return '';
    const rawDelay = Number(settingsValue(resp, 'compose.autosaveDelaySeconds', 2));
    autosaveDelay = Number.isFinite(rawDelay) ? Math.max(0, Math.min(30, Math.round(rawDelay))) : 2;
    return String(settingsValue(resp, 'compose.defaultMailboxId', '') || '');
  }

  function draftUsesUploads(d: Draft): boolean {
    return Boolean(
      (d.inlineUploadIds && d.inlineUploadIds.length > 0) ||
      (d.attachmentIds && d.attachmentIds.length > 0) ||
      /data-upload-id\s*=/i.test(d.bodyHtml || '') ||
      /data-upload-id\s*=/i.test(d.quoteHtml || '')
    );
  }

  function signatureFromSettings(resp: SettingsResponse | null | undefined): SignatureValue {
    const empty: SignatureValue = { html: '', text: '', inlineUploadIds: [] };
    if (!resp) return empty;
    let value = settingsValue(resp, 'compose.signature', null);
    if (typeof value === 'string') {
      try { value = JSON.parse(value); } catch { value = null; }
    }
    if (!value || typeof value !== 'object') return empty;
    const v = value as Partial<SignatureValue>;
    return normalizeSignature({
      html: typeof v.html === 'string' ? v.html : '',
      text: typeof v.text === 'string' ? v.text : '',
      inlineUploadIds: Array.isArray(v.inlineUploadIds) ? v.inlineUploadIds : []
    });
  }

  function normalizeSignature(raw: SignatureValue): SignatureValue {
    let html = sanitizeSignatureHTML(raw.html || '');
    let text = (raw.text || '').replace(/\r\n?/g, '\n').replace(/\n+$/, '');
    if (!html.trim() && text.trim()) html = signatureHTMLFromText(text);
    if (!text.trim() && html.trim()) text = htmlTextFromHTML(html);
    return { html, text, inlineUploadIds: Array.isArray(raw.inlineUploadIds) ? raw.inlineUploadIds : [] };
  }

  function sanitizeSignatureHTML(raw: string): string {
    if (!raw || !raw.trim()) return '';
    try {
      const clean = DOMPurify.sanitize(raw, {
        ALLOWED_TAGS: ['p', 'br', 'div', 'span', 'strong', 'b', 'em', 'i', 'u', 's', 'a', 'ul', 'ol', 'li', 'blockquote', 'table', 'thead', 'tbody', 'tr', 'td', 'th', 'h1', 'h2', 'h3', 'h4', 'img', 'hr', 'sub', 'sup', 'code', 'pre'],
        ALLOWED_ATTR: ['href', 'title', 'target', 'rel', 'class', 'style', 'src', 'alt', 'width', 'height', 'colspan', 'rowspan', 'data-upload-id']
      });
      const doc = new DOMParser().parseFromString(`<div id="r">${clean}</div>`, 'text/html');
      const root = doc.getElementById('r');
      if (!root) return '';
      root.querySelectorAll('img').forEach((img) => {
        if (!img.getAttribute('data-upload-id')) {
          img.remove();
          return;
        }
        img.removeAttribute('src');
      });
      return root.innerHTML;
    } catch {
      return '';
    }
  }

  function signatureHTMLFromText(text: string): string {
    if (!text || !text.trim()) return '';
    return text.replace(/\r\n?/g, '\n').split('\n').map((line) => {
      if (!line) return '<p><br></p>';
      const safe = line.replace(/[&<>"']/g, (ch) => (
        ch === '&' ? '&amp;' : ch === '<' ? '&lt;' : ch === '>' ? '&gt;' : ch === '"' ? '&quot;' : '&#39;'
      ));
      return `<p>${safe}</p>`;
    }).join('');
  }

  function signatureBlockHTML(html: string): string {
    return html ? `<div data-mail-signature="auto" class="mail-signature-block">${html}</div>` : '';
  }

  function splitTrailingText(text: string, suffix: string): { body: string; suffix: string } {
    if (!suffix) return { body: text, suffix: '' };
    if (text === suffix) return { body: '', suffix };
    if (!text.endsWith(suffix)) return { body: text, suffix: '' };
    const prefix = text.slice(0, text.length - suffix.length);
    const trailing = prefix.match(/\s*$/)?.[0] ?? '';
    return {
      body: prefix.slice(0, prefix.length - trailing.length),
      suffix: trailing + suffix
    };
  }

  function splitPlainSignatureFrom(text: string): { body: string; suffix: string } {
    if (signatureAuto && signatureOriginalText) {
      if (text === signatureOriginalText) {
        return { body: '', suffix: `\n${signatureOriginalText}` };
      }
      const signatureSuffix = text.endsWith(`\n${signatureOriginalText}`)
        ? `\n${signatureOriginalText}`
        : text.endsWith(signatureOriginalText)
          ? signatureOriginalText
          : null;
      if (signatureSuffix !== null) {
        const prefix = text.slice(0, text.length - signatureSuffix.length);
        const trailing = prefix.match(/\s*$/)?.[0] ?? '';
        return {
          body: prefix.slice(0, prefix.length - trailing.length),
          suffix: trailing + signatureSuffix
        };
      }
    }
    return { body: text, suffix: '' };
  }

  function splitPlainQuote(text: string): { body: string; suffix: string } {
    const quoted = draft?.quoteText || '';
    const exact = splitTrailingText(text, quoted);
    if (exact.suffix) return exact;
    if (!quoted && !draft?.inReplyTo && !draft?.quoteHtml) return { body: text, suffix: '' };
    const lines = text.split('\n');
    let start = lines.length;
    let sawQuote = false;
    for (let i = lines.length - 1; i >= 0; i -= 1) {
      const line = lines[i];
      if (line.startsWith('>')) {
        sawQuote = true;
        start = i;
        continue;
      }
      if (line.trim() === '' && sawQuote) {
        start = i;
        continue;
      }
      if (sawQuote && /^(On .+ wrote:|Forwarded message:)\s*$/i.test(line)) start = i;
      break;
    }
    if (!sawQuote || start >= lines.length) return { body: text, suffix: '' };
    let offset = 0;
    for (let i = 0; i < start; i += 1) offset += lines[i].length + 1;
    const prefix = text.slice(0, offset);
    const trailing = prefix.match(/\s*$/)?.[0] ?? '';
    return {
      body: prefix.slice(0, prefix.length - trailing.length),
      suffix: trailing + text.slice(offset)
    };
  }

  function splitPlainAuthored(text: string): { body: string; suffix: string } {
    const quote = splitPlainQuote(text);
    const signature = splitPlainSignatureFrom(quote.body);
    return { body: signature.body, suffix: signature.suffix + quote.suffix };
  }

  function joinPlainWithSignature(body: string, suffix: string): string {
    if (!suffix) return body;
    return body + (suffix.startsWith('\n') ? suffix : `\n${suffix}`);
  }

  function aiWriteContext(): { subject: string; quote: string } {
    let quote = draft?.quoteText || '';
    if (!quote.trim() && draft?.quoteHtml?.trim()) quote = htmlTextFromHTML(draft.quoteHtml);
    return { subject, quote };
  }

  function aiInsertWrite(text: string): void {
    if (mode === 'rich') {
      if (!richEditor) return;
      if (!richHtmlHasContent(bodyHtml)) richEditor.replaceBodyKeepSignature(text);
      else richEditor.insertBlocksBeforeSignature(text);
      return;
    }
    const { body, suffix } = splitPlainAuthored(bodyText);
    const last = body.search(/\s*$/);
    const base = last >= 0 ? body.slice(0, last) : body;
    const combined = base ? `${base}\n\n${text}` : text;
    bodyText = joinPlainWithSignature(combined, suffix);
  }

  function aiReplaceWrite(text: string): void {
    if (mode === 'rich') {
      if (!richEditor) return;
      richEditor.replaceBodyKeepSignature(text);
      return;
    }
    const { suffix } = splitPlainAuthored(bodyText);
    bodyText = joinPlainWithSignature(text, suffix);
  }

  function aiPolishTarget():
    | { ok: true; key: string; text: string; scope: 'selection' | 'body'; skipped: boolean }
    | { ok: false; reason: 'empty' | 'unsupported' | 'too_long' } {
    if (mode === 'rich') {
      if (!richEditor?.polishTarget) return { ok: false, reason: 'empty' };
      const target = richEditor.polishTarget();
      if (target.unsupported) return { ok: false, reason: 'unsupported' };
      if (!target.text || !target.text.trim()) return { ok: false, reason: 'empty' };
      if (Array.from(target.text).length > 120000) return { ok: false, reason: 'too_long' };
      return {
        ok: true,
        key: target.key,
        text: target.text,
        scope: target.scope,
        skipped: Boolean(target.skipped)
      };
    }
    const el = plainTextarea?.getTextarea?.() as HTMLTextAreaElement | null;
    const selectionStart = el?.selectionStart ?? 0;
    const selectionEnd = el?.selectionEnd ?? 0;
    const fullText = bodyText;
    let scope: 'selection' | 'body' = 'body';
    let start = 0;
    let end = 0;
    let suffix = '';
    if (selectionEnd > selectionStart) {
      if (selectionEnd > fullText.length) return { ok: false, reason: 'unsupported' };
      scope = 'selection';
      start = selectionStart;
      end = selectionEnd;
    } else {
      const authored = splitPlainAuthored(fullText);
      if (!authored.body.trim()) return { ok: false, reason: 'empty' };
      start = 0;
      end = authored.body.length;
      suffix = authored.suffix;
    }
    const text = fullText.slice(start, end);
    if (!text.trim()) return { ok: false, reason: 'empty' };
    if (Array.from(text).length > 24000) return { ok: false, reason: 'too_long' };
    plainPolishSeq += 1;
    const key = `plain-polish-${plainPolishSeq}`;
    plainPolishSnapshot = { key, scope, start, end, fullText, suffix };
    return { ok: true, key, text, scope, skipped: false };
  }

  function aiApplyPolish(key: string, text: string): 'ok' | 'changed' | 'unsupported' {
    if (mode === 'rich') {
      if (!richEditor?.applyPolish) return 'changed';
      return richEditor.applyPolish(key, text);
    }
    const snapshot = plainPolishSnapshot;
    if (!snapshot || snapshot.key !== key || bodyText !== snapshot.fullText) return 'changed';
    plainPolishSnapshot = null;
    bodyText = snapshot.scope === 'selection'
      ? bodyText.slice(0, snapshot.start) + text + bodyText.slice(snapshot.end)
      : joinPlainWithSignature(text, snapshot.suffix);
    return 'ok';
  }


  function htmlTextFromHTML(html: string): string {
    if (!html || !html.trim()) return '';
    try {
      const root = new DOMParser().parseFromString(html, 'text/html').body;
      if (!root) return '';
      root.querySelectorAll('br').forEach((br) => br.replaceWith('\n'));
      root.querySelectorAll('p, div, li, blockquote, h1, h2, h3, h4, h5, h6, tr').forEach((el) => el.append('\n'));
      return (root.textContent || '')
        .replace(/\u00a0/g, ' ')
        .replace(/\r\n?/g, '\n')
        .replace(/[ \t]+\n/g, '\n')
        .replace(/\n{3,}/g, '\n\n')
        .trim();
    } catch {
      return '';
    }
  }

  function richPreviewSrcDoc(html: string): string {
    const content = html || '';
    if (/<!doctype\s+html|<html(?:\s|>|\/)/i.test(content)) return content;
    return `<!DOCTYPE html><html><head><meta charset="utf-8"><style>
      body { margin: 0; padding: 10px 12px; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif; font-size: 14px; line-height: 1.55; color: #111827; background: #ffffff; }
      p { margin: 0 0 0.6em; }
      a { color: #1d4ed8; text-decoration: underline; }
      blockquote { margin: 0.5em 0; padding-left: 0.75rem; border-left: 2px solid #d1d5db; color: #4b5563; }
      ul { list-style: disc; padding-left: 1.4rem; }
      ol { list-style: decimal; padding-left: 1.4rem; }
      table { border-collapse: collapse; width: 100%; margin: 0.5em 0; }
      th, td { border: 1px solid #d1d5db; padding: 0.375rem; vertical-align: top; }
    </style></head><body>${content}</body></html>`;
  }

  function richHtmlHasContent(html: string): boolean {
    if (!html || !html.trim()) return false;
    try {
      const root = new DOMParser().parseFromString(html, 'text/html').body;
      if (!root) return false;
      root.querySelectorAll('[data-mail-signature]').forEach((node) => node.remove());
      if ((root.textContent || '').replace(/\u00a0/g, ' ').trim()) return true;
      return Boolean(root.querySelector('img[data-upload-id], table, hr, blockquote'));
    } catch {
      return true;
    }
  }

  function bodyHasUserContent(): boolean {
    if (mode === 'rich') {
      const st = richSignatureState();
      if (st?.present && signatureAuto && signatureBaseline && st.baseline !== signatureBaseline) return true;
      return richHtmlHasContent(bodyHtml);
    }
    const text = bodyText.replace(/\r\n?/g, '\n');
    const trimmed = text.trimEnd();
    if (!trimmed.trim()) return false;
    const sig = signatureAuto ? signatureOriginalText.replace(/\r\n?/g, '\n').trimEnd() : '';
    if (sig && trimmed.endsWith(sig)) {
      return trimmed.slice(0, trimmed.length - sig.length).trim().length > 0;
    }
    return true;
  }

  function hasComposeContent(): boolean {
    if (!draft) return false;
    if (draft.inReplyTo || draft.quoteHtml || draft.quoteText || draft.unsubscribeDraft) return true;
    if (to.some((v) => v.trim()) || cc.some((v) => v.trim()) || bcc.some((v) => v.trim())) return true;
    if (subject.trim() || replyTo.trim()) return true;
    if (attachmentIds.length > 0 || inlineUploadIds.length > 0) return true;
    return bodyHasUserContent();
  }

  function composeNewHref(chosen: string): string {
    const qs = new URLSearchParams();
    if (chosen) qs.set('mailboxId', chosen);
    const back = draftsReturnHref();
    if (back) qs.set('returnTo', back);
    const value = qs.toString();
    return value ? `/compose?${value}` : '/compose';
  }

  async function init() {
    loading = true;
    loadError = '';
    const urlId = router.route.query.get('id') || '';
    const paramMailbox = router.route.query.get('mailboxId') || '';
    const preload = urlId ? takeComposePreload(urlId) : undefined;
    const draftPromise = urlId
      ? (preload ? Promise.resolve(preload) : api.drafts.get(urlId))
      : null;
    if (draftPromise) void draftPromise.catch(() => {});
    try {
      // Reuse cached metadata when available; otherwise load it in parallel
      // with an existing draft request instead of serializing both phases.
      const cachedMailboxes = resources.mailboxes;
      if (cachedMailboxes) mailboxes = sortMailboxes(cachedMailboxes);
      const cachedSettings = resources.peekSettings();
      const metadata = Promise.all([
        resources.getMailboxes().catch(() => [] as MailboxView[]),
        resources.getSettings().catch(() => null)
      ]);
      // When the sender is explicit, expired metadata can refresh alongside
      // draft creation. Do not choose a stale default on the user's behalf.
      const useSnapshot = cachedMailboxes && cachedSettings && (urlId || cachedMailboxes.some((m) => m.id === paramMailbox));
      const [list, globalSettings] = useSnapshot ? [cachedMailboxes, cachedSettings] : await metadata;
      if (useSnapshot) void metadata.then(([next, settings]) => {
        if (disposed) return;
        mailboxes = sortMailboxes(next);
        applyGlobalSettings(settings);
      });
      if (disposed) return;
      mailboxes = sortMailboxes(list);
      const defaultMailbox = applyGlobalSettings(globalSettings);
      initialized = true;
      if (urlId) {
        lastUrlDraftId = urlId;
        if (draftPromise) {
          await loadDraft(urlId, {
            preloaded: draftPromise,
            signature: preload?.signature,
            isNew: Boolean(preload)
          });
        }
        return;
      }
      let chosen = '';
      if (paramMailbox && mailboxes.some((m) => m.id === paramMailbox)) chosen = paramMailbox;
      else if (defaultMailbox && mailboxes.some((m) => m.id === defaultMailbox)) chosen = defaultMailbox;
      else if (mailboxes.length === 1) chosen = mailboxes[0].id;
      mailboxId = chosen;
      if (chosen) {
        await startLocalDraft(chosen);
      } else {
        loading = false;
      }
    } catch (err) {
      loading = false;
      loadError = localizeError(err);
    } finally {
      initialized = true;
    }
  }

  function unwrapDraft(raw: unknown): Draft | null {
    if (!raw || typeof raw !== 'object') return null;
    const obj = raw as { draft?: Draft } & Partial<Draft>;
    return (obj.draft ?? (obj as Draft)) || null;
  }

  function normalizedDraft(d: Draft): Draft {
    return {
      ...d,
      to: d.to || [],
      cc: d.cc || [],
      bcc: d.bcc || [],
      mode: d.mode === 'plain' ? 'plain' : 'rich',
      version: typeof d.version === 'number' ? d.version : 1,
      inlineUploadIds: d.inlineUploadIds || [],
      attachmentIds: d.attachmentIds || [],
      bodyHtml: d.bodyHtml || '',
      bodyText: d.bodyText || '',
      subject: d.subject || '',
      replyTo: d.replyTo || '',
      fromName: typeof d.fromName === 'string' ? d.fromName : '',
      fromEmail: typeof d.fromEmail === 'string' ? d.fromEmail : '',
      priority: d.priority === 'high' || d.priority === 'low' ? d.priority : 'normal',
      requestReceipt: Boolean(d.requestReceipt)
    };
  }

  function bumpPreviewGeneration() {
    previewSeq += 1;
    previewInFlight.clear();
  }

  function revokeAllBlobs() {
    bumpPreviewGeneration();
    for (const u of ownedBlobUrls) {
      try { URL.revokeObjectURL(u); } catch { /* ignore */ }
    }
    ownedBlobUrls.clear();
    imageUrls = {};
  }

  function revokeImageUrls() {
    bumpPreviewGeneration();
    for (const u of Object.values(imageUrls)) {
      if (!ownedBlobUrls.has(u)) continue;
      ownedBlobUrls.delete(u);
      try { URL.revokeObjectURL(u); } catch { /* ignore */ }
    }
    imageUrls = {};
  }

  function extractAlts(html: string): Record<string, string> {
    const out: Record<string, string> = {};
    try {
      const root = new DOMParser().parseFromString(html, 'text/html').body;
      root?.querySelectorAll('img[data-upload-id]').forEach((img) => {
        const id = img.getAttribute('data-upload-id');
        if (id) out[id] = img.getAttribute('alt') || '';
      });
    } catch { /* ignore */ }
    return out;
  }

  async function loadUploadPreviews(ids: string[]) {
    const token = previewSeq;
    if (disposed) return;
    const queue: string[] = [];
    const pending: Promise<void>[] = [];
    const seen = new Set<string>();
    for (const id of ids) {
      if (!id || seen.has(id) || imageUrls[id]) continue;
      seen.add(id);
      const existing = previewInFlight.get(id);
      if (existing && existing.seq === token) {
        pending.push(existing.done);
        continue;
      }
      queue.push(id);
    }
    if (queue.length === 0) {
      await Promise.all(pending);
      return;
    }
    let next = 0;
    const worker = async () => {
      while (next < queue.length) {
        if (disposed || token !== previewSeq) return;
        const id = queue[next++];
        if (imageUrls[id]) continue;
        const existing = previewInFlight.get(id);
        if (existing && existing.seq === token) {
          await existing.done;
          continue;
        }
        let settle!: () => void;
        const done = new Promise<void>((resolve) => { settle = resolve; });
        const entry = { seq: token, done };
        previewInFlight.set(id, entry);
        try {
          const blob = await api.uploads.contentBlob(id);
          const url = URL.createObjectURL(blob);
          if (disposed || token !== previewSeq) {
            try { URL.revokeObjectURL(url); } catch { /* ignore */ }
            return;
          }
          if (imageUrls[id]) {
            try { URL.revokeObjectURL(url); } catch { /* ignore */ }
            continue;
          }
          ownedBlobUrls.add(url);
          imageUrls = { ...imageUrls, [id]: url };
        } catch {
          // leave placeholder empty
        } finally {
          if (previewInFlight.get(id) === entry) previewInFlight.delete(id);
          settle();
        }
      }
    };
    await Promise.all([
      ...pending,
      ...Array.from({ length: Math.min(4, queue.length) }, () => worker())
    ]);
  }

  async function loadDraft(id: string, opts: LoadDraftOptions = {}) {
    const token = ++sendSeq;
    loading = true;
    busyText = '';
    loadError = '';
    draftRetired = '';
    ready = false;
    leaveOpen = false;
    leaveBusy = false;
    pendingPopHref = '';
    senderSwitching = false;
    senderError = '';
    sending = false;
    sendRetrying = false;
    sendResult = { open: false, attempt: null };
    sendError = null;
    clearAttemptWatch();
    clearAutosave();
    abortAllPending();
    revokeAllBlobs();
    try {
      const preloaded = await (opts.preloaded ?? api.drafts.get(id));
      if (token !== sendSeq) return;
      const raw = unwrapDraft(preloaded);
      if (!raw) throw new Error('draft');
      let d = normalizedDraft(raw);
      if (d.status && d.status !== 'draft') {
        markDraftRetired(d.status);
        return;
      }
      let uploadList = preloaded.uploads;
      // Older servers omit the create enrichment fields. Fetch only what the
      // new draft actually references, and never load send history for it.
      if (uploadList === undefined && opts.isNew && draftUsesUploads(d)) {
        const full = await api.drafts.get(id);
        if (token !== sendSeq) return;
        const latestRaw = unwrapDraft(full);
        if (latestRaw) {
          const latest = normalizedDraft(latestRaw);
          if (latest.status && latest.status !== 'draft') {
            markDraftRetired(latest.status);
            return;
          }
          d = latest;
        }
        uploadList = full.uploads;
      }
      if (!uploadList) uploadList = [];
      draft = d;
      activeDraftId = d.id;
      version = d.version;
      mailboxId = d.mailboxId;
      mode = d.mode;
      fromName = d.fromName || '';
      fromEmail = d.fromEmail || '';
      senderCustomOpen = false;
      priority = d.priority === 'high' || d.priority === 'low' ? d.priority : 'normal';
      requestReceipt = Boolean(d.requestReceipt);
      to = (d.to || []).map((a) => a.email);
      cc = (d.cc || []).map((a) => a.email);
      bcc = (d.bcc || []).map((a) => a.email);
      showBcc = bcc.length > 0;
      replyTo = d.replyTo || '';
      subject = d.subject || '';
      bodyHtml = d.bodyHtml || '';
      bodyText = d.bodyText || '';
      uploads = uploadList;
      const inlineFromDraft = d.inlineUploadIds || [];
      const inlineFromUploads = uploads.filter((u) => u.inline).map((u) => u.id);
      inlineUploadIds = inlineFromDraft.length ? inlineFromDraft : inlineFromUploads;
      const attFromDraft = d.attachmentIds || [];
      const attFromUploads = uploads.filter((u) => !u.inline).map((u) => u.id);
      attachmentIds = attFromDraft.length ? attFromDraft : attFromUploads;
      signatureAuto = Boolean(d.signatureAuto);
      signatureBaseline = null;
      inlineAlts = extractAlts(bodyHtml);
      loadError = '';
      loading = false;
      await tick();
      await tick();
      if (token !== sendSeq) return;
      if (mode === 'rich') {
        const st = richEditor?.signatureState();
        signatureBaseline = st?.baseline ?? null;
      }
      const signaturePromise: Promise<{ html: string; text: string }> = opts.signature
        ? Promise.resolve(normalizeSignature({
            html: opts.signature.html || '',
            text: opts.signature.text || '',
            inlineUploadIds: []
          }))
        : fetchSignature(mailboxId);
      const historyPromise = opts.isNew
        ? Promise.resolve(null)
        : api.attempts.list({ draftId: d.id, limit: 20 }).catch(() => null);
      const [sig, attemptRes] = await Promise.all([
        signaturePromise,
        historyPromise
      ]);
      if (token !== sendSeq) return;
      signatureOriginal = sig.html || '';
      signatureOriginalText = sig.text || '';
      signatureSenderId = mailboxId;
      void loadUploadPreviews(inlineUploadIds);
      lastSnapshot = snapshotValue();
      dirty = false;
      ready = true;
      if (!opts.isNew) restoreDraftSendState(attemptRes?.attempts || [], d.version);
    } catch (err) {
      if (token !== sendSeq) return;
      loading = false;
      loadError = t('compose.loadDraftError', { reason: localizeError(err) });
    }
  }

  async function startLocalDraft(chosen: string) {
    const token = ++sendSeq;
    mailboxId = chosen;
    loading = true;
    loadError = '';
    draftRetired = '';
    ready = false;
    busyText = '';
    leaveOpen = false;
    leaveBusy = false;
    pendingPopHref = '';
    senderSwitching = false;
    senderError = '';
    sending = false;
    sendRetrying = false;
    sendResult = { open: false, attempt: null };
    sendError = null;
    discardOpen = false;
    conflict.open = false;
    conflict.busy = '';
    conflict.error = '';
    convert.open = false;
    convert.preview = null;
    convert.preparing = false;
    clearAttemptWatch();
    clearAutosave();
    abortAllPending();
    revokeAllBlobs();
    const settingsResp = await resources.getSettings(chosen).catch(() => resources.peekSettings(chosen));
    if (token !== sendSeq) return;
    const rawMode = String(settingsValue(settingsResp, 'compose.mode', 'rich') || 'rich').toLowerCase();
    const nextMode: 'rich' | 'plain' = rawMode === 'plain' ? 'plain' : 'rich';
    const sig = signatureFromSettings(settingsResp);
    mailboxId = chosen;
    mode = nextMode;
    fromName = '';
    fromEmail = '';
    senderCustomOpen = false;
    priority = 'normal';
    requestReceipt = false;
    to = [];
    cc = [];
    bcc = [];
    showBcc = false;
    replyTo = '';
    subject = '';
    bodyHtml = '';
    bodyText = '';
    inlineUploadIds = [];
    attachmentIds = [];
    uploads = [];
    imageUrls = {};
    inlineAlts = {};
    signatureAuto = false;
    signatureBaseline = null;
    signatureOriginal = sig.html || '';
    signatureOriginalText = sig.text || '';
    signatureSenderId = chosen;
    dirty = false;
    savedAt = '';
    saveError = '';
    fieldErrors = {};
    if (nextMode === 'rich' && sig.html) bodyHtml = signatureBlockHTML(sig.html);
    draft = normalizedDraft({
      id: '',
      mailboxId: chosen,
      version: 0,
      mode: nextMode,
      status: 'draft',
      createdAt: '',
      updatedAt: ''
    } as Draft);
    activeDraftId = '';
    version = 0;
    loading = false;
    await tick();
    await tick();
    if (token !== sendSeq) return;
    if (nextMode === 'rich') {
      if (bodyHtml) {
        signatureBaseline = richEditor?.signatureState?.()?.baseline ?? null;
        signatureAuto = Boolean(signatureBaseline);
        void loadUploadPreviews(sig.inlineUploadIds);
      } else {
        signatureBaseline = null;
        signatureAuto = false;
      }
    } else if (sig.text) {
      bodyText = sig.text;
      signatureAuto = true;
      signatureOriginalText = sig.text;
    }
    await tick();
    if (token !== sendSeq) return;
    lastSnapshot = snapshotValue();
    dirty = false;
    ready = true;
  }

  async function ensureServerDraft(): Promise<boolean> {
    if (!draft) return false;
    if (draft.id) return true;
    const resp = await api.drafts.create({ mailboxId, mode });
    const created = unwrapDraft(resp);
    if (!created || !created.id) throw new Error('draft');
    draft = normalizedDraft({
      ...draft,
      id: created.id,
      version: typeof created.version === 'number' ? created.version : 1,
      status: created.status || 'draft',
      createdAt: created.createdAt || draft.createdAt,
      updatedAt: created.updatedAt || draft.updatedAt
    });
    version = draft.version;
    activeDraftId = draft.id;
    lastUrlDraftId = draft.id;
    lastSnapshot = snapshotValue();
    router.navigate(composeHref(draft.id), { replace: true });
    return true;
  }

  async function fetchSignature(mid: string): Promise<SignatureValue> {
    const empty: SignatureValue = { html: '', text: '', inlineUploadIds: [] };
    if (!mid) return empty;
    try {
      return signatureFromSettings(await resources.getSettings(mid));
    } catch {
      return signatureFromSettings(resources.peekSettings(mid));
    }
  }

  function buildPayload(expectedVersion: number) {
    const toAddr = to.map((email) => ({ email }));
    const ccAddr = cc.map((email) => ({ email }));
    const bccAddr = bcc.map((email) => ({ email }));
    return {
      expectedVersion,
      mailboxId,
      mode,
      to: toAddr,
      cc: ccAddr,
      bcc: bccAddr,
      replyTo: replyTo.trim(),
      fromName: fromName.trim(),
      fromEmail: fromEmail.trim(),
      priority,
      requestReceipt,
      subject,
      bodyHtml: mode === 'rich' ? bodyHtml : '',
      bodyText: mode === 'plain' ? bodyText : '',
      inlineUploadIds: [...inlineUploadIds],
      attachmentIds: [...attachmentIds],
      signatureAuto,
      inReplyTo: draft?.inReplyTo || undefined,
      references: draft?.references || undefined,
      quoteHtml: draft?.quoteHtml || undefined,
      quoteText: draft?.quoteText || undefined,
      unsubscribeDraft: draft?.unsubscribeDraft || undefined
    };
  }

  async function saveDraft(opts: { manual?: boolean; force?: boolean } = {}): Promise<boolean> {
    if (!draft) return false;
    if (saving || conflict.open) return false;
    if (!mailboxId) {
      saveError = t('compose.mailboxRequired');
      return false;
    }
    if (!dirty && !opts.force) return true;
    if (!draft.id && !hasComposeContent()) return true;
    clearAutosave();
    saving = true;
    saveError = '';
    fieldErrors = {};
    try {
      if (!draft.id) {
        const created = await ensureServerDraft();
        if (!created) return false;
      }
      const targetId = draft.id;
      if (!targetId) return false;
      const snap = snapshotValue();
      const payload = buildPayload(version);
      const res = await api.drafts.update(targetId, payload);
      const updated = unwrapDraft(res);
      if (!updated) throw new Error('draft');
      const merged = normalizedDraft({ ...draft, ...updated, mailboxId, mode, to: payload.to, cc: payload.cc, bcc: payload.bcc, fromName: payload.fromName, fromEmail: payload.fromEmail, priority: payload.priority, requestReceipt: payload.requestReceipt, subject, replyTo: payload.replyTo, bodyHtml: payload.bodyHtml, bodyText: payload.bodyText, inlineUploadIds, attachmentIds, signatureAuto });
      draft = merged;
      version = merged.version;
      savedAt = new Date().toISOString();
      if (snapshotValue() === snap) {
        dirty = false;
        clearAutosave();
      } else {
        dirty = true;
        scheduleAutosave();
      }
      return true;
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        conflict.open = true;
        conflict.error = '';
        conflict.busy = '';
        conflict.serverVersion = conflictVersionFrom(err.body);
        return false;
      }
      if (err instanceof ApiError && err.status === 422) {
        fieldErrors = err.fieldErrors();
        saveError = localizeApiErrorWithCode(err);
        return false;
      }
      saveError = localizeError(err);
      if (err instanceof ApiError && err.status === 401) return false;
      scheduleAutosaveAfterFailure(err);
      return false;
    } finally {
      saving = false;
    }
  }

  async function reloadLatest() {
    if (!draft || conflict.busy) return;
    conflict.busy = 'reload';
    conflict.error = '';
    try {
      const res = await api.drafts.get(draft.id);
      const raw = unwrapDraft(res);
      if (!raw) throw new Error('draft');
      const d = normalizedDraft(raw);
      if (d.status && d.status !== 'draft') {
        conflict.open = false;
        conflict.error = '';
        conflict.busy = '';
        markDraftRetired(d.status);
        return;
      }
      draft = d;
      version = d.version;
      mailboxId = d.mailboxId;
      mode = d.mode;
      fromName = d.fromName || '';
      fromEmail = d.fromEmail || '';
      senderCustomOpen = false;
      priority = d.priority === 'high' || d.priority === 'low' ? d.priority : 'normal';
      requestReceipt = Boolean(d.requestReceipt);
      to = (d.to || []).map((a) => a.email);
      cc = (d.cc || []).map((a) => a.email);
      bcc = (d.bcc || []).map((a) => a.email);
      showBcc = bcc.length > 0;
      replyTo = d.replyTo || '';
      subject = d.subject || '';
      bodyHtml = d.bodyHtml || '';
      bodyText = d.bodyText || '';
      uploads = res.uploads || [];
      inlineUploadIds = d.inlineUploadIds?.length ? d.inlineUploadIds : uploads.filter((u) => u.inline).map((u) => u.id);
      attachmentIds = d.attachmentIds?.length ? d.attachmentIds : uploads.filter((u) => !u.inline).map((u) => u.id);
      signatureAuto = Boolean(d.signatureAuto);
      conflict.open = false;
      conflict.busy = '';
      ready = false;
      await tick();
      await tick();
      if (mode === 'rich') signatureBaseline = richEditor?.signatureState()?.baseline ?? null;
      inlineAlts = extractAlts(bodyHtml);
      void loadUploadPreviews(inlineUploadIds);
      lastSnapshot = snapshotValue();
      dirty = false;
      ready = true;
      app.toast({ title: t('compose.restoreNote', { version, mode: mode === 'plain' ? t('compose.modePlain') : t('compose.modeRich') }), variant: 'success' });
    } catch (err) {
      conflict.error = localizeError(err);
      conflict.busy = '';
    }
  }

  async function saveSeparateCopy() {
    if (!draft || conflict.busy) return;
    conflict.busy = 'copy';
    conflict.error = '';
    try {
      const dupRaw = await api.drafts.duplicate(draft.id);
      const dup = unwrapDraft(dupRaw);
      if (!dup) throw new Error('draft');
      const payload = buildPayload(typeof dup.version === 'number' ? dup.version : 1);
      const updRaw = await api.drafts.update(dup.id, payload);
      const updated = unwrapDraft(updRaw) || dup;
      draft = normalizedDraft({ ...dup, ...updated, mailboxId, mode, to: payload.to, cc: payload.cc, bcc: payload.bcc, fromName: payload.fromName, fromEmail: payload.fromEmail, priority: payload.priority, requestReceipt: payload.requestReceipt, subject, replyTo: payload.replyTo, bodyHtml: payload.bodyHtml, bodyText: payload.bodyText, inlineUploadIds, attachmentIds, signatureAuto });
      version = draft.version;
      activeDraftId = draft.id;
      lastUrlDraftId = draft.id;
      conflict.open = false;
      conflict.busy = '';
      lastSnapshot = snapshotValue();
      dirty = false;
      router.navigate(composeHref(draft.id), { replace: true });
      app.toast({ title: t('compose.conflictResolvedCopy'), variant: 'success' });
    } catch (err) {
      conflict.error = localizeError(err);
      conflict.busy = '';
    }
  }

  function onConflictOpenChange(open: boolean) {
    if (!open && !conflict.busy) {
      // Keep local edits; autosave stays paused until the next edit.
      conflict.error = '';
    }
  }

  // ---------------- Signature handling ----------------
  function richSignatureState(): { present: boolean; baseline: string } | null {
    try {
      return richEditor?.signatureState?.() ?? null;
    } catch {
      return null;
    }
  }

  function signatureDetection(): { exists: boolean; untouched: boolean } {
    if (mode === 'rich') {
      const st = richSignatureState();
      const exists = Boolean(st?.present);
      const untouched = Boolean(signatureAuto && exists && signatureBaseline && st?.baseline === signatureBaseline);
      return { exists, untouched };
    }
    const text = bodyText;
    const exists = Boolean(signatureOriginalText && text.includes(signatureOriginalText));
    const untouched = Boolean(signatureAuto && exists && signatureOriginalText && text.endsWith(signatureOriginalText));
    return { exists, untouched };
  }

  function remapUploadIdAttributes(html: string, mapping: Record<string, string>): string {
    if (!html || Object.keys(mapping).length === 0) return html;
    return html.replace(
      /(data-upload-id\s*=\s*)(["'])([^"']+)\2/g,
      (match: string, prefix: string, quote: string, id: string) => {
        const next = mapping[id];
        return next ? `${prefix}${quote}${next}${quote}` : match;
      }
    );
  }

  async function applyDraftMove(nextId: string, result: DraftMoveResult) {
    const base = draft;
    if (!base) throw new Error('draft');
    const moved = unwrapDraft(result);
    if (!moved) throw new Error('draft');
    const mapping = result.uploadIdMap || {};
    const movedUploads = result.uploads || [];
    if (Object.keys(mapping).length > 0) {
      bodyHtml = remapUploadIdAttributes(bodyHtml, mapping);
      inlineUploadIds = inlineUploadIds.map((id) => mapping[id] || id);
      attachmentIds = attachmentIds.map((id) => mapping[id] || id);
      bumpPreviewGeneration();
      const nextImageUrls: Record<string, string> = {};
      for (const [id, url] of Object.entries(imageUrls)) nextImageUrls[mapping[id] || id] = url;
      imageUrls = nextImageUrls;
      void loadUploadPreviews(inlineUploadIds);
      const nextInlineAlts: Record<string, string> = {};
      for (const [id, alt] of Object.entries(inlineAlts)) nextInlineAlts[mapping[id] || id] = alt;
      inlineAlts = nextInlineAlts;
      const nextUploads = new Map<string, Upload>();
      for (const up of uploads) {
        if (!mapping[up.id]) nextUploads.set(up.id, up);
      }
      for (const up of uploads) {
        const newId = mapping[up.id];
        if (newId) nextUploads.set(newId, { ...up, id: newId, mailboxId: nextId, draftId: moved.id });
      }
      for (const up of movedUploads) nextUploads.set(up.id, up);
      uploads = [...nextUploads.values()];
    } else if (movedUploads.length > 0) {
      const nextUploads = new Map(uploads.map((up) => [up.id, up]));
      for (const up of movedUploads) nextUploads.set(up.id, up);
      uploads = [...nextUploads.values()];
    }
    // A sender override belongs to the previous mailbox identity; switching the
    // sending mailbox resets it so the new account's default identity applies.
    fromName = '';
    fromEmail = '';
    senderCustomOpen = false;
    draft = normalizedDraft({ ...base, ...moved, mailboxId: nextId, fromName: '', fromEmail: '', priority, requestReceipt });
    version = typeof moved.version === 'number' ? moved.version : version + 1;
    mailboxId = nextId;
    signatureSenderId = nextId;
  }

  async function migrateDraftMailbox(nextId: string) {
    if (!draft) throw new Error('draft');
    if (nextId === mailboxId) return;
    const draftId = draft.id;
    const expectedVersion = version;
    clearAutosave();
    let result: DraftMoveResult;
    try {
      result = await api.drafts.move(draftId, { expectedVersion, mailboxId: nextId });
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        const code = `${err.title} ${err.detail}`.toLowerCase();
        if (!code.includes('in_progress') && !code.includes('in progress')) {
          conflict.open = true;
          conflict.error = '';
          conflict.busy = '';
          conflict.serverVersion = conflictVersionFrom(err.body);
        }
      }
      throw err;
    }
    if (!draft || draft.id !== draftId) throw new Error('draft');
    await applyDraftMove(nextId, result);
  }

  async function handleSenderChange(nextId: string) {
    if (!nextId || nextId === mailboxId || senderSwitching) return;
    senderError = '';
    if (!draft) {
      router.navigate(composeNewHref(nextId), { replace: true });
      await startLocalDraft(nextId);
      return;
    }
    if (sending) return;
    if (pending.length > 0) {
      senderError = t('compose.senderSwitchPending');
      return;
    }
    senderSwitching = true;
    try {
      if (saving) {
        app.toast({ title: t('compose.draftSaving'), variant: 'warning' });
        return;
      }
      if (dirty || (!draft.id && hasComposeContent())) {
        const saved = await saveDraft({ manual: true });
        if (!saved) return;
      }
      const newSig = await fetchSignature(nextId);
      const det = signatureDetection();
      if (!det.exists) {
        await switchSender(nextId, 'none', newSig);
        return;
      }
      if (det.untouched) {
        await switchSender(nextId, 'replace', newSig);
        return;
      }
      sigAsk = { open: true, nextId, newHtml: newSig.html || '', newText: newSig.text || '', busy: false, error: '' };
    } catch (err) {
      senderError = localizeError(err);
    } finally {
      senderSwitching = false;
      if (dirty && ready && draft && !saving && !conflict.open) scheduleAutosave();
    }
  }

  function resetSender() {
    if (senderSwitching) return;
    fromName = '';
    fromEmail = '';
  }

  function fieldErrorLabel(field: string): string {
    const labels: Record<string, string> = {
      to: t('compose.to'),
      cc: t('compose.cc'),
      bcc: t('compose.bcc'),
      replyTo: t('compose.replyTo'),
      fromName: t('compose.senderName'),
      fromEmail: t('compose.senderAddress'),
      subject: t('compose.subject'),
      priority: t('compose.priority'),
      mailboxId: t('compose.from'),
      mode: t('compose.modeSwitchAria'),
      bodyHtml: t('compose.richAria'),
      bodyText: t('compose.plainLabel')
    };
    return labels[field] || field;
  }

  async function applyNewSignature(sig: SignatureValue) {
    if (mode === 'rich') {
      if (sig.html) {
        const st = richSignatureState();
        if (st?.present) {
          richEditor?.replaceSignature(sig.html, true);
        } else {
          richEditor?.insertSignature(sig.html, true);
        }
        await tick();
        signatureBaseline = richSignatureState()?.baseline ?? null;
        signatureAuto = Boolean(signatureBaseline);
      } else {
        if (richSignatureState()?.present) richEditor?.removeSignature();
        signatureBaseline = null;
        signatureAuto = false;
      }
    } else {
      const old = signatureOriginalText;
      if (old && bodyText.endsWith(old)) {
        bodyText = bodyText.slice(0, bodyText.length - old.length) + sig.text;
      } else if (!bodyText.trim() && sig.text) {
        bodyText = sig.text;
      } else if (sig.text) {
        bodyText = bodyText ? `${bodyText}\n${sig.text}` : sig.text;
      }
      signatureAuto = Boolean(sig.text);
      signatureOriginalText = sig.text;
    }
    signatureOriginal = sig.html || '';
    senderError = '';
  }

  async function switchSender(nextId: string, action: 'none' | 'replace' | 'keep', sig?: SignatureValue) {
    if (!draft) throw new Error('draft');
    const local = !draft.id;
    if (nextId !== mailboxId) {
      if (local) {
        mailboxId = nextId;
        draft = { ...draft, mailboxId: nextId };
        fromName = '';
        fromEmail = '';
        senderCustomOpen = false;
        router.navigate(composeNewHref(nextId), { replace: true });
      } else {
        await migrateDraftMailbox(nextId);
      }
    }
    if (action === 'replace' && sig) {
      await applyNewSignature(sig);
    } else if (action === 'none') {
      signatureBaseline = null;
      signatureAuto = false;
      signatureOriginal = sig?.html || '';
      signatureOriginalText = sig?.text || '';
      if (sig && mode === 'rich' && sig.html && !draft.inReplyTo && !bodyHtml.trim()) {
        bodyHtml = signatureBlockHTML(sig.html);
        await tick();
        signatureBaseline = richEditor?.signatureState?.()?.baseline ?? null;
        signatureAuto = Boolean(signatureBaseline);
      } else if (sig && mode === 'plain' && sig.text && !draft.inReplyTo && !bodyText.trim()) {
        bodyText = sig.text;
        signatureAuto = true;
        signatureOriginalText = sig.text;
      }
    } else if (action === 'keep') {
      signatureAuto = false;
      signatureBaseline = null;
    }
    await tick();
    clearAutosave();
    if (local) {
      signatureSenderId = nextId;
      lastSnapshot = snapshotValue();
      dirty = hasComposeContent();
      savedAt = '';
      if (dirty) scheduleAutosave();
      return;
    }
    lastSnapshot = snapshotValue();
    dirty = true;
    const saved = await saveDraft({ manual: true, force: true });
    if (!saved && !saveError && !conflict.open) {
      senderError = t('error.generic');
    }
  }

  async function confirmSigReplace() {
    if (sigAsk.busy || senderSwitching) return;
    sigAsk.busy = true;
    sigAsk.error = '';
    senderSwitching = true;
    try {
      await switchSender(sigAsk.nextId, 'replace', {
        html: sigAsk.newHtml,
        text: sigAsk.newText,
        inlineUploadIds: []
      });
      sigAsk.open = false;
    } catch (err) {
      sigAsk.error = localizeError(err);
      senderError = sigAsk.error;
    } finally {
      sigAsk.busy = false;
      senderSwitching = false;
      if (dirty && ready && draft && !saving && !conflict.open) scheduleAutosave();
    }
  }

  async function keepCurrentSignature() {
    if (sigAsk.busy || senderSwitching) return;
    sigAsk.busy = true;
    sigAsk.error = '';
    senderSwitching = true;
    try {
      await switchSender(sigAsk.nextId, 'keep');
      sigAsk.open = false;
    } catch (err) {
      sigAsk.error = localizeError(err);
      senderError = sigAsk.error;
    } finally {
      sigAsk.busy = false;
      senderSwitching = false;
      if (dirty && ready && draft && !saving && !conflict.open) scheduleAutosave();
    }
  }

  function cancelSigChange() {
    if (sigAsk.busy) return;
    sigAsk.error = '';
    sigAsk.open = false;
  }

  async function insertSignatureNow() {
    if (!mailboxId || !ready || senderSwitching) return;
    const sig = await fetchSignature(mailboxId);
    const empty = !sig.html && !sig.text;
    if (empty) {
      app.toast({ title: t('compose.signature.empty') });
      return;
    }
    if (mode === 'rich') {
      if (!sig.html || !richEditor) return;
      const st = richSignatureState();
      try {
        if (st?.present) richEditor.replaceSignature(sig.html, true);
        else richEditor.insertSignature(sig.html, true);
        await tick();
        signatureBaseline = richSignatureState()?.baseline ?? null;
        signatureAuto = true;
        signatureOriginal = sig.html;
        app.toast({ title: t('compose.signature.inserted'), duration: 1800 });
      } catch {
        app.toast({ title: t('compose.signature.insertFailed', { reason: t('error.generic') }), variant: 'destructive' });
      }
    } else if (sig.text) {
      if (signatureAuto && signatureOriginalText && bodyText.endsWith(signatureOriginalText)) {
        bodyText = bodyText.slice(0, bodyText.length - signatureOriginalText.length) + sig.text;
      } else {
        bodyText = bodyText ? `${bodyText}\n${sig.text}` : sig.text;
      }
      signatureAuto = true;
      signatureOriginalText = sig.text;
      signatureOriginal = sig.html || '';
      app.toast({ title: t('compose.signature.inserted'), duration: 1800 });
    }
  }

  // ---------------- Mode conversion ----------------
  async function switchLocalMode(next: 'rich' | 'plain') {
    const sig = await fetchSignature(mailboxId);
    clearAutosave();
    ready = false;
    if (next === 'plain') {
      mode = 'plain';
      bodyHtml = '';
      bodyText = sig.text || '';
      inlineUploadIds = [];
      revokeImageUrls();
      inlineAlts = {};
      signatureBaseline = null;
      signatureAuto = Boolean(bodyText);
      signatureOriginal = sig.html || '';
      signatureOriginalText = bodyText;
      await tick();
    } else {
      mode = 'rich';
      bodyHtml = sig.html ? signatureBlockHTML(sig.html) : '';
      bodyText = '';
      inlineUploadIds = [];
      await tick();
      await tick();
      if (bodyHtml) {
        signatureBaseline = richEditor?.signatureState?.()?.baseline ?? null;
        signatureAuto = Boolean(signatureBaseline);
        void loadUploadPreviews(sig.inlineUploadIds);
      } else {
        signatureBaseline = null;
        signatureAuto = false;
      }
      signatureOriginal = sig.html || '';
      signatureOriginalText = sig.text || '';
    }
    signatureSenderId = mailboxId;
    lastSnapshot = snapshotValue();
    dirty = hasComposeContent();
    savedAt = '';
    ready = true;
    if (dirty) scheduleAutosave();
  }

  async function requestModeSwitch(next: 'rich' | 'plain') {
    if (next === mode || convert.preparing || convert.busy || sending || senderSwitching) return;
    if (!draft || !mailboxId) return;
    if (conflict.open) return;
    convert.error = '';
    convert.preparing = true;
    clearAutosave();
    try {
      if (saving) {
        app.toast({ title: t('compose.draftSaving'), variant: 'warning' });
        return;
      }
      if (dirty || (!draft.id && hasComposeContent())) {
        const ok = await saveDraft({ manual: true });
        if (!ok) return;
      }
      if (!draft.id) {
        await switchLocalMode(next);
        return;
      }
      const preview = await api.drafts.convertPreview(draft.id, next);
      const keep: Record<string, boolean> = {};
      for (const img of preview.inlineImages || []) keep[img.uploadId] = img.available !== false;
      convert = { open: true, target: next, preview, keep, busy: false, error: '', preparing: false };
    } catch (err) {
      convert.preparing = false;
      app.toast({ title: t('compose.convert.failed', { reason: localizeError(err) }), variant: 'destructive' });
    } finally {
      convert.preparing = false;
    }
  }

  function cancelConvert() {
    if (convert.busy) return;
    convert.open = false;
    convert.preview = null;
    convert.error = '';
  }

  async function confirmConvert() {
    if (!convert.preview || !draft || convert.busy) return;
    convert.busy = true;
    convert.error = '';
    const target = convert.target;
    const preview = convert.preview;
    const removeUploadIds: string[] = [];
    try {
      if (target === 'plain') {
        const imgs = preview.inlineImages || [];
        const kept: string[] = [];
        for (const img of imgs) {
          if (convert.keep[img.uploadId] !== false && img.available !== false) {
            kept.push(img.uploadId);
            inlineAlts = { ...inlineAlts };
          } else {
            removeUploadIds.push(img.uploadId);
          }
        }
        const nextAttachments = [...new Set([...attachmentIds, ...kept])];
        mode = 'plain';
        bodyText = preview.text ?? '';
        bodyHtml = '';
        inlineUploadIds = [];
        attachmentIds = nextAttachments;
        for (const id of removeUploadIds) delete inlineAlts[id];
        convert.open = false;
        convert.preview = null;
        ready = false;
        await tick();
        dirty = true;
        await saveDraft({ force: true });
        for (const id of removeUploadIds) {
          delete imageUrls[id];
          api.uploads.remove(id).catch(() => {});
        }
        ready = true;
      } else {
        mode = 'rich';
        bodyHtml = preview.html ?? '';
        bodyText = '';
        inlineUploadIds = preview.inlineImages?.map((i) => i.uploadId) || [];
        convert.open = false;
        convert.preview = null;
        ready = false;
        await tick();
        await tick();
        signatureBaseline = richSignatureState()?.baseline ?? null;
        signatureAuto = Boolean(signatureBaseline) && signatureAuto;
        dirty = true;
        ready = true;
        await saveDraft({ force: true });
      }
    } catch (err) {
      app.toast({ title: t('compose.convert.applyFailed', { reason: localizeError(err) }), variant: 'destructive' });
    } finally {
      convert.busy = false;
    }
  }

  // ---------------- Uploads ----------------
  function abortAllPending() {
    for (const c of uploadControllers.values()) c.abort();
    uploadControllers.clear();
    for (const p of pending) {
      if (p.previewUrl) {
        try { URL.revokeObjectURL(p.previewUrl); } catch { /* ignore */ }
      }
    }
    pending = [];
  }

  function updatePending(key: string, patch: Partial<PendingUpload>) {
    pending = pending.map((p) => (p.key === key ? { ...p, ...patch } : p));
  }

  async function startUpload(file: File, kind: 'inline' | 'attachment', opts: { key?: string; pos?: number; previewUrl?: string; alt?: string } = {}) {
    if (!draft || !mailboxId || senderSwitching) return;
    const key = opts.key || `up-${++uploadSeq}`;
    let previewUrl = opts.previewUrl || '';
    if (kind === 'inline' && !previewUrl) {
      previewUrl = URL.createObjectURL(file);
      ownedBlobUrls.add(previewUrl);
    }
    const pos = opts.pos ?? (richEditor?.selectionPos?.() ?? 0);
    const alt = opts.alt ?? '';
    if (opts.key) {
      updatePending(key, { status: 'uploading', progress: 0, error: '', alt });
    } else {
      pending = [...pending, { key, kind, file, alt, pos, previewUrl, progress: 0, status: 'uploading', error: '' }];
    }
    const controller = new AbortController();
    uploadControllers.set(key, controller);
    try {
      const up = await api.uploads.upload(file, {
        mailboxId,
        draftId: draft.id,
        inline: kind === 'inline',
        signal: controller.signal,
        onProgress: (p) => updatePending(key, { progress: p })
      });
      uploadControllers.delete(key);
      uploads = [...uploads.filter((u) => u.id !== up.id), up];
      pending = pending.filter((p) => p.key !== key);
      if (kind === 'inline') {
        inlineUploadIds = [...new Set([...inlineUploadIds, up.id])];
        imageUrls = { ...imageUrls, [up.id]: previewUrl };
        inlineAlts = { ...inlineAlts, [up.id]: alt };
        await tick();
        if (mode === 'rich' && richEditor) {
          richEditor.insertImageAt({ uploadId: up.id, previewUrl, alt }, pos);
        }
      } else {
        attachmentIds = [...new Set([...attachmentIds, up.id])];
      }
    } catch (err) {
      uploadControllers.delete(key);
      if (err instanceof ApiError && (err.title === 'aborted' || err.status === 0 && err.message === 'aborted')) {
        return;
      }
      if (err instanceof DOMException && err.name === 'AbortError') return;
      updatePending(key, { status: 'failed', error: localizeError(err) });
    }
  }

  function retryPending(item: PendingUpload) {
    void startUpload(item.file, item.kind, { key: item.key, pos: item.pos, previewUrl: item.previewUrl, alt: item.alt });
  }

  function removePending(item: PendingUpload) {
    const ctrl = uploadControllers.get(item.key);
    if (ctrl) ctrl.abort();
    uploadControllers.delete(item.key);
    if (item.kind === 'inline' && item.previewUrl) {
      ownedBlobUrls.delete(item.previewUrl);
      try { URL.revokeObjectURL(item.previewUrl); } catch { /* ignore */ }
    }
    pending = pending.filter((p) => p.key !== item.key);
  }

  function handleInlinePick(file: File, pos: number) {
    if (!['image/png', 'image/jpeg', 'image/gif', 'image/webp'].includes(file.type)) {
      app.toast({ title: t('compose.upload.unsupportedInline'), variant: 'warning' });
      return;
    }
    void startUpload(file, 'inline', { pos });
  }

  function handleAttachmentPick(e: Event) {
    const input = e.currentTarget as HTMLInputElement;
    const files = Array.from(input.files || []);
    input.value = '';
    for (const file of files) void startUpload(file, 'attachment');
  }

  function handleInlineInputPick(e: Event) {
    const input = e.currentTarget as HTMLInputElement;
    const files = Array.from(input.files || []);
    input.value = '';
    for (const file of files) {
      if (!['image/png', 'image/jpeg', 'image/gif', 'image/webp'].includes(file.type)) {
        app.toast({ title: t('compose.upload.unsupportedInline'), variant: 'warning' });
        continue;
      }
      void startUpload(file, 'inline', { pos: richEditor?.selectionPos?.() ?? 0 });
    }
  }

  function updateAlt(uploadId: string, alt: string) {
    inlineAlts = { ...inlineAlts, [uploadId]: alt };
    try { richEditor?.updateImageAlt?.(uploadId, alt); } catch { /* ignore */ }
  }

  async function removeInline(uploadId: string) {
    if (senderSwitching) return;
    inlineUploadIds = inlineUploadIds.filter((id) => id !== uploadId);
    delete inlineAlts[uploadId];
    delete imageUrls[uploadId];
    try { richEditor?.removeUploadImage?.(uploadId); } catch { /* ignore */ }
    const ok = await saveDraft({ force: true });
    if (ok) api.uploads.remove(uploadId).catch(() => {});
  }

  async function removeAttachment(uploadId: string) {
    if (senderSwitching) return;
    attachmentIds = attachmentIds.filter((id) => id !== uploadId);
    const ok = await saveDraft({ force: true });
    if (ok) api.uploads.remove(uploadId).catch(() => {});
  }

  // ---------------- Send ----------------
  async function sendNow() {
    if (sending || sendDisabled || !draft) return;
    sendError = null;
    if (!mailboxId) {
      sendError = { title: t('compose.mailboxRequired') };
      return;
    }
    if (fromNameError || fromEmailError) {
      sendError = { title: fromNameError || fromEmailError };
      return;
    }
    if (to.length === 0) {
      sendError = { title: t('compose.toRequired') };
      return;
    }
    if (toInvalid + ccInvalid + bccInvalid > 0) {
      sendError = { title: t('compose.invalidRecipient', { value: firstInvalid || '…' }) };
      return;
    }
    if (pending.length > 0) {
      sendError = { title: t('compose.sendBlockedPending') };
      return;
    }
    sending = true;
    clearAutosave();
    let keepSending = false;
    try {
      if (saving) {
        await waitForSaveIdle();
        if (conflict.open) {
          sendError = { title: t('compose.sendBlockedConflict') };
          return;
        }
        if (!disposed && saveError) {
          sendError = { title: t('compose.sendFailed', { reason: saveError }) };
          return;
        }
      }
      if (dirty || (!draft.id && hasComposeContent())) {
        const ok = await saveDraft({ manual: true });
        if (!ok) {
          if (!disposed && conflict.open) sendError = { title: t('compose.sendBlockedConflict') };
          else if (!disposed && saveError) sendError = { title: t('compose.sendFailed', { reason: saveError }) };
          return;
        }
      }
      if (!draft) return;
      const key = uuid();
      lastSendKey = key;
      const res = await api.drafts.send(draft.id, version, key);
      if (presentAttempt(res.attempt) === 'pending') keepSending = true;
    } catch (err) {
      keepSending = await handleSendError(err, 'send');
    } finally {
      if (!keepSending) sending = false;
    }
  }

  function normalizeAttempt(raw: unknown): SendAttempt | null {
    if (!raw || typeof raw !== 'object') return null;
    const obj = raw as { attempt?: SendAttempt } & Partial<SendAttempt>;
    const a = obj.attempt ?? (obj as SendAttempt);
    if (!a || !a.status) return null;
    return a;
  }

  function clearAttemptWatch() {
    attemptWatchSeq += 1;
    if (attemptWatchTimer) {
      clearTimeout(attemptWatchTimer);
      attemptWatchTimer = null;
    }
  }

  function markDraftRetired(status: string) {
    clearAttemptWatch();
    draftRetired = status === 'sent' ? 'sent' : 'discarded';
    draft = null;
    loading = false;
    ready = false;
    dirty = false;
    sending = false;
    sendRetrying = false;
    sendResult = { open: false, attempt: null };
    sendError = null;
    clearAutosave();
  }

  function pendingAttemptFromError(err: unknown): SendAttempt | null {
    if (!(err instanceof ApiError) || err.status !== 409) return null;
    if (!err.body || typeof err.body !== 'object') return null;
    const attempt = normalizeAttempt((err.body as { attempt?: unknown }).attempt);
    return attempt && attempt.status === 'pending' ? attempt : null;
  }

  function watchAttempt(attempt: SendAttempt) {
    if (!attempt.id) return;
    clearAttemptWatch();
    const seq = attemptWatchSeq;
    const token = sendSeq;
    sending = true;
    sendRetrying = false;
    sendError = null;
    sendResult = { open: false, attempt: null };
    const poll = async () => {
      if (seq !== attemptWatchSeq || token !== sendSeq) return;
      try {
        const res = await api.attempts.get(attempt.id);
        if (seq !== attemptWatchSeq || token !== sendSeq) return;
        const next = normalizeAttempt(res);
        if (!next) {
          sending = false;
          sendError = { title: t('error.generic') };
          return;
        }
        if (next.status === 'pending') {
          attemptWatchTimer = setTimeout(() => {
            attemptWatchTimer = null;
            void poll();
          }, 1500);
          return;
        }
        sending = false;
        presentAttempt(next);
      } catch (err) {
        if (seq !== attemptWatchSeq || token !== sendSeq) return;
        if (err instanceof ApiError && (err.status === 404 || err.status === 401 || err.status === 403)) {
          sending = false;
          sendError = { title: t('compose.sendRetryFailed', { reason: localizeError(err) }) };
          return;
        }
        attemptWatchTimer = setTimeout(() => {
          attemptWatchTimer = null;
          void poll();
        }, 3000);
      }
    };
    void poll();
  }

  function restoreDraftSendState(attempts: SendAttempt[], draftVersion: number) {
    const forVersion = attempts
      .filter((a) => a.draftVersion === draftVersion)
      .sort((a, b) => (b.createdAt || '').localeCompare(a.createdAt || ''));
    const pending = forVersion.find((a) => a.status === 'pending');
    if (pending) {
      watchAttempt(pending);
      return;
    }
    const latest = forVersion[0];
    if (latest && latest.status !== 'accepted') {
      sendResult = { open: true, attempt: latest };
    }
  }

  function presentAttempt(raw: unknown): 'pending' | 'terminal' | 'invalid' {
    const attempt = normalizeAttempt(raw);
    if (!attempt) {
      sendError = { title: t('error.generic') };
      return 'invalid';
    }
    if (attempt.status === 'pending') {
      watchAttempt(attempt);
      return 'pending';
    }
    if (attempt.status === 'accepted') {
      sendResult = { open: false, attempt: null };
      app.toast({ title: t('compose.sendAcceptedTitle'), variant: 'success' });
      navigateBack();
      return 'terminal';
    }
    sendResult = { open: true, attempt };
    return 'terminal';
  }

  async function handleSendError(err: unknown, stage: 'send' | 'retry'): Promise<boolean> {
    const pending = pendingAttemptFromError(err);
    if (pending) {
      watchAttempt(pending);
      return true;
    }
    if (err instanceof ApiError && err.status === 0) {
      // Network interruption after submission: outcome is unknown, never auto-retry.
      sendResult = {
        open: true,
        attempt: {
          id: '',
          mailboxId,
          draftId: draft?.id || '',
          draftVersion: version,
          idempotencyKey: lastSendKey,
          status: 'unknown',
          error: t('error.network'),
          failedRecipients: {},
          createdAt: new Date().toISOString(),
          updatedAt: new Date().toISOString()
        }
      };
      return false;
    }
    if (err instanceof ApiError && err.status === 409) {
      const code = `${err.title} ${err.detail}`.toLowerCase();
      if (code.includes('in_progress') || code.includes('in progress')) {
        try {
          const res = await api.attempts.list({ draftId: draft?.id, limit: 5 });
          const pendingAttempt = [...(res.attempts || [])]
            .filter((a) => a.status === 'pending')
            .sort((a, b) => (b.createdAt || '').localeCompare(a.createdAt || ''))[0];
          if (pendingAttempt) {
            watchAttempt(pendingAttempt);
            return true;
          }
        } catch { /* ignore */ }
        sendError = { title: t('compose.sendInProgressTitle'), body: t('compose.sendInProgressBody') };
        return false;
      }
      if (code.includes('already_attempted') || code.includes('already attempted') || code.includes('revision')) {
        try {
          const res = await api.attempts.list({ draftId: draft?.id, limit: 5 });
          const latest = [...(res.attempts || [])].sort((a, b) => (b.createdAt || '').localeCompare(a.createdAt || ''))[0];
          if (latest) {
            return presentAttempt(latest) === 'pending';
          }
        } catch { /* ignore */ }
        sendError = { title: t('compose.sendAttemptedTitle'), body: t('compose.sendAttemptedBody', { status: t('common.unknown') }) };
        return false;
      }
      if (code.includes('draft_not_sendable') || code.includes('not in draft status')) {
        try {
          if (draft) {
            const res = await api.drafts.get(draft.id);
            const latest = unwrapDraft(res);
            if (latest && latest.status && latest.status !== 'draft') {
              markDraftRetired(latest.status);
              return false;
            }
          }
        } catch { /* fall through to the generic error */ }
        sendError = { title: t('compose.sendFailed', { reason: localizeApiErrorWithCode(err) }) };
        return false;
      }
      conflict.open = true;
      conflict.error = '';
      conflict.serverVersion = conflictVersionFrom(err.body);
      return false;
    }
    if (err instanceof ApiError && err.status === 422) {
      fieldErrors = err.fieldErrors();
      sendError = { title: t('compose.sendFailed', { reason: localizeApiErrorWithCode(err) }) };
      return false;
    }
    sendError = { title: t('compose.sendFailed', { reason: localizeError(err) }) };
    if (stage === 'retry') {
      // Keep the previous attempt visible; error appears above it.
    }
    return false;
  }

  function requestRetry() {
    if (!sendResult.attempt || sendRetrying) return;
    if (sendResult.attempt.status === 'unknown' || !sendResult.attempt.id) {
      retryConfirm = true;
      return;
    }
    void doRetry(false);
  }

  async function doRetry(confirmUnknown: boolean) {
    const attempt = sendResult.attempt;
    if (!attempt || sendRetrying) return;
    retryConfirm = false;
    sendRetrying = true;
    sendError = null;
    try {
      if (attempt.id) {
        const res = await api.attempts.retry(attempt.id, uuid(), confirmUnknown);
        const next = normalizeAttempt(res);
        if (!next) {
          sendError = { title: t('error.generic') };
          return;
        }
        presentAttempt(next);
      } else {
        if (!draft) return;
        const key = lastSendKey || uuid();
        const res = await api.drafts.send(draft.id, version, key);
        presentAttempt(res.attempt);
      }
    } catch (err) {
      if (err instanceof ApiError && err.status === 0) {
        sendResult = {
          ...sendResult,
          attempt: { ...attempt, status: 'unknown', error: t('error.network'), updatedAt: new Date().toISOString() }
        };
      } else {
        await handleSendError(err, 'retry');
      }
    } finally {
      sendRetrying = false;
    }
  }

  function sendResultTitle(status: string | undefined): string {
    if (status === 'partial') return t('compose.sendPartialTitle');
    if (status === 'rejected') return t('compose.sendRejectedTitle');
    return t('compose.sendUnknownTitle');
  }

  function sendResultBody(attempt: SendAttempt): string {
    if (attempt.status === 'partial') return t('compose.sendPartialBody');
    if (attempt.status === 'rejected') return t('compose.sendRejectedBody');
    return t('compose.sendUnknownBody');
  }

  function failedRecipients(attempt: SendAttempt): { address: string; reason: string }[] {
    const out: { address: string; reason: string }[] = [];
    const seen = new Set<string>();
    for (const [addr, reason] of Object.entries(attempt.failedRecipients || {})) {
      seen.add(addr);
      out.push({ address: addr, reason });
    }
    for (const o of attempt.recipientOutcomes || []) {
      if (seen.has(o.address)) continue;
      if (o.status === 'rejected' || (attempt.status === 'unknown' && o.status === 'unknown')) {
        seen.add(o.address);
        out.push({ address: o.address, reason: o.reason || (o.status === 'unknown' ? t('common.unknown') : '') });
      }
    }
    return out;
  }

  function acceptedRecipients(attempt: SendAttempt): string[] {
    const failed = new Set(failedRecipients(attempt).map((f) => f.address));
    const fromOutcomes = (attempt.recipientOutcomes || []).filter((o) => o.status === 'accepted').map((o) => o.address);
    if (fromOutcomes.length) return [...new Set(fromOutcomes)];
    return [...to, ...cc, ...bcc].filter((a) => !failed.has(a));
  }

  function onSendResultOpenChange(open: boolean) {
    if (!open) {
      // Closing a terminal send result leaves the composer instead of allowing an implicit resend.
      sendResult.open = false;
      navigateBack();
    }
  }

  // ---------------- Navigation / discard ----------------
  function draftsReturnHref(): string {
    const candidate = safeNext(router.route.query.get('returnTo'), '');
    if (candidate === '/drafts' || candidate.startsWith('/drafts?')) return candidate;
    return '';
  }

  function returnsToDrafts(): boolean {
    return Boolean(draftsReturnHref());
  }

  function composeHref(id: string): string {
    const qs = new URLSearchParams({ id });
    const back = draftsReturnHref();
    if (back) qs.set('returnTo', back);
    return `/compose?${qs.toString()}`;
  }

  function sendBackLabel(): string {
    return returnsToDrafts() ? t('drafts.backToDrafts') : t('compose.sendBackToInbox');
  }

  function navigateBack() {
    pendingPopHref = '';
    leaveOpen = false;
    clearAutosave();
    const draftsBack = draftsReturnHref();
    if (draftsBack) {
      router.navigate(draftsBack);
      return;
    }
    const mainHref = router.mainHref();
    if (mainHref !== '/') {
      router.navigate(mainHref);
    } else if (mailboxId) {
      router.navigate(`/?mailboxId=${encodeURIComponent(mailboxId)}&folderRole=inbox`);
    } else {
      router.navigate('/');
    }
  }

  async function handleBack() {
    if (sending || leaveBusy) return;
    if (!draft) {
      navigateBack();
      return;
    }
    pendingPopHref = '';
    if (dirty || (!draft.id && hasComposeContent())) {
      leaveOpen = true;
      return;
    }
    navigateBack();
  }

  async function waitForSaveIdle() {
    while (saving) {
      await new Promise((resolve) => setTimeout(resolve, 50));
    }
  }

  async function saveAndLeave() {
    if (leaveBusy) return;
    leaveBusy = true;
    try {
      if (saving) await waitForSaveIdle();
      const ok = await saveDraft({ manual: true });
      if (ok) {
        leaveOpen = false;
        const target = pendingPopHref;
        pendingPopHref = '';
        if (target) {
          clearAutosave();
          router.navigate(target, { replace: true });
        } else {
          navigateBack();
        }
      } else if (conflict.open || saveError) {
        leaveOpen = false;
        pendingPopHref = '';
      }
    } finally {
      leaveBusy = false;
    }
  }

  function leaveWithoutSaving() {
    leaveOpen = false;
    const target = pendingPopHref;
    pendingPopHref = '';
    if (target) {
      clearAutosave();
      router.navigate(target, { replace: true });
    } else {
      navigateBack();
    }
  }

  function stayOnPage() {
    leaveOpen = false;
    pendingPopHref = '';
  }

  function onLeaveOpenChange(open: boolean) {
    if (!open && !leaveBusy) pendingPopHref = '';
  }

  async function confirmDiscard() {
    if (discardBusy) return;
    discardBusy = true;
    clearAutosave();
    try {
      if (draft?.id) await api.drafts.remove(draft.id);
      discardOpen = false;
      discardBusy = false;
      app.toast({ title: t('compose.discarded'), variant: 'success' });
      navigateBack();
    } catch (err) {
      discardBusy = false;
      discardOpen = false;
      app.toast({ title: t('compose.discardFailed', { reason: localizeError(err) }), variant: 'destructive' });
    }
  }

  const moreItems = $derived.by<MenuItem[]>(() => [
    { label: t('compose.saveNow'), icon: Save, disabled: !draft || saving || senderSwitching || !dirty, onSelect: () => { void saveDraft({ manual: true }); } },
    { label: t('compose.discard'), icon: Trash2, destructive: true, separatorBefore: true, disabled: !draft || sending || senderSwitching, onSelect: () => { discardOpen = true; } }
  ]);

  function onConvertOpenChange(open: boolean) {
    if (!open && !convert.busy) cancelConvert();
  }

  function toggleKeep(uploadId: string, checked: boolean) {
    convert.keep = { ...convert.keep, [uploadId]: checked };
  }
  function conflictVersionFrom(body: unknown): number {
    const b = body as { current?: { version?: number }; serverVersion?: number; version?: number } | null;
    return Number(b?.current?.version || b?.serverVersion || b?.version || 0);
  }

</script>

<svelte:head><title>{t('compose.titleNew')} · {t('common.appName')}</title></svelte:head>

<div class="flex h-full w-full flex-col overflow-hidden bg-background text-foreground">
  <!-- Top bar -->
  <header class="shrink-0 border-b border-border bg-background">
    <div class="mx-auto flex w-full max-w-5xl flex-wrap items-center gap-2 px-2.5 py-2 md:px-4">
      <IconButton label={returnsToDrafts() ? t('drafts.backToDrafts') : t('compose.back')} onclick={handleBack}>
        <ArrowLeft class="size-4" aria-hidden="true" />
      </IconButton>
      <div class="min-w-0">
        <h1 class="truncate text-sm font-semibold leading-tight tracking-tight">
          {draft?.inReplyTo ? t('compose.titleReply') : draft?.id ? t('compose.titleDraft') : t('compose.titleNew')}
        </h1>
      </div>

      <div class="ml-auto flex flex-wrap items-center gap-1.5">
        <!-- Mode switch -->
        <div class="inline-flex items-center rounded-lg bg-muted p-0.5" role="group" aria-label={t('compose.modeSwitchAria')}>
          <button
            type="button"
            aria-pressed={mode === 'rich'}
            class={cn('inline-flex h-7 items-center gap-1 rounded-md px-2 text-xs font-medium disabled:opacity-50', mode === 'rich' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground')}
            disabled={Boolean(convert.preparing) || convert.busy || sending}
            onclick={() => requestModeSwitch('rich')}
          >
            {#if convert.preparing && mode !== 'rich'}<LoaderCircle class="size-3 animate-spin" aria-hidden="true" />{:else}<PencilLine class="size-3.5" aria-hidden="true" />{/if}
            {t('compose.modeRich')}
          </button>
          <button
            type="button"
            aria-pressed={mode === 'plain'}
            class={cn('inline-flex h-7 items-center gap-1 rounded-md px-2 text-xs font-medium disabled:opacity-50', mode === 'plain' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground')}
            disabled={Boolean(convert.preparing) || convert.busy || sending}
            onclick={() => requestModeSwitch('plain')}
          >
            {#if convert.preparing && mode !== 'plain'}<LoaderCircle class="size-3 animate-spin" aria-hidden="true" />{:else}<FileText class="size-3.5" aria-hidden="true" />{/if}
            {t('compose.modePlain')}
          </button>
        </div>

        <!-- Save status -->
        <div class="flex items-center gap-1.5 text-xs text-muted-foreground" aria-live="polite">
          {#if saving}
            <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /><span>{t('compose.draftSaving')}</span>
          {:else if dirty}
            <span class="size-1.5 rounded-full bg-warning" aria-hidden="true"></span><span>{autosaveDelay === 0 ? t('compose.autosaveOff') : t('compose.unsaved')}</span>
          {:else if savedAt}
            <CheckCircle2 class="size-3.5 text-success-fg" aria-hidden="true" /><span>{t('compose.draftSaved')}</span>
          {/if}
        </div>

        <Button variant="outline" size="sm" disabled={!draft || saving || senderSwitching || !dirty} loading={saving} onclick={() => saveDraft({ manual: true })}>
          {#if !saving}<Save class="size-3.5" aria-hidden="true" />{/if}
          {t('compose.saveNow')}
        </Button>
        <DropdownMenu items={moreItems} triggerLabel={t('common.more')} triggerClass="icon-btn">
          {#snippet trigger()}<MoreHorizontal class="size-4" aria-hidden="true" />{/snippet}
        </DropdownMenu>
      </div>
    </div>
  </header>

  <!-- No mailboxes -->
  {#if initialized && mailboxes.length === 0 && !draft && !loading}
    <div class="flex flex-1 flex-col items-center justify-center gap-3 px-4 text-center">
      <div class="flex size-12 items-center justify-center rounded-full bg-muted"><ShieldAlert class="size-5 text-muted-foreground" aria-hidden="true" /></div>
      <h2 class="text-base font-semibold">{t('compose.noMailboxTitle')}</h2>
      <p class="max-w-sm text-xs text-muted-foreground">{t('compose.noMailboxBody')}</p>
      <div class="flex gap-2">
        <Button variant="outline" onclick={() => router.navigate('/settings/mailboxes')}>{t('sidebar.connectMailbox')}</Button>
        <Button variant="ghost" onclick={navigateBack}>{t('compose.back')}</Button>
      </div>
    </div>
  {:else}
    <ScrollArea className="min-h-0 flex-1" viewportClass="scroll-area">
      <div class="mx-auto flex w-full max-w-5xl flex-col gap-3 px-2.5 py-3 md:px-4 md:py-4">
        {#if loadError}
          <Banner variant="destructive">
            {#snippet actions()}<Button variant="outline" size="sm" onclick={() => { if (activeDraftId) void loadDraft(activeDraftId); else void init(); }}>{t('common.retry')}</Button>{/snippet}
            <span>{loadError}</span>
          </Banner>
        {/if}
        {#if senderError}<Banner variant="destructive"><span>{senderError}</span></Banner>{/if}
        {#if saveError}<Banner variant="destructive"><span>{saveError}</span></Banner>{/if}

        {#if loading}
          <div class="panel flex flex-col gap-3">
            <div class="flex items-center gap-2 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {busyText || t('compose.loadingDraft')}</div>
            <Skeleton className="h-8 w-full" /><Skeleton className="h-8 w-2/3" /><Skeleton className="h-8 w-full" /><Skeleton className="h-40 w-full" />
          </div>
        {:else if draftRetired}
          <div class="panel flex max-w-xl flex-col items-start gap-3 self-center">
            <h2 class="text-sm font-semibold">{draftRetired === 'sent' ? t('compose.draftSentTitle') : t('compose.draftDiscardedTitle')}</h2>
            <p class="text-xs text-muted-foreground">{draftRetired === 'sent' ? t('compose.draftSentBody') : t('compose.draftDiscardedBody')}</p>
            <Button variant="outline" size="sm" onclick={navigateBack}>{sendBackLabel()}</Button>
          </div>
        {:else if !draft && !mailboxId && initialized}
          <div class="panel flex max-w-xl flex-col gap-3 self-center">
            <h2 class="text-sm font-semibold">{t('compose.chooseMailbox')}</h2>
            <p class="text-xs text-muted-foreground">{t('compose.mailboxRequired')}</p>
            <Select
              value=""
              placeholder={t('compose.chooseMailbox')}
              options={mailboxOptions}
              ariaLabel={t('compose.chooseMailbox')}
              onValueChange={(v) => { if (v) { mailboxId = v; router.navigate(composeNewHref(v), { replace: true }); void startLocalDraft(v); } }}
            />
          </div>
        {:else if draft}
          <!-- Envelope fields -->
          <div class="panel flex flex-col gap-2.5 p-3 md:p-4">
            <div class="grid gap-2.5 md:grid-cols-[5.5rem_1fr] md:items-start">
              <label class="label-text pt-1.5" for="compose-from">{t('compose.from')}</label>
              <div class="flex min-w-0 flex-col gap-2">
                <div class="flex flex-wrap items-center gap-2">
                  <div class="min-w-[12rem] flex-1">
                    <Select
                      id="compose-from"
                      value={mailboxId}
                      placeholder={t('compose.chooseMailbox')}
                      options={mailboxOptions}
                      disabled={mailboxes.length === 0 || senderSwitching || saving || sending}
                      ariaLabel={t('compose.from')}
                      onValueChange={handleSenderChange}
                    />
                  </div>
                  <Button variant="ghost" size="sm" disabled={senderSwitching} aria-expanded={senderCustomOpen} onclick={() => { senderCustomOpen = !senderCustomOpen; }}>
                    {#if !senderCustomOpen}<PencilLine class="size-3.5" aria-hidden="true" />{/if}
                    {senderCustomOpen ? t('compose.senderDone') : t('compose.senderCustomize')}
                  </Button>
                </div>
                {#if senderCustomOpen}
                  <div class="grid gap-2.5 sm:grid-cols-2">
                    <label class="flex min-w-0 flex-col gap-1">
                      <span class="text-xs text-muted-foreground">{t('compose.senderName')}</span>
                      <Input
                        id="compose-from-name"
                        bind:value={fromName}
                        placeholder={defaultSenderName || '—'}
                        aria-label={t('compose.senderName')}
                        invalid={Boolean(fromNameError || fieldErrors.fromName)}
                        disabled={senderSwitching}
                      />
                      {#if fromNameError || fieldErrors.fromName}<p class="field-error">{fromNameError || fieldErrors.fromName}</p>{/if}
                    </label>
                    <label class="flex min-w-0 flex-col gap-1">
                      <span class="text-xs text-muted-foreground">{t('compose.senderAddress')}</span>
                      <Input
                        id="compose-from-email"
                        bind:value={fromEmail}
                        placeholder={defaultSenderEmail || '—'}
                        aria-label={t('compose.senderAddress')}
                        invalid={Boolean(fromEmailError || fieldErrors.fromEmail)}
                        disabled={senderSwitching}
                      />
                      {#if fromEmailError || fieldErrors.fromEmail}<p class="field-error">{fromEmailError || fieldErrors.fromEmail}</p>{/if}
                    </label>
                  </div>
                  {#if fromName || fromEmail}
                    <div class="flex flex-wrap items-center justify-between gap-2">
                      <p class="min-w-0 break-all text-xs text-muted-foreground">{fromLine}</p>
                      <Button variant="ghost" size="sm" disabled={senderSwitching} onclick={resetSender}>
                        <RotateCw class="size-3.5" aria-hidden="true" />
                        {t('compose.senderReset')}
                      </Button>
                    </div>
                  {/if}
                {:else if fromName.trim() || fromEmail.trim()}
                  <p class="min-w-0 break-all text-xs text-muted-foreground">{fromLine}</p>
                {/if}
              </div>
            </div>

            <div class="grid gap-2.5 md:grid-cols-[5.5rem_1fr] md:items-start">
              <label class="label-text pt-1.5" for="compose-to">{t('compose.to')}</label>
              <EmailChips id="compose-to" bind:value={to} bind:invalidCount={toInvalid} placeholder={t('compose.toPlaceholder')} ariaLabel={t('compose.addressChipsLabel', { field: t('compose.to') })} onfirstinvalid={(v) => { if (!firstInvalid) firstInvalid = v; }} />
            </div>
            <div class="grid gap-2.5 md:grid-cols-[5.5rem_1fr] md:items-start">
              <label class="label-text pt-1.5" for="compose-cc">{t('compose.cc')}</label>
              <EmailChips id="compose-cc" bind:value={cc} bind:invalidCount={ccInvalid} placeholder={t('compose.ccPlaceholder')} ariaLabel={t('compose.addressChipsLabel', { field: t('compose.cc') })} />
            </div>
            {#if showBcc}
              <div class="grid gap-2.5 md:grid-cols-[5.5rem_1fr] md:items-start">
                <label class="label-text pt-1.5" for="compose-bcc">{t('compose.bcc')}</label>
                <EmailChips id="compose-bcc" bind:value={bcc} bind:invalidCount={bccInvalid} placeholder={t('compose.bccPlaceholder')} ariaLabel={t('compose.addressChipsLabel', { field: t('compose.bcc') })} />
              </div>
            {/if}
            <div class="flex flex-wrap items-center gap-x-4 gap-y-2 md:pl-[6.5rem]">
              <button type="button" class="text-xs font-medium text-muted-foreground underline underline-offset-2 hover:text-foreground" aria-expanded={showBcc} onclick={() => { showBcc = !showBcc; }}>
                {showBcc ? t('compose.hideBcc') : t('compose.showBcc')}
              </button>
            </div>
            <div class="grid gap-2.5 md:grid-cols-[5.5rem_1fr] md:items-center">
              <label class="label-text" for="compose-replyto">{t('compose.replyTo')}</label>
              <Input id="compose-replyto" bind:value={replyTo} placeholder={t('compose.replyToPlaceholder')} aria-label={t('compose.replyTo')} invalid={Boolean(fieldErrors.replyTo)} />
            </div>
            <div class="grid gap-2.5 md:grid-cols-[5.5rem_1fr] md:items-center">
              <label class="label-text" for="compose-subject">{t('compose.subject')}</label>
              <Input id="compose-subject" bind:value={subject} aria-label={t('compose.subject')} invalid={Boolean(fieldErrors.subject)} />
            </div>
            <div class="grid gap-2.5 md:grid-cols-[5.5rem_1fr] md:items-center">
              <label class="label-text" for="compose-priority">{t('compose.priority')}</label>
              <Select
                id="compose-priority"
                value={priority}
                options={priorityOptions}
                disabled={senderSwitching}
                ariaLabel={t('compose.priority')}
                onValueChange={(v) => { priority = v === 'high' || v === 'low' ? v : 'normal'; }}
              />
            </div>
            <div class="grid gap-2.5 md:grid-cols-[5.5rem_1fr] md:items-start">
              <label class="label-text pt-0.5" for="compose-receipt" title={t('compose.requestReceiptHint')}>{t('compose.requestReceipt')}</label>
              <div class="flex min-w-0 items-center gap-2">
                <Checkbox
                  id="compose-receipt"
                  checked={requestReceipt}
                  disabled={senderSwitching}
                  ariaLabel={t('compose.requestReceipt')}
                  onCheckedChange={(v) => { requestReceipt = v; }}
                />
              </div>
            </div>
            {#if Object.keys(fieldErrors).some((field) => field !== 'fromName' && field !== 'fromEmail')}
              <div class="flex flex-wrap gap-1.5 md:pl-[6.5rem]">
                {#each Object.entries(fieldErrors).filter(([field]) => field !== 'fromName' && field !== 'fromEmail') as [field, message] (field)}
                  <span class="field-error">{fieldErrorLabel(field)}: {message}</span>
                {/each}
              </div>
            {/if}
          </div>

          {#if draft.unsubscribeDraft}
            <Banner><span>{t('compose.signature.unsubscribeDraft')}</span></Banner>
          {/if}

          <!-- Editor -->
          <div class="panel p-0">
            {#snippet aiControl()}
              <ComposeAI
                disabled={!ready || sending || senderSwitching || Boolean(convert.busy) || Boolean(convert.preparing)}
                richMode={mode === 'rich'}
                getWriteContext={aiWriteContext}
                getPolishTarget={aiPolishTarget}
                applyPolish={aiApplyPolish}
                insertWrite={aiInsertWrite}
                replaceWrite={aiReplaceWrite}
              />
            {/snippet}
            {#if mode === 'rich'}
              <div bind:this={bodyWrap}>
                <RichEditor
                  bind:this={richEditor}
                  bind:value={bodyHtml}
                  documentMode
                  {imageUrls}
                  quoteHtml={draft?.quoteHtml || ''}
                  toolbarEnd={aiControl}
                  placeholder={t('compose.editorPlaceholder')}
                  ariaLabel={t('compose.richAria')}
                  onPickImage={handleInlinePick}
                />
              </div>
            {:else}
              <div class="relative flex flex-col">
                <div class="absolute right-1.5 top-1.5 z-10">
                  {@render aiControl()}
                </div>
                <Textarea
                  bind:this={plainTextarea}
                  id="compose-plain-body"
                  className="min-h-[18rem] resize-y rounded-none border-0 bg-transparent py-3 pl-4 pr-11 text-base focus-visible:outline-offset-[-2px]"
                  rows={14}
                  bind:value={bodyText}
                  placeholder={t('compose.plainPlaceholder')}
                  aria-label={t('compose.plainLabel')}
                />
              </div>
            {/if}
          </div>

          <!-- Uploads: pending, inline, attachments -->
          {#if pending.length > 0}
            <section class="panel flex flex-col gap-2 border-warning-border bg-warning-bg/40" aria-label={t('compose.upload.pendingHeading')}>
              <h2 class="flex items-center gap-1.5 text-xs font-semibold"><UploadIcon class="size-3.5" aria-hidden="true" /> {t('compose.upload.pendingHeading')}</h2>
              <ul class="flex flex-col gap-1.5">
                {#each pending as item (item.key)}
                  <li class="flex flex-wrap items-center gap-2 rounded-md border border-border bg-background p-2 text-xs">
                    {#if item.kind === 'inline' && item.previewUrl}
                      <img src={item.previewUrl} alt="" class="size-9 shrink-0 rounded border border-border object-cover" />
                    {:else}
                      <span class="flex size-9 shrink-0 items-center justify-center rounded border border-border bg-muted"><ImageIcon class="size-4 text-muted-foreground" aria-hidden="true" /></span>
                    {/if}
                    <div class="min-w-0 flex-1">
                      <p class="truncate font-medium">{item.file.name}</p>
                      {#if item.status === 'uploading'}
                        <p class="text-xs text-muted-foreground">{t('compose.upload.uploading', { percent: item.progress })}</p>
                        <div class="mt-1 h-1 overflow-hidden rounded-full bg-muted" role="progressbar" aria-valuemin="0" aria-valuemax="100" aria-valuenow={item.progress} aria-label={t('compose.upload.uploading', { percent: item.progress })}>
                          <div class="h-full rounded-full bg-primary transition-all" style={`width:${item.progress}%`}></div>
                        </div>
                      {:else}
                        <p class="field-error">{t('compose.upload.uploaded') === '' ? '' : t('compose.upload.failed')}: {item.error}</p>
                      {/if}
                    </div>
                    {#if item.kind === 'inline'}
                      <label class="flex min-w-[10rem] flex-1 flex-col gap-0.5">
                        <span class="text-xs text-muted-foreground">{t('compose.upload.altLabel')}</span>
                        <Input value={item.alt} placeholder={t('compose.upload.altPlaceholder')} aria-label={t('compose.upload.altLabel')} oninput={(e) => updatePending(item.key, { alt: (e.currentTarget as HTMLInputElement).value })} />
                      </label>
                    {/if}
                    <div class="flex items-center gap-1">
                      {#if item.status === 'failed'}
                        <Button variant="outline" size="sm" onclick={() => retryPending(item)}><RotateCw class="size-3.5" aria-hidden="true" /> {t('compose.upload.retry')}</Button>
                      {/if}
                      <IconButton label={t('compose.upload.remove')} size="sm" onclick={() => removePending(item)}><X class="size-3.5" aria-hidden="true" /></IconButton>
                    </div>
                  </li>
                {/each}
              </ul>
            </section>
          {/if}

          {#if mode === 'rich' && (inlineUploads.length > 0 || inlineUploadIds.length > 0)}
            <section class="panel flex flex-col gap-2" aria-label={t('compose.upload.inlineHeading')}>
              <h2 class="flex items-center gap-1.5 text-xs font-semibold"><ImagePlus class="size-3.5" aria-hidden="true" /> {t('compose.upload.inlineHeading')} <span class="font-normal text-muted-foreground">· {t('compose.upload.dropHint')}</span></h2>
              {#if inlineUploadIds.length === 0}
                <p class="text-xs text-muted-foreground">{t('compose.upload.noInline')}</p>
              {:else}
                <ul class="flex flex-col gap-1.5">
                  {#each inlineUploadIds as id (id)}
                    {@const up = uploadMap[id]}
                    <li class="flex flex-wrap items-center gap-2 rounded-md border border-border p-2 text-xs">
                      {#if imageUrls[id]}
                        <img src={imageUrls[id]} alt={inlineAlts[id] || ''} class="size-9 shrink-0 rounded border border-border object-cover" />
                      {:else}
                        <span class="flex size-9 shrink-0 items-center justify-center rounded border border-border bg-muted"><ImageIcon class="size-4 text-muted-foreground" aria-hidden="true" /></span>
                      {/if}
                      <div class="min-w-0 flex-1">
                        <p class="truncate font-medium">{up?.filename || id}</p>
                        <p class="text-xs text-muted-foreground">{up ? t('compose.upload.size', { size: formatBytes(up.size) }) : t('common.loading')}</p>
                      </div>
                      <label class="flex min-w-[11rem] flex-1 flex-col gap-0.5">
                        <span class="text-xs text-muted-foreground">{t('compose.upload.altLabel')}</span>
                        <Input value={inlineAlts[id] || ''} placeholder={t('compose.upload.altPlaceholder')} aria-label={t('compose.upload.altLabel')} oninput={(e) => updateAlt(id, (e.currentTarget as HTMLInputElement).value)} />
                      </label>
                      <IconButton label={t('compose.upload.removeInline', { name: up?.filename || id })} size="sm" disabled={saving || sending || senderSwitching} onclick={() => removeInline(id)}>
                        <Trash2 class="size-3.5" aria-hidden="true" />
                      </IconButton>
                    </li>
                  {/each}
                </ul>
              {/if}
            </section>
          {/if}

          <section class="panel flex flex-col gap-2" aria-label={t('compose.upload.attachmentsHeading')}>
            <div class="flex flex-wrap items-center justify-between gap-2">
              <h2 class="flex items-center gap-1.5 text-xs font-semibold"><Paperclip class="size-3.5" aria-hidden="true" /> {t('compose.upload.attachmentsHeading')} {#if attachmentIds.length > 0}<span class="font-normal text-muted-foreground">· {attachmentIds.length}</span>{/if}</h2>
              <div class="flex flex-wrap items-center gap-1.5">
                <Button variant="outline" size="sm" disabled={saving || sending || senderSwitching || !draft} onclick={() => attachmentInput?.click()}><Paperclip class="size-3.5" aria-hidden="true" /> {t('compose.upload.addAttachment')}</Button>
                {#if mode === 'rich'}
                  <Button variant="outline" size="sm" disabled={saving || sending || senderSwitching || !draft} onclick={() => inlineInput?.click()}><ImagePlus class="size-3.5" aria-hidden="true" /> {t('compose.upload.addInline')}</Button>
                {/if}
                <Button variant="outline" size="sm" disabled={!draft || !ready || senderSwitching} onclick={insertSignatureNow}><Pencil class="size-3.5" aria-hidden="true" /> {t('compose.signature.insert')}</Button>
              </div>
              <input bind:this={attachmentInput} type="file" multiple class="hidden" onchange={handleAttachmentPick} aria-hidden="true" tabindex="-1" />
              <input bind:this={inlineInput} type="file" accept="image/png,image/jpeg,image/gif,image/webp" class="hidden" onchange={handleInlineInputPick} aria-hidden="true" tabindex="-1" />
            </div>
            {#if attachmentUploads.length > 0 || attachmentIds.length > 0}
              <ul class="flex flex-col gap-1.5">
                {#each attachmentIds as id (id)}
                  {@const up = uploadMap[id]}
                  <li class="flex items-center gap-2 rounded-md border border-border px-2.5 py-1.5 text-xs">
                    <Paperclip class="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                    <span class="min-w-0 flex-1 truncate font-medium">{up?.filename || id}</span>
                    {#if up}<span class="shrink-0 text-xs text-muted-foreground">{formatBytes(up.size)}</span>{/if}
                    <IconButton label={t('compose.upload.removeAttachment', { name: up?.filename || id })} size="sm" disabled={saving || sending || senderSwitching} onclick={() => removeAttachment(id)}>
                      <Trash2 class="size-3.5" aria-hidden="true" />
                    </IconButton>
                  </li>
                {/each}
              </ul>
            {/if}
          </section>
        {/if}
      </div>
    </ScrollArea>

    <!-- Sticky action bar -->
    {#if draft && !loading}
      <div class="shrink-0 border-t border-border bg-background">
        <div class="mx-auto flex w-full max-w-5xl flex-col gap-1.5 px-3 py-2 md:flex-row md:items-center md:justify-between md:px-4">
          <div class="min-w-0 text-xs leading-snug text-muted-foreground">
            {#if sendError}
              <p class="flex items-start gap-1.5 text-destructive" role="alert" title={sendError.title}>
                <CircleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
                <span><span class="font-semibold">{sendError.title}</span>{#if sendError.body} — {sendError.body}{/if}</span>
              </p>
            {:else if sendBlockReason}
              <p class="flex items-start gap-1.5 text-warning-fg" role="status">
                <TriangleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" /><span>{sendBlockReason}</span>
              </p>
            {/if}
          </div>
          <div class="flex shrink-0 items-center justify-end gap-2">
            {#if dirty || saving}
              <Button variant="outline" disabled={saving} loading={saving} onclick={() => saveDraft({ manual: true })}>{t('compose.saveNow')}</Button>
            {/if}
            <Button variant="primary" loading={sending} disabled={sendDisabled} onclick={sendNow}>
              {#if !sending}<Send class="size-4" aria-hidden="true" />{/if}
              {sending ? t('compose.sending') : t('compose.send')}
            </Button>
          </div>
        </div>
      </div>
    {/if}
  {/if}
</div>

<!-- Conversion preview dialog -->
<Dialog
  bind:open={convert.open}
  title={convert.target === 'plain' ? t('compose.convert.titlePlain') : t('compose.convert.titleRich')}
  description={convert.target === 'plain' ? t('compose.convert.introPlain') : t('compose.convert.introRich')}
  size="lg"
  closeOnOutsideClick={false}
  onOpenChange={onConvertOpenChange}
>
  {#if convert.preview}
    <div class="flex flex-col gap-3">
      {#if convert.error}<Banner variant="destructive">{convert.error}</Banner>{/if}
      {#if convert.target === 'plain'}
        <div class="rounded-md border border-warning-border bg-warning-bg p-2.5 text-xs text-warning-fg">
          <p class="font-semibold">{t('compose.convert.lostTitle')}</p>
          {#if convLost.length === 0}
            <p class="mt-0.5">{t('compose.convert.lostNone')}</p>
          {:else}
            <ul class="mt-1 flex flex-wrap gap-1.5">
              {#each convLost as item (item.feature)}
                <li class="rounded-full border border-warning-border bg-background/60 px-2 py-0.5">{lostFeatureLabel(item.feature)}: {item.count}</li>
              {/each}
            </ul>
          {/if}
        </div>
        {#if convInline.length > 0}
          <div>
            <p class="text-xs font-semibold">{t('compose.convert.inlineTitle')}</p>
            <p class="mt-0.5 text-xs text-muted-foreground">{t('compose.convert.inlineHint')}</p>
            <ul class="mt-1.5 flex flex-col gap-1.5">
              {#each convInline as img (img.uploadId)}
                <li class="flex items-center gap-2 rounded-md border border-border p-2 text-xs">
                  <ImageIcon class="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                  <span class="min-w-0 flex-1 truncate font-medium">{img.filename}</span>
                  <span class="shrink-0 text-xs text-muted-foreground">{formatBytes(img.size)}</span>
                  <label class="flex shrink-0 items-center gap-1.5">
                    <Checkbox checked={convert.keep[img.uploadId] !== false && img.available !== false} disabled={img.available === false} ariaLabel={t('compose.convert.keepAsAttachment')} onCheckedChange={(v) => toggleKeep(img.uploadId, v)} />
                    <span>{t('compose.convert.keepAsAttachment')}</span>
                  </label>
                </li>
              {/each}
            </ul>
          </div>
        {/if}
      {/if}
      <div>
        <p class="mb-1 text-xs font-semibold">{convert.target === 'plain' ? t('compose.convert.plainPreview') : t('compose.convert.richPreview')}</p>
        {#if convert.target === 'plain'}
          <pre class="scroll-area max-h-64 whitespace-pre-wrap break-words rounded-md border border-border bg-muted/35 p-3 font-sans text-xs leading-relaxed">{convert.preview.text || ''}</pre>
        {:else}
          {#if convert.preview.html}
            <iframe
              class="h-64 w-full rounded-md border border-border bg-white"
              sandbox=""
              title={t('compose.convert.richPreview')}
              srcdoc={richPreviewSrcDoc(convert.preview.html)}
            ></iframe>
          {:else}
            <div class="h-24 rounded-md border border-border bg-background p-3 text-xs text-muted-foreground"></div>
          {/if}
        {/if}
      </div>
      <div class="flex flex-wrap justify-end gap-2">
        <Button variant="ghost" disabled={convert.busy} onclick={cancelConvert}>{t('compose.convert.cancel')}</Button>
        <Button variant="primary" loading={convert.busy} onclick={confirmConvert}>
          {convert.busy ? t('compose.convert.converting') : convert.target === 'plain' ? t('compose.convert.confirmPlain') : t('compose.convert.confirmRich')}
        </Button>
      </div>
    </div>
  {:else}
    <p class="text-xs text-muted-foreground">{t('compose.convert.needsSave')}</p>
  {/if}
</Dialog>

<!-- Conflict dialog -->
<Dialog bind:open={conflict.open} title={t('compose.conflictTitle')} description={t('compose.conflictBody', { version: conflict.serverVersion || '…' })} size="lg" closeOnOutsideClick={false} onOpenChange={onConflictOpenChange}>
  <div class="flex flex-col gap-3">
    {#if conflict.error}<Banner variant="destructive">{conflict.error}</Banner>{/if}
    <Banner variant="warning"><span>{t('compose.conflictLocalNotice')}</span></Banner>
    <div class="flex flex-wrap justify-end gap-2">
      <Button variant="ghost" disabled={Boolean(conflict.busy)} onclick={() => { conflict.open = false; }}>{t('compose.conflictKeepLocal')}</Button>
      <Button variant="outline" loading={conflict.busy === 'reload'} disabled={Boolean(conflict.busy)} onclick={reloadLatest}>
        {conflict.busy === 'reload' ? t('compose.conflictReloading') : t('compose.reloadLatest')}
      </Button>
      <Button variant="primary" loading={conflict.busy === 'copy'} disabled={Boolean(conflict.busy)} onclick={saveSeparateCopy}>
        {conflict.busy === 'copy' ? t('compose.conflictCopying') : t('compose.saveSeparateCopy')}
      </Button>
    </div>
  </div>
</Dialog>

<!-- Signature sender change dialog -->
<Dialog bind:open={sigAsk.open} title={t('compose.signature.changeSenderTitle')} description={t('compose.signature.changeSenderBody')} size="md">
  <div class="flex flex-col gap-3">
    {#if sigAsk.error}<Banner variant="destructive">{sigAsk.error}</Banner>{/if}
    <Banner><span>{t('compose.signature.editedNote')}</span></Banner>
    <div class="flex flex-wrap justify-end gap-2">
      <Button variant="ghost" disabled={sigAsk.busy} onclick={cancelSigChange}>{t('common.cancel')}</Button>
      <Button variant="outline" disabled={sigAsk.busy} onclick={keepCurrentSignature}>{t('compose.signature.keep')}</Button>
      <Button variant="primary" loading={sigAsk.busy} onclick={confirmSigReplace}>{t('compose.signature.replace')}</Button>
    </div>
  </div>
</Dialog>

<!-- Leave unsaved dialog -->
<Dialog bind:open={leaveOpen} title={t('compose.leaveTitle')} description={t('compose.leaveBody')} size="md" onOpenChange={onLeaveOpenChange}>
  <div class="flex flex-wrap justify-end gap-2">
    <Button variant="ghost" disabled={leaveBusy} onclick={stayOnPage}>{t('compose.leaveStay')}</Button>
    <Button variant="destructive" disabled={leaveBusy} onclick={leaveWithoutSaving}>{t('compose.leaveDiscard')}</Button>
    <Button variant="primary" loading={leaveBusy} onclick={saveAndLeave}>{t('compose.leaveSave')}</Button>
  </div>
</Dialog>

<!-- Discard draft confirm -->
<AlertDialog bind:open={discardOpen} title={t('compose.discardConfirmTitle')} description={t('compose.discardConfirmBody')} confirmLabel={t('compose.discardConfirm')} destructive pending={discardBusy} onConfirm={confirmDiscard} />

<!-- Send result dialog -->
<Dialog bind:open={sendResult.open} title={sendResultTitle(sendResult.attempt?.status)} description={sendResult.attempt ? sendResultBody(sendResult.attempt) : ''} size="lg" closeOnOutsideClick={false} onOpenChange={onSendResultOpenChange}>
  {#if sendResult.attempt}
    {@const attempt = sendResult.attempt}
    {@const failed = (attempt.failedRecipients || {}) as Record<string, string>}
    {@const failedList = failedRecipients(attempt)}
    {@const acceptedList = acceptedRecipients(attempt)}
    <div class="flex flex-col gap-3">
      <Banner variant="warning">
        <span class="break-all">{t('compose.sendUnknownBody')}</span>
      </Banner>
      {#if attempt.warning}
        <div class="rounded-md border border-warning-border bg-warning-bg p-2.5 text-xs text-warning-fg" role="status">
          <p class="font-semibold">{t('compose.sendWarningLabel')}</p>
          <p class="mt-0.5 break-words">{attempt.warning}</p>
        </div>
      {/if}
      {#if attempt.error}
        <div class="rounded-md border border-destructive/40 bg-destructive/5 p-2.5 text-xs text-destructive" role="alert">
          <p class="font-semibold">{t('compose.sendErrorLabel')}</p>
          <p class="mt-0.5 break-words">{attempt.error}</p>
        </div>
      {/if}
      {#if failedList.length > 0}
        <div>
          <p class="mb-1 text-xs font-semibold">{t('compose.sendFailedRecipients')}</p>
          <ul class="flex flex-col gap-1 text-xs">
            {#each failedList as f (f.address)}
              <li class="rounded-md border border-border bg-muted/30 px-2 py-1.5 break-all">{t('compose.sendFailedReason', { address: f.address, reason: f.reason || '—' })}</li>
            {/each}
          </ul>
        </div>
      {/if}
      {#if attempt.status === 'partial' && acceptedList.length > 0}
        <div>
          <p class="mb-1 text-xs font-semibold">{t('compose.sendAcceptedRecipients')}</p>
          <ul class="flex flex-wrap gap-1.5 text-xs">{#each acceptedList as addr (addr)}<li class="rounded-full border border-success-border bg-success-bg px-2 py-0.5 break-all">{addr}</li>{/each}</ul>
        </div>
      {/if}
      {#if attempt.status === 'unknown'}
        <Banner><span>{t('compose.sendRetryConfirmBody')}</span></Banner>
      {/if}
      {#if attempt.id}
        <p class="break-all font-mono text-xs text-muted-foreground">{attempt.id} · v{attempt.draftVersion}</p>
      {/if}
      <div class="flex flex-wrap justify-end gap-2">
        <Button variant="outline" disabled={sendRetrying} onclick={navigateBack}>{sendBackLabel()}</Button>
        <Button variant={attempt.status === 'rejected' ? 'primary' : 'secondary'} loading={sendRetrying} disabled={sendRetrying} onclick={requestRetry}>
          {attempt.status === 'partial' ? t('compose.sendRetryPartial') : attempt.status === 'rejected' ? t('compose.sendRetry') : t('compose.sendRetryUnknown')}
        </Button>
      </div>
    </div>
  {/if}
</Dialog>

<!-- Unknown retry confirmation -->
<AlertDialog
  bind:open={retryConfirm}
  title={t('compose.sendRetryConfirmTitle')}
  description={t('compose.sendRetryConfirmBody')}
  confirmLabel={t('compose.sendRetryConfirm')}
  destructive
  onConfirm={() => { void doRetry(true); }}
  onCancel={() => { retryConfirm = false; }}
/>
