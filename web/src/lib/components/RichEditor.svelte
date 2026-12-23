<script lang="ts">
  import { onMount, onDestroy, tick, type Snippet } from 'svelte';
  import { EditorView, basicSetup } from 'codemirror';
  import { html as htmlLang } from '@codemirror/lang-html';
  import { marked } from 'marked';
  import { t } from '$lib/i18n/index.svelte';
  import { cn } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import DropdownMenu, { type MenuItem } from '$lib/components/ui/DropdownMenu.svelte';
  import Popover from '$lib/components/ui/Popover.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import FormField from '$lib/components/FormField.svelte';
  import { registerEditableController, openEditableContextMenu, type EditableTarget } from '$lib/editable-context';
  import Textarea from '$lib/components/ui/Textarea.svelte';
  import ColorPickerPanel from '$lib/components/ColorPickerPanel.svelte';
  import TableSizePicker from '$lib/components/TableSizePicker.svelte';
  import {
    Undo2, Redo2, Bold, Italic, Underline as UnderlineIcon, Strikethrough, List, ListOrdered,
    Quote, IndentIncrease, IndentDecrease, AlignLeft, AlignCenter, AlignRight, AlignJustify,
    Link as LinkIcon, Unlink, Table2, ImagePlus, Eraser, Baseline, Type, Ellipsis,
    Rows3, Columns3, Trash2, RemoveFormatting, Heading2, CodeXml, Eye, FileCode, Pilcrow
  } from '@lucide/svelte';

  interface ImagePickResult {
    uploadId: string;
    previewUrl: string;
    alt?: string;
  }

  interface PolishSnapshot {
    key: string;
    scope: 'selection' | 'body';
    inputHtml: string;
    documentHtml: string;
    range: Range | null;
    source: boolean;
  }

  let {
    value = $bindable(''),
    placeholder = '',
    ariaLabel = '',
    compact = false,
    documentMode = false,
    imageUrls = {},
    quoteHtml = '',
    onPickImage,
    toolbarEnd
  }: {
    value?: string;
    placeholder?: string;
    ariaLabel?: string;
    compact?: boolean;
    documentMode?: boolean;
    imageUrls?: Record<string, string>;
    quoteHtml?: string;
    onPickImage?: (file: File, pos: number) => void;
    toolbarEnd?: Snippet;
  } = $props();

  const fullDocument = $derived(documentMode && !compact);
  const DEFAULT_DOCUMENT_STYLE = `
    body { margin: 0; padding: 14px 16px; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif; font-size: 16px; line-height: 1.6; color: #111827; background: #ffffff; }
    p { margin: 0 0 0.6em; }
    h1, h2, h3 { line-height: 1.25; margin: 0.7em 0 0.4em; }
    a { color: #1d4ed8; text-decoration: underline; }
    blockquote { margin: 0.5em 0; padding-left: 0.75rem; border-left: 2px solid #d1d5db; color: #4b5563; }
    ul { list-style: disc; padding-left: 1.4rem; }
    ol { list-style: decimal; padding-left: 1.4rem; }
    table { border-collapse: collapse; width: 100%; margin: 0.5em 0; table-layout: auto; }
    th, td { border: 1px solid #d1d5db; padding: 0.375rem; vertical-align: top; min-width: 2rem; }
    th { background: #f3f4f6; font-weight: 600; }
    img { max-width: 100%; height: auto; }
    hr { border: 0; border-top: 1px solid #d1d5db; margin: 1em 0; }
    pre { white-space: pre-wrap; background: #f3f4f6; padding: 0.75rem; border-radius: 4px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
    code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
  `;

  let iframeEl = $state<HTMLIFrameElement | null>(null);
  let sourceHost = $state<HTMLDivElement | null>(null);
  let fileInput = $state<HTMLInputElement | null>(null);
  let iframeSrcdoc = $state('');
  let sourceMode = $state(false);
  let rev = $state(0);
  let isEmpty = $state(true);
  let linkOpen = $state(false);
  let linkUrl = $state('');
  let linkError = $state('');
  let colorOpen = $state(false);
  let colorDialogOpen = $state(false);
  let tableOpen = $state(false);
  let tableDialogOpen = $state(false);
  let markdownOpen = $state(false);
  let markdownText = $state('');
  let markdownError = $state('');
  let activeState = $state({
    bold: false,
    italic: false,
    underline: false,
    strike: false,
    bulletList: false,
    orderedList: false,
    blockquote: false,
    link: false,
    table: false,
    alignLeft: false,
    alignCenter: false,
    alignRight: false,
    alignJustify: false
  });

  let mounted = false;
  let iframeReady = false;
  let currentDoc = '';
  let lastEmitted = '';
  let savedRange: Range | null = null;
  let savedRangeDoc: Document | null = null;
  let imageInsertRange: Range | null = null;
  let cmView: EditorView | null = null;
  let unregisterSourceContextMenu: (() => void) | null = null;
  let updatingSource = false;
  let sourcePreviewTimer: ReturnType<typeof setTimeout> | null = null;
  let polishSeq = 0;
  let polishSnapshot: PolishSnapshot | null = null;

  function escapeHtml(value: string): string {
    return value.replace(/[&<>"']/g, (ch) => (
      ch === '&' ? '&amp;' : ch === '<' ? '&lt;' : ch === '>' ? '&gt;' : ch === '"' ? '&quot;' : '&#39;'
    ));
  }

  function safeLinkUrl(value: string): boolean {
    return /^(https?:\/\/|mailto:)/i.test(value.trim());
  }

  function isDocumentString(raw: string): boolean {
    return /<!doctype\s+html|<html(?:\s|>|\/)/i.test(raw);
  }

  function buildDocument(fragment: string, includeDefaultStyle: boolean): string {
    const body = fragment.trim() ? fragment : '<p><br></p>';
    const style = includeDefaultStyle ? `<style>${DEFAULT_DOCUMENT_STYLE}</style>\n` : '';
    return `<!DOCTYPE html>\n<html>\n<head>\n<meta charset="utf-8">\n${style}</head>\n<body>${body}</body>\n</html>`;
  }

  function documentForEditor(raw: string): string {
    if (fullDocument) {
      if (!raw || !raw.trim()) return buildDocument('', true);
      return isDocumentString(raw) ? raw : buildDocument(raw, true);
    }
    return buildDocument(raw || '', true);
  }

  function serializeDoctype(d: DocumentType): string {
    let out = `<!DOCTYPE ${d.name}`;
    if (d.publicId) out += ` PUBLIC "${d.publicId}"`;
    if (d.systemId) {
      if (!d.publicId) out += ' SYSTEM';
      out += ` "${d.systemId}"`;
    }
    return `${out}>`;
  }

  function serializeCurrentDocument(doc: Document | null = getIframeDoc()): string {
    if (!doc || !doc.documentElement) return currentDoc;
    const clone = doc.cloneNode(true) as Document;
    clone.querySelectorAll('img[data-upload-id]').forEach((img) => {
      img.removeAttribute('src');
      img.removeAttribute('srcset');
    });
    clone.querySelectorAll('[contenteditable]').forEach((el) => el.removeAttribute('contenteditable'));
    clone.querySelectorAll('[data-mail-quote="auto"]').forEach((el) => el.removeAttribute('data-mail-quote'));
    if (!fullDocument) return clone.body ? clone.body.innerHTML : '';
    const doctype = doc.doctype ? `${serializeDoctype(doc.doctype)}\n` : '';
    return doctype + clone.documentElement.outerHTML;
  }

  function computeEmpty(doc: Document): boolean {
    if (!doc || !doc.body) return true;
    const body = doc.body.cloneNode(true) as HTMLElement;
    body.querySelectorAll('[data-mail-signature]').forEach((node) => node.remove());
    if ((body.textContent || '').replace(/\u00a0/g, ' ').trim()) return false;
    return !body.querySelector('img,table,hr,blockquote,ul,ol,pre');
  }

  function computeEmptyFromHtml(html: string): boolean {
    try {
      const doc = new DOMParser().parseFromString(html, 'text/html');
      return computeEmpty(doc);
    } catch {
      return true;
    }
  }

  function getIframeDoc(): Document | null {
    return iframeEl?.contentDocument ?? null;
  }

  function getIframeWin(): Window | null {
    return iframeEl?.contentWindow ?? null;
  }

  function rangeInsideBody(range: Range | null, doc: Document): boolean {
    if (!range || !doc.body) return false;
    try {
      return (doc.body === range.startContainer || doc.body.contains(range.startContainer))
        && (doc.body === range.endContainer || doc.body.contains(range.endContainer));
    } catch {
      return false;
    }
  }

  function execRaw(doc: Document, command: string, value?: string | boolean): boolean {
    try {
      const fn = doc.execCommand.bind(doc) as unknown as (c: string, showUI: boolean, v?: string | boolean) => boolean;
      return fn(command, false, value);
    } catch {
      return false;
    }
  }

  function hydrateDocumentImages(doc: Document) {
    doc.querySelectorAll('img[data-upload-id]').forEach((node) => {
      const img = node as HTMLImageElement;
      const uid = img.getAttribute('data-upload-id') || '';
      const src = imageUrls[uid] || '';
      const placeholder = 'data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==';
      img.setAttribute('src', src || placeholder);
      if (!img.hasAttribute('alt')) img.setAttribute('alt', '');
    });
  }

  function updateIframeHeight() {
    if (!iframeEl) return;
    const doc = getIframeDoc();
    if (!doc || !doc.documentElement) return;
    const height = Math.max(compact ? 120 : 240, Math.min(4000, Math.max(doc.documentElement.scrollHeight || 0, doc.body?.scrollHeight || 0)));
    iframeEl.style.height = `${height}px`;
  }

  function loadIframe(html: string) {
    if (iframeSrcdoc === html) {
      if (iframeReady) hydrateDocumentImages(getIframeDoc() as Document);
      return;
    }
    iframeReady = false;
    iframeSrcdoc = html;
  }

  function markQuoteNodes(doc: Document) {
    if (!doc?.body) return;
    doc.body.querySelectorAll('[data-mail-quote="auto"]').forEach((el) => el.removeAttribute('data-mail-quote'));
    if (!quoteHtml.trim()) return;
    let template: Element[] = [];
    try {
      const parsed = new DOMParser().parseFromString(quoteHtml, 'text/html');
      template = Array.from(parsed.body.children);
    } catch {
      return;
    }
    const children = Array.from(doc.body.children);
    if (!template.length || children.length < template.length) return;
    const tail = children.slice(-template.length);
    if (tail.every((el, index) => el.isEqualNode(template[index]))) {
      tail.forEach((el) => el.setAttribute('data-mail-quote', 'auto'));
      return;
    }
    const last = children[children.length - 1];
    if (last?.tagName !== 'BLOCKQUOTE') return;
    const previous = last.previousElementSibling;
    if (previous?.tagName === 'P' && /(?:wrote:|Forwarded message:)\s*$/i.test((previous.textContent || '').trim())) {
      previous.setAttribute('data-mail-quote', 'auto');
    }
    last.setAttribute('data-mail-quote', 'auto');
  }

  function tailMarkedNodes(doc: Document): Element[] {
    if (!doc.body) return [];
    return Array.from(doc.body.querySelectorAll('[data-mail-signature], [data-mail-quote="auto"]'));
  }

  function ensureEditableParagraph(doc: Document) {
    const body = doc.body;
    if (!body) return;
    const sig = body.querySelector('[data-mail-signature]');
    const others = Array.from(body.childNodes).filter((node) => node !== sig);
    const hasContent = others.some((node) => {
      if (node.nodeType === Node.TEXT_NODE) return Boolean((node.textContent || '').trim());
      if (node.nodeType !== Node.ELEMENT_NODE) return false;
      const el = node as Element;
      if ((el.textContent || '').replace(/\u00a0/g, ' ').trim()) return true;
      return Boolean(el.matches?.('img,table,hr,blockquote,ul,ol,pre') || el.querySelector?.('img,table,hr,blockquote,ul,ol,pre'));
    });
    if (hasContent) return;
    const first = doc.createElement('p');
    first.innerHTML = '<br>';
    if (sig && sig.parentNode === body) body.insertBefore(first, sig);
    else body.appendChild(first);
  }

  function handleIframeLoad() {
    if (!iframeEl || !iframeSrcdoc) return;
    const doc = iframeEl.contentDocument;
    const win = iframeEl.contentWindow;
    if (!doc || !win || !doc.body) return;
    iframeReady = true;
    hydrateDocumentImages(doc);
    try {
      doc.designMode = sourceMode ? 'off' : 'on';
    } catch {
      // Editing still works in browsers that expose designMode differently.
    }
    doc.addEventListener('click', handleIframeClick);
    doc.addEventListener('input', handleIframeInput);
    doc.addEventListener('selectionchange', handleIframeSelectionChange);
    doc.addEventListener('keyup', handleIframeKey);
    doc.addEventListener('mouseup', handleIframeKey);
    doc.addEventListener('paste', handleIframePaste, true);
    doc.addEventListener('contextmenu', handleIframeContextMenu);
    if (!sourceMode) {
      savedRange = null;
      savedRangeDoc = null;
    }
    markQuoteNodes(doc);
    if (!sourceMode && fullDocument) {
      ensureEditableParagraph(doc);
      if (!isDocumentString(value)) {
        const next = serializeCurrentDocument(doc);
        lastEmitted = next;
        if (value !== next) value = next;
      }
    }
    updateIframeHeight();
    isEmpty = computeEmpty(doc);
    refreshState();
  }

  function handleIframeInput() {
    if (sourceMode || !iframeReady) return;
    emitFromIframe();
  }

  function handleIframeSelectionChange() {
    if (sourceMode || !iframeReady) return;
    saveSelectionFromIframe();
  }

  function handleIframeKey() {
    if (sourceMode || !iframeReady) return;
    saveSelectionFromIframe();
    updateIframeHeight();
  }

  function iframeEditableTarget(doc: Document): EditableTarget {
    const win = doc.defaultView;
    const selection = win?.getSelection();
    const text = selection && selection.rangeCount > 0 ? selection.toString() : '';
    const restore = () => {
      win?.focus();
      iframeEl?.focus();
      if (savedRange && savedRangeDoc === doc && rangeInsideBody(savedRange, doc)) {
        try {
          const sel = win?.getSelection();
          sel?.removeAllRanges();
          sel?.addRange(savedRange.cloneRange());
        } catch {
          // Keep the browser's current selection when restoring is not possible.
        }
      }
    };
    const deleteSelection = () => {
      const sel = win?.getSelection();
      if (!sel || sel.rangeCount === 0 || sel.isCollapsed) return;
      const range = sel.getRangeAt(0);
      if (!rangeInsideBody(range, doc)) return;
      range.deleteContents();
      range.collapse(true);
      sel.removeAllRanges();
      sel.addRange(range);
      syncAfterDomMutation();
    };
    return {
      el: doc.body as unknown as HTMLElement,
      readOnly: doc.designMode !== 'on',
      text,
      range: null,
      focus: restore,
      insertText: (value: string) => {
        if (!value) {
          deleteSelection();
          return;
        }
        restore();
        let handled = false;
        try {
          handled = doc.execCommand('insertText', false, value);
        } catch {
          handled = false;
        }
        if (!handled) {
          const sel = win?.getSelection();
          if (sel && sel.rangeCount > 0) {
            const range = sel.getRangeAt(0);
            range.deleteContents();
            const node = doc.createTextNode(value);
            range.insertNode(node);
            range.setStartAfter(node);
            range.collapse(true);
            sel.removeAllRanges();
            sel.addRange(range);
          }
        }
        syncAfterDomMutation();
      },
      deleteSelection,
      selectAll: () => {
        restore();
        const range = doc.createRange();
        range.selectNodeContents(doc.body);
        const sel = win?.getSelection();
        sel?.removeAllRanges();
        sel?.addRange(range);
      },
      cut: () => false
    };
  }

  function handleIframeContextMenu(event: MouseEvent) {
    if (sourceMode) return;
    const doc = getIframeDoc();
    if (!doc?.body) return;
    event.preventDefault();
    event.stopPropagation();
    saveSelectionFromIframe();
    openEditableContextMenu(iframeEditableTarget(doc), event.clientX, event.clientY);
  }

  function handleIframeClick(event: MouseEvent) {
    const target = event.target as HTMLElement | null;
    const anchor = target?.closest('a[href]') as HTMLAnchorElement | null;
    if (!anchor) return;
    const href = (anchor.getAttribute('href') || '').trim();
    if (event.ctrlKey || event.metaKey) {
      event.preventDefault();
      event.stopPropagation();
      if (safeLinkUrl(href)) window.open(href, '_blank', 'noopener,noreferrer');
      return;
    }
    const doc = getIframeDoc();
    if (sourceMode || doc?.designMode !== 'on') event.preventDefault();
  }

  function handleIframePaste(event: ClipboardEvent) {
    if (!onPickImage || sourceMode) return;
    const items = event.clipboardData?.items;
    if (!items) return;
    const files: File[] = [];
    for (const item of Array.from(items)) {
      if (item.kind === 'file' && item.type.startsWith('image/')) {
        const f = item.getAsFile();
        if (f) files.push(f);
      }
    }
    if (!files.length) return;
    event.preventDefault();
    rememberImageInsertPoint();
    for (const file of files) onPickImage(file, 0);
  }

  function emitFromIframe() {
    const doc = getIframeDoc();
    if (!doc || !iframeReady) return;
    markQuoteNodes(doc);
    const next = serializeCurrentDocument(doc);
    currentDoc = next;
    lastEmitted = next;
    if (value !== next) value = next;
    isEmpty = computeEmpty(doc);
    refreshState();
    updateIframeHeight();
  }

  function saveSelectionFromIframe() {
    const doc = getIframeDoc();
    const win = getIframeWin();
    if (!doc || !win || !doc.body) return;
    const sel = win.getSelection();
    if (!sel || !sel.rangeCount) return;
    const range = sel.getRangeAt(0);
    if (!rangeInsideBody(range, doc)) return;
    savedRange = range.cloneRange();
    savedRangeDoc = doc;
    refreshState();
  }

  function fallbackBodyRange(doc: Document): Range {
    const range = doc.createRange();
    if (!doc.body) return range;
    const sig = doc.body.querySelector('[data-mail-signature]');
    const first = Array.from(doc.body.children).find((el) => el !== sig && !el.contains(sig));
    if (first) {
      range.selectNodeContents(first);
      range.collapse(true);
      return range;
    }
    if (sig?.parentNode) {
      range.setStartBefore(sig);
      range.collapse(true);
      return range;
    }
    range.selectNodeContents(doc.body);
    range.collapse(false);
    return range;
  }

  function restoreRange(): Range | null {
    const doc = getIframeDoc();
    const win = getIframeWin();
    if (!doc || !win || !doc.body) return null;
    let range: Range | null = null;
    if (savedRange && savedRangeDoc === doc && rangeInsideBody(savedRange, doc)) {
      range = savedRange.cloneRange();
    } else {
      range = fallbackBodyRange(doc);
    }
    try {
      const sel = win.getSelection();
      sel?.removeAllRanges();
      sel?.addRange(range);
      win.focus();
    } catch {
      return range;
    }
    return range;
  }

  function rememberImageInsertPoint() {
    const doc = getIframeDoc();
    const win = getIframeWin();
    let range: Range | null = null;
    if (doc && win && doc.body) {
      const sel = win.getSelection();
      if (sel && sel.rangeCount) {
        const live = sel.getRangeAt(0);
        if (rangeInsideBody(live, doc)) range = live.cloneRange();
      }
    }
    if (!range && doc && savedRange && savedRangeDoc === doc && rangeInsideBody(savedRange, doc)) {
      range = savedRange.cloneRange();
    }
    if (!range && doc?.body) {
      range = fallbackBodyRange(doc);
    }
    if (range && doc) {
      savedRange = range.cloneRange();
      savedRangeDoc = doc;
    }
    imageInsertRange = range;
  }

  function currentRange(): Range | null {
    const doc = getIframeDoc();
    if (!doc) return null;
    if (savedRange && savedRangeDoc === doc && rangeInsideBody(savedRange, doc)) return savedRange;
    const win = getIframeWin();
    const sel = win?.getSelection();
    if (sel && sel.rangeCount) {
      const live = sel.getRangeAt(0);
      if (rangeInsideBody(live, doc)) return live;
    }
    return null;
  }

  function ancestorFromRange(selector: string): Element | null {
    const doc = getIframeDoc();
    const range = currentRange();
    if (!doc || !range) return null;
    let node: Node | null = range.startContainer;
    if (node.nodeType === Node.TEXT_NODE) node = node.parentElement;
    if (!node || node.nodeType !== Node.ELEMENT_NODE) return null;
    return (node as Element).closest(selector);
  }

  function refreshState() {
    rev += 1;
    const doc = getIframeDoc();
    if (!iframeReady || sourceMode || !doc) {
      activeState = {
        bold: false, italic: false, underline: false, strike: false,
        bulletList: false, orderedList: false, blockquote: false, link: false, table: false,
        alignLeft: false, alignCenter: false, alignRight: false, alignJustify: false
      };
      return;
    }
    let bold = false, italic = false, underline = false, strike = false;
    let bulletList = false, orderedList = false;
    let alignLeft = false, alignCenter = false, alignRight = false, alignJustify = false;
    try {
      const query = (name: string) => {
        try { return Boolean(doc.queryCommandState(name)); } catch { return false; }
      };
      bold = query('bold');
      italic = query('italic');
      underline = query('underline');
      strike = query('strikeThrough');
      bulletList = query('insertUnorderedList');
      orderedList = query('insertOrderedList');
      alignLeft = query('justifyLeft');
      alignCenter = query('justifyCenter');
      alignRight = query('justifyRight');
      alignJustify = query('justifyFull');
    } catch {
      // queryCommandState is best effort; DOM inspection below covers structure state.
    }
    const anchor = ancestorFromRange('a[href]');
    activeState = {
      bold, italic, underline, strike, bulletList, orderedList,
      blockquote: Boolean(ancestorFromRange('blockquote')),
      link: Boolean(anchor),
      table: Boolean(ancestorFromRange('table')),
      alignLeft, alignCenter, alignRight, alignJustify
    };
    rev += 1;
  }

  function setIframeSourceFlags() {
    const doc = getIframeDoc();
    if (!doc) return;
    try {
      doc.designMode = sourceMode ? 'off' : 'on';
    } catch {
      // Ignore designMode failures.
    }
  }

  function updateSourceEditor(next: string) {
    if (!cmView) return;
    if (cmView.state.doc.toString() === next) return;
    updatingSource = true;
    cmView.dispatch({ changes: { from: 0, to: cmView.state.doc.length, insert: next } });
    updatingSource = false;
  }

  function mountSourceEditor(initial: string) {
    if (!sourceHost) return;
    if (cmView) {
      updateSourceEditor(initial);
      return;
    }
    updatingSource = true;
    cmView = new EditorView({
      parent: sourceHost,
      doc: initial,
      extensions: [
        basicSetup,
        htmlLang({ autoCloseTags: false }),
        EditorView.lineWrapping,
        EditorView.theme({
          '&': { color: 'var(--foreground)', backgroundColor: 'var(--background)', fontSize: '13px' },
          '.cm-content': { fontFamily: 'ui-monospace, SFMono-Regular, Menlo, monospace' },
          '.cm-scroller': { overflow: 'auto' },
          '.cm-gutters': { backgroundColor: 'var(--muted)', color: 'var(--muted-foreground)', border: 'none' },
          '.cm-activeLine': { backgroundColor: 'color-mix(in oklab, var(--muted) 55%, transparent)' },
          '.cm-activeLineGutter': { backgroundColor: 'color-mix(in oklab, var(--muted) 65%, transparent)' }
        }),
        EditorView.updateListener.of((update) => {
          if (!update.docChanged || updatingSource) return;
          const next = update.state.doc.toString();
          currentDoc = next;
          lastEmitted = next;
          if (value !== next) value = next;
          isEmpty = computeEmptyFromHtml(next);
          if (sourcePreviewTimer) clearTimeout(sourcePreviewTimer);
          sourcePreviewTimer = setTimeout(() => {
            sourcePreviewTimer = null;
            if (sourceMode) loadIframe(currentDoc);
          }, 450);
        })
      ]
    });
    updatingSource = false;
    if (cmView) {
      unregisterSourceContextMenu?.();
      unregisterSourceContextMenu = registerEditableController(cmView.contentDOM, {
        readOnly: () => false,
        selectionText: () => {
          const view = cmView;
          if (!view) return '';
          const { from, to } = view.state.selection.main;
          return from === to ? '' : view.state.sliceDoc(from, to);
        },
        focus: () => cmView?.focus(),
        insertText: (text: string) => {
          const view = cmView;
          if (!view) return;
          view.focus();
          view.dispatch(view.state.replaceSelection(text));
        },
        deleteSelection: () => {
          const view = cmView;
          if (!view) return;
          view.focus();
          const { from, to } = view.state.selection.main;
          if (from !== to) view.dispatch({ changes: { from, to, insert: '' } });
        },
        selectAll: () => {
          const view = cmView;
          if (!view) return;
          view.focus();
          view.dispatch({ selection: { anchor: 0, head: view.state.doc.length } });
        }
      });
    }
  }

  async function toggleSourceMode() {
    if (!fullDocument) return;
    if (sourceMode) {
      sourceMode = false;
      if (sourcePreviewTimer) {
        clearTimeout(sourcePreviewTimer);
        sourcePreviewTimer = null;
      }
      if (cmView) currentDoc = cmView.state.doc.toString();
      if (iframeSrcdoc === currentDoc && iframeReady) {
        setIframeSourceFlags();
        const doc = getIframeDoc() as Document;
        hydrateDocumentImages(doc);
        markQuoteNodes(doc);
        savedRange = null;
        savedRangeDoc = null;
        updateIframeHeight();
        refreshState();
      } else {
        loadIframe(currentDoc);
      }
      await tick();
      refreshState();
      return;
    }
    if (iframeReady) currentDoc = serializeCurrentDocument();
    sourceMode = true;
    setIframeSourceFlags();
    await tick();
    mountSourceEditor(currentDoc);
    refreshState();
  }

  function afterCommand() {
    saveSelectionFromIframe();
    emitFromIframe();
  }

  function exec(command: string, arg?: string) {
    if (sourceMode) return;
    const doc = getIframeDoc();
    if (!doc) return;
    restoreRange();
    try {
      if (command === 'undo' || command === 'redo') {
        execRaw(doc, command);
      } else {
        execRaw(doc, 'styleWithCSS', false);
        execRaw(doc, command, arg ?? '');
      }
    } catch {
      // Ignore unsupported browser commands.
    }
    afterCommand();
  }

  function setBlock(tag: string) {
    if (sourceMode) return;
    const doc = getIframeDoc();
    if (!doc) return;
    restoreRange();
    try {
      execRaw(doc, 'formatBlock', tag);
    } catch {
      // Ignore.
    }
    afterCommand();
  }

  function toggleBlockquote() {
    if (sourceMode) return;
    const doc = getIframeDoc();
    if (!doc) return;
    restoreRange();
    const quote = ancestorFromRange('blockquote');
    if (quote && quote.parentNode) {
      const parent = quote.parentNode;
      while (quote.firstChild) parent.insertBefore(quote.firstChild, quote);
      parent.removeChild(quote);
      afterCommand();
      return;
    }
    try {
      execRaw(doc, 'styleWithCSS', false);
      execRaw(doc, 'formatBlock', 'blockquote');
    } catch {
      // Ignore.
    }
    afterCommand();
  }

  function setAlign(align: 'left' | 'center' | 'right' | 'justify') {
    const map = { left: 'justifyLeft', center: 'justifyCenter', right: 'justifyRight', justify: 'justifyFull' } as const;
    exec(map[align]);
  }

  function currentColor(): string {
    const doc = getIframeDoc();
    const win = getIframeWin();
    if (!doc || !win) return '#000000';
    const range = currentRange();
    let node: Node | null = range?.startContainer ?? null;
    if (node?.nodeType === Node.TEXT_NODE) node = node.parentElement;
    const el = node?.nodeType === Node.ELEMENT_NODE ? node as Element : null;
    if (!el) return '#000000';
    const color = win.getComputedStyle(el).color;
    const match = color.match(/rgba?\(\s*(\d+)[, ]+\s*(\d+)[, ]+\s*(\d+)/i);
    if (!match) return '#000000';
    return '#' + [match[1], match[2], match[3]].map((v) => Number(v).toString(16).padStart(2, '0')).join('');
  }

  function applyColor(color: string) {
    if (sourceMode) return;
    const doc = getIframeDoc();
    if (!doc) return;
    restoreRange();
    try {
      execRaw(doc, 'styleWithCSS', true);
      execRaw(doc, 'foreColor', color);
    } catch {
      // Ignore.
    }
    colorOpen = false;
    colorDialogOpen = false;
    afterCommand();
  }

  function unwrapElement(el: Element) {
    const parent = el.parentNode;
    if (!parent) return;
    while (el.firstChild) parent.insertBefore(el.firstChild, el);
    parent.removeChild(el);
  }

  function removeStyleProperty(prop: string) {
    if (sourceMode) return;
    const doc = getIframeDoc();
    if (!doc) return;
    const range = restoreRange();
    if (!range || !doc.body) return;
    const elements = Array.from(doc.body.querySelectorAll('*'));
    for (const el of elements) {
      let intersects = false;
      try { intersects = range.intersectsNode(el); } catch { intersects = false; }
      if (!intersects) continue;
      if (el.tagName === 'FONT') {
        if (prop === 'color' && el.hasAttribute('color')) el.removeAttribute('color');
        if (prop === 'font-size' && el.hasAttribute('size')) el.removeAttribute('size');
        if (el.attributes.length === 0) unwrapElement(el);
        continue;
      }
      const htmlEl = el as HTMLElement;
      if (htmlEl.style && htmlEl.style.getPropertyValue(prop)) {
        htmlEl.style.removeProperty(prop);
        if (htmlEl.getAttribute('style') === '') htmlEl.removeAttribute('style');
        if (htmlEl.tagName === 'SPAN' && htmlEl.attributes.length === 0) unwrapElement(htmlEl);
      }
    }
    afterCommand();
  }

  function clearColor() {
    colorOpen = false;
    colorDialogOpen = false;
    removeStyleProperty('color');
  }

  function applyFontSize(size: string) {
    if (sourceMode) return;
    if (!size) {
      removeStyleProperty('font-size');
      return;
    }
    const doc = getIframeDoc();
    if (!doc) return;
    restoreRange();
    const existing = new Set(Array.from(doc.body.querySelectorAll('font[size="7"]')));
    try {
      execRaw(doc, 'styleWithCSS', false);
      execRaw(doc, 'fontSize', '7');
    } catch {
      // Ignore.
    }
    doc.body.querySelectorAll('font[size="7"]').forEach((font) => {
      if (existing.has(font)) return;
      const span = doc.createElement('span');
      span.setAttribute('style', `font-size: ${size}`);
      while (font.firstChild) span.appendChild(font.firstChild);
      font.replaceWith(span);
    });
    afterCommand();
  }

  function openPicker() {
    rememberImageInsertPoint();
    fileInput?.click();
  }

  function handleFilePick(event: Event) {
    const input = event.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    if (file && onPickImage) {
      rememberImageInsertPoint();
      onPickImage(file, 0);
    }
    input.value = '';
  }

  function openLinkDialog() {
    if (sourceMode) return;
    saveSelectionFromIframe();
    const anchor = ancestorFromRange('a[href]');
    linkUrl = (anchor?.getAttribute('href') || '').trim();
    linkError = '';
    linkOpen = true;
  }

  function applyLink() {
    if (sourceMode) return;
    const doc = getIframeDoc();
    if (!doc) return;
    const url = linkUrl.trim();
    if (!safeLinkUrl(url)) {
      linkError = t('compose.toolbar.linkInvalid');
      return;
    }
    const range = restoreRange();
    if (!range) return;
    const anchor = ancestorFromRange('a[href]');
    if (anchor && (range.collapsed || anchor.contains(range.commonAncestorContainer))) {
      anchor.setAttribute('href', url);
      afterCommand();
      linkOpen = false;
      linkError = '';
      return;
    }
    if (range.collapsed) {
      const a = doc.createElement('a');
      a.setAttribute('href', url);
      a.textContent = url;
      range.insertNode(a);
      const next = doc.createRange();
      next.setStartAfter(a);
      next.collapse(true);
      const win = getIframeWin();
      try {
        const sel = win?.getSelection();
        sel?.removeAllRanges();
        sel?.addRange(next);
      } catch { /* ignore */ }
    } else {
      try {
        execRaw(doc, 'styleWithCSS', false);
        execRaw(doc, 'createLink', url);
      } catch {
        // Ignore.
      }
    }
    afterCommand();
    linkOpen = false;
    linkError = '';
  }

  function removeLink() {
    if (sourceMode) return;
    const doc = getIframeDoc();
    if (!doc) return;
    const range = restoreRange();
    if (!range) return;
    const anchor = ancestorFromRange('a[href]');
    if (range.collapsed && anchor) {
      unwrapElement(anchor);
    } else {
      try { execRaw(doc, 'unlink'); } catch { /* ignore */ }
    }
    afterCommand();
    linkOpen = false;
    linkError = '';
  }

  function placeCaretAfter(doc: Document, node: Node) {
    const win = getIframeWin();
    if (!win) return;
    try {
      const range = doc.createRange();
      range.setStartAfter(node);
      range.collapse(true);
      const sel = win.getSelection();
      sel?.removeAllRanges();
      sel?.addRange(range);
      win.focus();
    } catch {
      // Ignore.
    }
  }

  function insertHTMLAtSelection(html: string) {
    if (sourceMode) return false;
    const doc = getIframeDoc();
    if (!doc?.body) return false;
    const range = restoreRange();
    if (!range) return false;
    const fragment = parseInsertable(doc, html);
    const nodes = Array.from(fragment.childNodes);
    if (!nodes.length) return false;
    const first = nodes.find((node): node is Element => node.nodeType === Node.ELEMENT_NODE) as Element | undefined;
    const blockTags = new Set(['TABLE', 'DIV', 'P', 'H1', 'H2', 'H3', 'H4', 'H5', 'H6', 'BLOCKQUOTE', 'UL', 'OL', 'PRE', 'HR', 'FIGURE', 'SECTION', 'ARTICLE']);
    const isBlock = Boolean(first && blockTags.has(first.tagName));
    if (isBlock && range.collapsed) {
      let anchor: Element | null = range.startContainer.nodeType === Node.ELEMENT_NODE
        ? range.startContainer as Element
        : range.startContainer.parentElement;
      const block = anchor?.closest('p,h1,h2,h3,h4,h5,h6,div,blockquote,li,pre') ?? null;
      if (block && block !== doc.body && block.parentNode) {
        const parent = block.parentNode;
        const reference = block.nextSibling;
        for (const node of nodes) parent.insertBefore(node, reference);
        placeCaretAfter(doc, nodes[nodes.length - 1]);
        afterCommand();
        return true;
      }
    }
    range.deleteContents();
    range.insertNode(fragment);
    placeCaretAfter(doc, nodes[nodes.length - 1]);
    afterCommand();
    return true;
  }

  function insertHtmlAt(html: string, _pos?: number) {
    const doc = getIframeDoc();
    if (!doc) return;
    const insertable = isDocumentString(html) ? fragmentFromFullDocument(html) : html;
    if (!insertable) return;
    if (sourceMode) {
      appendSourceFragment(insertable);
      return;
    }
    insertHTMLAtSelection(insertable);
  }

  function fragmentFromFullDocument(html: string): string {
    try {
      const doc = new DOMParser().parseFromString(html, 'text/html');
      return doc.body?.innerHTML || '';
    } catch {
      return html;
    }
  }

  function appendSourceFragment(html: string) {
    if (!cmView) return;
    const next = currentDoc.replace(/<\/body>/i, `${html}</body>`);
    currentDoc = next;
    lastEmitted = next;
    value = next;
    updateSourceEditor(next);
    loadIframe(next);
  }

  function parseInsertable(doc: Document, html: string): DocumentFragment {
    const template = doc.createElement('template');
    template.innerHTML = isDocumentString(html) ? fragmentFromFullDocument(html) : html;
    return template.content;
  }

  function rememberImageInsert() {
    rememberImageInsertPoint();
  }

  export function selectionPos(): number {
    rememberImageInsertPoint();
    return 0;
  }

  export function insertImageAt(image: ImagePickResult, _pos?: number) {
    const doc = getIframeDoc();
    if (!doc) return;
    if (sourceMode) {
      const alt = escapeHtml(image.alt ?? '');
      appendSourceFragment(`<img src="${escapeHtml(image.previewUrl)}" alt="${alt}" data-upload-id="${escapeHtml(image.uploadId)}" />`);
      return;
    }
    const range = imageInsertRange && rangeInsideBody(imageInsertRange, doc)
      ? imageInsertRange
      : null;
    if (range) {
      savedRange = range.cloneRange();
      savedRangeDoc = doc;
    }
    const alt = escapeHtml(image.alt ?? '');
    insertHTMLAtSelection(`<img src="${escapeHtml(image.previewUrl)}" alt="${alt}" data-upload-id="${escapeHtml(image.uploadId)}" />`);
    imageInsertRange = null;
  }

  export function insertImage(image: ImagePickResult) {
    insertImageAt(image);
  }

  export function updateImageAlt(uploadId: string, alt: string) {
    const doc = getIframeDoc();
    if (!doc) return;
    let changed = false;
    doc.querySelectorAll('img[data-upload-id]').forEach((img) => {
      if (img.getAttribute('data-upload-id') === uploadId) {
        img.setAttribute('alt', alt);
        changed = true;
      }
    });
    if (changed) {
      if (sourceMode) {
        currentDoc = serializeCurrentDocument(doc);
        lastEmitted = currentDoc;
        value = currentDoc;
        updateSourceEditor(currentDoc);
      } else {
        emitFromIframe();
      }
    }
  }

  export function removeUploadImage(uploadId: string): boolean {
    const doc = getIframeDoc();
    if (!doc) return false;
    let changed = false;
    doc.querySelectorAll('img[data-upload-id]').forEach((img) => {
      if (img.getAttribute('data-upload-id') === uploadId) {
        img.remove();
        changed = true;
      }
    });
    if (changed) {
      if (sourceMode) {
        currentDoc = serializeCurrentDocument(doc);
        lastEmitted = currentDoc;
        value = currentDoc;
        updateSourceEditor(currentDoc);
      } else {
        emitFromIframe();
      }
    }
    return changed;
  }

  function insertNodeInBody(node: Node, before?: Node | null) {
    const doc = getIframeDoc();
    if (!doc?.body) return;
    if (before && before.parentNode) before.parentNode.insertBefore(node, before);
    else doc.body.appendChild(node);
  }

  function syncAfterDomMutation() {
    if (sourceMode) {
      const doc = getIframeDoc();
      if (doc) {
        currentDoc = serializeCurrentDocument(doc);
        lastEmitted = currentDoc;
        value = currentDoc;
        updateSourceEditor(currentDoc);
      }
    } else {
      emitFromIframe();
    }
  }

  export function insertSignature(html: string, beforeQuote = true): string | null {
    if (!html) return signatureState()?.baseline ?? null;
    const doc = getIframeDoc();
    if (!doc?.body) return null;
    const existing = doc.body.querySelector('[data-mail-signature]');
    if (existing) existing.remove();
    const tpl = doc.createElement('template');
    tpl.innerHTML = `<div data-mail-signature="auto" class="mail-signature-block">${html}</div>`;
    const wrapper = tpl.content.firstElementChild;
    if (!wrapper) return null;
    const quote = beforeQuote ? doc.body.querySelector('blockquote') : null;
    insertNodeInBody(wrapper, quote && !quote.closest('[data-mail-signature]') ? quote : null);
    hydrateDocumentImages(doc);
    syncAfterDomMutation();
    return signatureState()?.baseline ?? null;
  }

  export function appendBlock(html: string): void {
    const doc = getIframeDoc();
    if (!doc?.body) return;
    const fragment = parseInsertable(doc, html);
    doc.body.appendChild(fragment);
    hydrateDocumentImages(doc);
    syncAfterDomMutation();
  }

  export function signatureState(): { present: boolean; baseline: string } | null {
    const doc = getIframeDoc();
    const block = doc?.body?.querySelector('[data-mail-signature]');
    if (!block) return { present: false, baseline: '' };
    const clone = block.cloneNode(true) as Element;
    clone.querySelectorAll('img[data-upload-id]').forEach((img) => {
      img.removeAttribute('src');
      img.removeAttribute('srcset');
    });
    return { present: true, baseline: clone.outerHTML };
  }

  export function replaceSignature(html: string, beforeQuote = true): boolean {
    const doc = getIframeDoc();
    if (!doc?.body) return false;
    const existing = doc.body.querySelector('[data-mail-signature]');
    if (!existing) {
      insertSignature(html, beforeQuote);
      return false;
    }
    const tpl = doc.createElement('template');
    tpl.innerHTML = `<div data-mail-signature="auto" class="mail-signature-block">${html}</div>`;
    const wrapper = tpl.content.firstElementChild;
    if (!wrapper) {
      existing.remove();
      syncAfterDomMutation();
      return true;
    }
    existing.replaceWith(wrapper);
    hydrateDocumentImages(doc);
    syncAfterDomMutation();
    return true;
  }

  export function removeSignature(): boolean {
    const doc = getIframeDoc();
    const existing = doc?.body?.querySelector('[data-mail-signature]');
    if (!existing) return false;
    existing.remove();
    syncAfterDomMutation();
    return true;
  }

  export function focus() {
    if (sourceMode) {
      cmView?.focus();
      return;
    }
    getIframeWin()?.focus();
  }

  export function getHtml(): string {
    if (sourceMode && cmView) return cmView.state.doc.toString();
    return serializeCurrentDocument();
  }

  export function getText(): string {
    const doc = getIframeDoc();
    return (doc?.body?.innerText || '').trim();
  }

  function firstSignatureNode(doc: Document): Element | null {
    return doc.body?.querySelector('[data-mail-signature]') ?? null;
  }

  export function insertBlocksBeforeSignature(html: string): void {
    const doc = getIframeDoc();
    if (!doc?.body || !html.trim()) return;
    markQuoteNodes(doc);
    const fragment = parseInsertable(doc, html);
    const firstTail = tailMarkedNodes(doc)[0] ?? null;
    const blockquote = firstTail ? null : Array.from(doc.body.querySelectorAll('blockquote'))
      .find((node) => !node.closest('[data-mail-signature]')) ?? null;
    insertNodeInBody(fragment, firstTail ?? blockquote);
    hydrateDocumentImages(doc);
    syncAfterDomMutation();
  }

  export function replaceBodyKeepSignature(html: string): void {
    const doc = getIframeDoc();
    if (!doc?.body || !html.trim()) return;
    markQuoteNodes(doc);
    const tails = tailMarkedNodes(doc);
    tails.forEach((node) => node.remove());
    Array.from(doc.body.childNodes).forEach((node) => node.remove());
    const fragment = parseInsertable(doc, html);
    doc.body.appendChild(fragment);
    tails.forEach((node) => doc.body?.appendChild(node));
    hydrateDocumentImages(doc);
    syncAfterDomMutation();
  }

  export function appendMarkdown(markdown: string): boolean {
    const html = markdownToHTML(markdown);
    if (!html) return false;
    insertHtmlAt(html);
    return true;
  }

  function stripUploadSources(root: ParentNode) {
    root.querySelectorAll('img[data-upload-id]').forEach((node) => {
      const img = node as HTMLImageElement;
      img.removeAttribute('src');
      img.removeAttribute('srcset');
    });
  }

  function currentSelectionHtml(): string {
    const doc = getIframeDoc();
    if (!doc) return '';
    const range = restoreRange();
    if (!range || range.collapsed) return '';
    try {
      const container = doc.createElement('div');
      container.appendChild(range.cloneContents());
      stripUploadSources(container);
      container.querySelectorAll('[data-mail-quote="auto"]').forEach((el) => el.removeAttribute('data-mail-quote'));
      return container.innerHTML;
    } catch {
      return '';
    }
  }

  function bodyHtmlWithoutSignature(doc: Document): string {
    const clone = doc.cloneNode(true) as Document;
    clone.querySelectorAll('[data-mail-signature], [data-mail-quote="auto"]').forEach((node) => node.remove());
    stripUploadSources(clone.body ?? clone);
    return clone.body?.innerHTML || '';
  }

  export function polishTarget(): { key: string; text: string; scope: 'selection' | 'body'; skipped: boolean; unsupported: boolean } {
    const doc = getIframeDoc();
    if (!doc) return { key: '', text: '', scope: 'body', skipped: false, unsupported: true };
    if (sourceMode) {
      const snapshotDoc = new DOMParser().parseFromString(currentDoc, 'text/html');
      markQuoteNodes(snapshotDoc);
      const input = bodyHtmlWithoutSignature(snapshotDoc);
      if (!input.trim()) return { key: '', text: '', scope: 'body', skipped: false, unsupported: true };
      polishSeq += 1;
      const key = `rich-polish-${polishSeq}`;
      polishSnapshot = { key, scope: 'body', inputHtml: input, documentHtml: currentDoc, range: null, source: true };
      return { key, text: input, scope: 'body', skipped: false, unsupported: false };
    }
    const liveRange = currentRange();
    const selectionScope = Boolean(liveRange && !liveRange.collapsed);
    let input = selectionScope ? currentSelectionHtml() : bodyHtmlWithoutSignature(doc);
    let range: Range | null = null;
    if (selectionScope && liveRange) range = liveRange.cloneRange();
    if (!input.trim()) {
      input = bodyHtmlWithoutSignature(doc);
      range = null;
    }
    if (!input.trim()) return { key: '', text: '', scope: 'body', skipped: false, unsupported: true };
    const scope: 'selection' | 'body' = range ? 'selection' : 'body';
    const documentHtml = serializeCurrentDocument(doc);
    polishSeq += 1;
    const key = `rich-polish-${polishSeq}`;
    polishSnapshot = { key, scope, inputHtml: input, documentHtml, range, source: false };
    return { key, text: input, scope, skipped: false, unsupported: false };
  }

  function structureFingerprint(html: string): string {
    try {
      const doc = new DOMParser().parseFromString(`<body>${html}</body>`, 'text/html');
      const root = doc.body;
      const visit = (node: Node): string => {
        let out = '';
        for (const child of Array.from(node.childNodes)) {
          if (child.nodeType === Node.ELEMENT_NODE) {
            const el = child as Element;
            const attrs = Array.from(el.attributes)
              .map((a) => `${a.name}=${a.value}`)
              .sort()
              .join(';');
            out += `<${el.tagName.toLowerCase()} ${attrs}>`;
            const tag = el.tagName.toLowerCase();
            if (tag === 'style' || tag === 'script' || tag === 'textarea') out += el.textContent || '';
            else out += visit(el);
            out += `</${el.tagName.toLowerCase()}>`;
          } else if (child.nodeType === Node.COMMENT_NODE) {
            out += `<!--${(child as Comment).data}-->`;
          }
        }
        return out;
      };
      return visit(root);
    } catch {
      return '';
    }
  }

  function parsedFragment(doc: Document, html: string): DocumentFragment {
    return parseInsertable(doc, html);
  }

  export function applyPolish(key: string, html: string): 'ok' | 'changed' | 'unsupported' {
    const snapshot = polishSnapshot;
    if (!snapshot || snapshot.key !== key) return 'changed';
    if (sourceMode) {
      if (currentDoc !== snapshot.documentHtml) return 'changed';
    } else {
      const doc = getIframeDoc();
      if (!doc || serializeCurrentDocument(doc) !== snapshot.documentHtml) return 'changed';
    }
    if (!html.trim()) return 'unsupported';
    if (structureFingerprint(snapshot.inputHtml) !== structureFingerprint(html)) {
      polishSnapshot = null;
      return 'unsupported';
    }
    if (snapshot.source) {
      const parsed = new DOMParser().parseFromString(currentDoc, 'text/html');
      if (!parsed.body) return 'unsupported';
      markQuoteNodes(parsed);
      const tails = tailMarkedNodes(parsed);
      tails.forEach((node) => node.remove());
      Array.from(parsed.body.childNodes).forEach((node) => node.remove());
      const tpl = parsed.createElement('template');
      tpl.innerHTML = isDocumentString(html) ? fragmentFromFullDocument(html) : html;
      parsed.body.appendChild(tpl.content);
      tails.forEach((node) => parsed.body?.appendChild(node));
      const doctype = parsed.doctype ? `${serializeDoctype(parsed.doctype)}\n` : '';
      const next = doctype + parsed.documentElement.outerHTML;
      currentDoc = next;
      lastEmitted = next;
      value = next;
      updateSourceEditor(next);
      loadIframe(next);
      polishSnapshot = null;
      return 'ok';
    }
    const doc = getIframeDoc();
    if (!doc?.body) return 'unsupported';
    if (snapshot.scope === 'selection' && snapshot.range && rangeInsideBody(snapshot.range, doc)) {
      const range = restoreRangeFrom(snapshot.range);
      if (!range) return 'unsupported';
      range.deleteContents();
      const fragment = parsedFragment(doc, html);
      range.insertNode(fragment);
      offsetSelectionAfterNode(fragment);
    } else {
      markQuoteNodes(doc);
      const tails = tailMarkedNodes(doc);
      tails.forEach((node) => node.remove());
      Array.from(doc.body.childNodes).forEach((node) => node.remove());
      const fragment = parsedFragment(doc, html);
      doc.body.appendChild(fragment);
      tails.forEach((node) => doc.body?.appendChild(node));
    }
    hydrateDocumentImages(doc);
    polishSnapshot = null;
    emitFromIframe();
    return 'ok';
  }

  function restoreRangeFrom(range: Range): Range | null {
    const doc = getIframeDoc();
    const win = getIframeWin();
    if (!doc || !win || !rangeInsideBody(range, doc)) return null;
    const copy = range.cloneRange();
    try {
      const sel = win.getSelection();
      sel?.removeAllRanges();
      sel?.addRange(copy);
      win.focus();
    } catch { /* ignore */ }
    return copy;
  }

  function offsetSelectionAfterNode(node: Node) {
    const doc = getIframeDoc();
    const win = getIframeWin();
    if (!doc || !win) return;
    try {
      const range = doc.createRange();
      range.setStartAfter(node);
      range.collapse(true);
      const sel = win.getSelection();
      sel?.removeAllRanges();
      sel?.addRange(range);
    } catch { /* ignore */ }
  }

  function markdownToHTML(markdown: string): string {
    if (!markdown.trim()) return '';
    try {
      const raw = marked.parse(markdown, { async: false, gfm: true, breaks: false }) as string;
      const doc = new DOMParser().parseFromString(`<div id="md-root">${raw}</div>`, 'text/html');
      const root = doc.getElementById('md-root');
      if (!root) return '';
      root.querySelectorAll('script, style, iframe, object, embed, img').forEach((node) => node.remove());
      root.querySelectorAll('a[href]').forEach((a) => {
        if (!safeLinkUrl(a.getAttribute('href') || '')) {
          a.replaceWith(...Array.from(a.childNodes));
        }
      });
      return root.innerHTML;
    } catch {
      return '';
    }
  }

  function openMarkdown() {
    markdownError = '';
    markdownOpen = true;
  }

  function submitMarkdown() {
    const html = markdownToHTML(markdownText);
    if (!html) {
      markdownError = markdownText.trim() ? t('compose.toolbar.markdownFailed') : t('compose.toolbar.markdownEmpty');
      return;
    }
    if (sourceMode) {
      appendSourceFragment(html);
    } else if (!insertHTMLAtSelection(html)) {
      markdownError = t('compose.toolbar.markdownFailed');
      return;
    }
    markdownError = '';
    markdownText = '';
    markdownOpen = false;
  }

  function tableHTML(rows: number, cols: number, header: boolean): string {
    const r = Math.max(1, Math.min(20, Math.round(rows) || 1));
    const c = Math.max(1, Math.min(20, Math.round(cols) || 1));
    const cellStyle = 'border:1px solid #d1d5db;padding:6px;vertical-align:top;';
    const headStyle = `${cellStyle}background:#f3f4f6;font-weight:600;`;
    let out = '<table style="border-collapse:collapse;width:100%;margin:0.5em 0"><tbody>';
    for (let row = 0; row < r; row += 1) {
      out += '<tr>';
      for (let col = 0; col < c; col += 1) {
        const tag = row === 0 && header ? 'th' : 'td';
        out += `<${tag} style="${tag === 'th' ? headStyle : cellStyle}"><br></${tag}>`;
      }
      out += '</tr>';
    }
    return `${out}</tbody></table>`;
  }

  function insertTable(rows: number, cols: number, header: boolean) {
    const html = tableHTML(rows, cols, header);
    if (sourceMode) {
      appendSourceFragment(html);
    } else {
      insertHTMLAtSelection(html);
    }
    tableOpen = false;
    tableDialogOpen = false;
  }

  function closestCell(): HTMLTableCellElement | null {
    return ancestorFromRange('td,th') as HTMLTableCellElement | null;
  }

  function currentTable(): HTMLTableElement | null {
    return ancestorFromRange('table') as HTMLTableElement | null;
  }

  function addTableRow() {
    const cell = closestCell();
    const row = cell?.parentElement;
    const table = currentTable();
    const doc = getIframeDoc();
    if (!cell || !row || !table || !doc) return;
    const newRow = row.cloneNode(false) as HTMLTableRowElement;
    const count = row.children.length;
    for (let i = 0; i < count; i += 1) {
      const newCell = (cell.tagName === 'TH' ? 'th' : 'td');
      const td = doc.createElement(newCell);
      td.setAttribute('style', cell.getAttribute('style') || 'border:1px solid #d1d5db;padding:6px;vertical-align:top;');
      td.innerHTML = '<br>';
      newRow.appendChild(td);
    }
    row.parentNode?.insertBefore(newRow, row.nextSibling);
    afterCommand();
    tableOpen = false;
  }

  function addTableColumn() {
    const cell = closestCell();
    const row = cell?.parentElement;
    const table = currentTable();
    const doc = getIframeDoc();
    if (!cell || !row || !table || !doc) return;
    const index = Array.from(row.children).indexOf(cell);
    for (const tr of Array.from(table.querySelectorAll('tr'))) {
      const cells = Array.from(tr.children);
      const reference = cells[index];
      if (!reference) continue;
      const td = doc.createElement(reference.tagName === 'TH' ? 'th' : 'td');
      td.setAttribute('style', reference.getAttribute('style') || 'border:1px solid #d1d5db;padding:6px;vertical-align:top;');
      td.innerHTML = '<br>';
      tr.insertBefore(td, reference.nextSibling);
    }
    afterCommand();
    tableOpen = false;
  }

  function deleteTableRow() {
    const cell = closestCell();
    const row = cell?.parentElement;
    const table = currentTable();
    if (!cell || !row || !table) return;
    if (table.querySelectorAll('tr').length <= 1) {
      table.remove();
    } else {
      row.remove();
    }
    afterCommand();
    tableOpen = false;
  }

  function deleteTableColumn() {
    const cell = closestCell();
    const row = cell?.parentElement;
    const table = currentTable();
    if (!cell || !row || !table) return;
    const index = Array.from(row.children).indexOf(cell);
    const rows = Array.from(table.querySelectorAll('tr'));
    const maxCols = Math.max(...rows.map((tr) => tr.children.length));
    if (maxCols <= 1) {
      table.remove();
    } else {
      for (const tr of rows) {
        const target = tr.children[index];
        target?.remove();
      }
    }
    afterCommand();
    tableOpen = false;
  }

  function replaceTag(el: Element, tag: string): Element {
    const doc = el.ownerDocument;
    const next = doc.createElement(tag);
    for (const attr of Array.from(el.attributes)) next.setAttribute(attr.name, attr.value);
    while (el.firstChild) next.appendChild(el.firstChild);
    el.replaceWith(next);
    return next;
  }

  function toggleTableHeader() {
    const table = currentTable();
    if (!table) return;
    const firstRow = table.querySelector('tr');
    if (!firstRow) return;
    const cells = Array.from(firstRow.children);
    const makeHeader = cells.some((cell) => cell.tagName !== 'TH');
    for (const cell of cells) replaceTag(cell, makeHeader ? 'th' : 'td');
    afterCommand();
    tableOpen = false;
  }

  function deleteTable() {
    const table = currentTable();
    if (!table) return;
    table.remove();
    afterCommand();
    tableOpen = false;
  }

  function loadMarkdownError() {
    markdownError = '';
  }

  const tableActionItems = $derived<MenuItem[]>([
    { label: t('compose.toolbar.tableAddRow'), icon: Rows3, onSelect: addTableRow, disabled: !activeState.table },
    { label: t('compose.toolbar.tableAddCol'), icon: Columns3, onSelect: addTableColumn, disabled: !activeState.table },
    { label: t('compose.toolbar.tableDeleteRow'), icon: Trash2, onSelect: deleteTableRow, disabled: !activeState.table },
    { label: t('compose.toolbar.tableDeleteCol'), icon: Trash2, onSelect: deleteTableColumn, disabled: !activeState.table },
    { label: t('compose.toolbar.tableToggleHeader'), icon: Heading2, onSelect: toggleTableHeader, disabled: !activeState.table },
    { label: t('compose.toolbar.tableDelete'), icon: Trash2, destructive: true, separatorBefore: true, onSelect: deleteTable, disabled: !activeState.table }
  ]);

  const blockItems = $derived<MenuItem[]>([
    { label: t('compose.toolbar.paragraph'), icon: Pilcrow, onSelect: () => setBlock('p') },
    { label: t('compose.toolbar.heading1'), icon: Heading2, onSelect: () => setBlock('h1') },
    { label: t('compose.toolbar.heading2'), icon: Heading2, onSelect: () => setBlock('h2') },
    { label: t('compose.toolbar.heading3'), icon: Heading2, onSelect: () => setBlock('h3') }
  ]);

  const fontSizes = $derived([
    { value: '', label: t('compose.toolbar.fontDefault') },
    { value: '12px', label: t('compose.toolbar.fontSmall') },
    { value: '14px', label: t('compose.toolbar.fontNormal') },
    { value: '18px', label: t('compose.toolbar.fontLarge') },
    { value: '24px', label: t('compose.toolbar.fontXLarge') }
  ]);

  const moreItems = $derived<MenuItem[]>([
    ...blockItems,
    { label: t('compose.toolbar.underline'), icon: UnderlineIcon, onSelect: () => exec('underline') },
    { label: t('compose.toolbar.strike'), icon: Strikethrough, onSelect: () => exec('strikeThrough') },
    { label: t('compose.toolbar.orderedList'), icon: ListOrdered, onSelect: () => exec('insertOrderedList') },
    { label: t('compose.toolbar.blockquote'), icon: Quote, onSelect: toggleBlockquote },
    { label: t('compose.toolbar.indent'), icon: IndentIncrease, onSelect: () => exec('indent') },
    { label: t('compose.toolbar.outdent'), icon: IndentDecrease, onSelect: () => exec('outdent') },
    { label: t('compose.toolbar.alignLeft'), icon: AlignLeft, onSelect: () => setAlign('left') },
    { label: t('compose.toolbar.alignCenter'), icon: AlignCenter, onSelect: () => setAlign('center') },
    { label: t('compose.toolbar.alignRight'), icon: AlignRight, onSelect: () => setAlign('right') },
    { label: t('compose.toolbar.alignJustify'), icon: AlignJustify, onSelect: () => setAlign('justify') },
    { label: t('compose.toolbar.color'), icon: Baseline, onSelect: () => { saveSelectionFromIframe(); colorDialogOpen = true; } },
    ...fontSizes.map((f) => ({
      label: `${t('compose.toolbar.fontSize')}: ${f.label}`,
      icon: Type,
      onSelect: () => applyFontSize(f.value)
    })),
    { label: t('compose.toolbar.tableInsert'), icon: Table2, onSelect: () => { saveSelectionFromIframe(); tableDialogOpen = true; } },
    ...tableActionItems,
    { label: t('compose.toolbar.clear'), icon: Eraser, separatorBefore: true, onSelect: clearFormatting }
  ]);

  function clearFormatting() {
    if (sourceMode) return;
    const doc = getIframeDoc();
    if (!doc) return;
    restoreRange();
    try {
      execRaw(doc, 'removeFormat');
      execRaw(doc, 'unlink');
    } catch {
      // Ignore.
    }
    afterCommand();
  }

  function openColorPopover() {
    saveSelectionFromIframe();
    colorOpen = true;
  }

  function closeLink() {
    linkOpen = false;
    linkError = '';
  }

  $effect(() => {
    const external = value;
    if (!mounted) return;
    if (external === lastEmitted) return;
    const next = documentForEditor(external);
    currentDoc = next;
    lastEmitted = external;
    if (sourceMode) {
      updateSourceEditor(next);
      loadIframe(next);
    } else {
      loadIframe(next);
    }
  });

  $effect(() => {
    const html = quoteHtml;
    if (!iframeReady || !iframeEl || sourceMode) return;
    const doc = getIframeDoc();
    if (!doc?.body) return;
    markQuoteNodes(doc);
  });

  $effect(() => {
    const urls = imageUrls;
    if (!iframeReady || !iframeEl) return;
    const doc = getIframeDoc();
    if (!doc) return;
    doc.querySelectorAll('img[data-upload-id]').forEach((node) => {
      const img = node as HTMLImageElement;
      const uid = img.getAttribute('data-upload-id') || '';
      const src = urls[uid];
      if (src) img.setAttribute('src', src);
    });
  });

  onMount(() => {
    mounted = true;
    const initial = documentForEditor(value);
    currentDoc = initial;
    lastEmitted = value;
    loadIframe(initial);
  });

  onDestroy(() => {
    mounted = false;
    if (sourcePreviewTimer) clearTimeout(sourcePreviewTimer);
    unregisterSourceContextMenu?.();
    unregisterSourceContextMenu = null;
    cmView?.destroy();
    cmView = null;
    iframeReady = false;
  });
</script>

<div class={cn('rich-editor overflow-hidden rounded-md border border-input bg-background', compact && 'rich-signature')}>
  <div class="flex flex-wrap items-center gap-0.5 border-b border-border bg-muted/35 px-1.5 py-1" role="toolbar" aria-label={t('compose.toolbarLabel')}>
    <div class={cn('flex flex-wrap items-center gap-0.5', sourceMode && 'pointer-events-none opacity-50')}>
      <IconButton label={t('compose.toolbar.undo')} size="sm" disabled={sourceMode} onclick={() => exec('undo')}>
        <Undo2 class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.redo')} size="sm" disabled={sourceMode} onclick={() => exec('redo')}>
        <Redo2 class="size-3.5" aria-hidden="true" />
      </IconButton>
      <span class="mx-0.5 h-4 w-px bg-border" aria-hidden="true"></span>
      <IconButton label={t('compose.toolbar.bold')} size="sm" active={activeState.bold} disabled={sourceMode} onclick={() => exec('bold')}>
        <Bold class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.italic')} size="sm" active={activeState.italic} disabled={sourceMode} onclick={() => exec('italic')}>
        <Italic class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.link')} size="sm" active={activeState.link} disabled={sourceMode} onclick={openLinkDialog}>
        <LinkIcon class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.bulletList')} size="sm" active={activeState.bulletList} disabled={sourceMode} onclick={() => exec('insertUnorderedList')}>
        <List class="size-3.5" aria-hidden="true" />
      </IconButton>
      {#if onPickImage}
        <IconButton label={t('compose.toolbar.image')} size="sm" disabled={sourceMode} onclick={openPicker}>
          <ImagePlus class="size-3.5" aria-hidden="true" />
        </IconButton>
        <input bind:this={fileInput} type="file" accept="image/png,image/jpeg,image/gif,image/webp" class="hidden" onchange={handleFilePick} aria-hidden="true" tabindex="-1" />
      {/if}
      <Popover bind:open={markdownOpen} triggerLabel={t('compose.toolbar.markdown')} triggerClass="icon-btn icon-btn-sm">
        {#snippet trigger()}<FileCode class="size-3.5" aria-hidden="true" />{/snippet}
        <div class="flex w-80 flex-col gap-2 p-2.5">
          <Textarea
            rows={8}
            bind:value={markdownText}
            placeholder={t('compose.toolbar.markdownPlaceholder')}
            aria-label={t('compose.toolbar.markdown')}
            invalid={Boolean(markdownError)}
            oninput={loadMarkdownError}
          />
          {#if markdownError}<p class="field-error" role="alert">{markdownError}</p>{/if}
          <p class="hint-text">{t('compose.toolbar.markdownHint')}</p>
          <div class="flex justify-end gap-2">
            <Button variant="ghost" size="sm" onclick={() => (markdownOpen = false)}>{t('common.cancel')}</Button>
            <Button variant="primary" size="sm" onclick={submitMarkdown}>{t('compose.toolbar.markdownInsert')}</Button>
          </div>
        </div>
      </Popover>

      <div class="hidden items-center gap-0.5 md:flex">
        <span class="mx-0.5 h-4 w-px bg-border" aria-hidden="true"></span>
        <IconButton label={t('compose.toolbar.underline')} size="sm" active={activeState.underline} disabled={sourceMode} onclick={() => exec('underline')}>
          <UnderlineIcon class="size-3.5" aria-hidden="true" />
        </IconButton>
        <IconButton label={t('compose.toolbar.strike')} size="sm" active={activeState.strike} disabled={sourceMode} onclick={() => exec('strikeThrough')}>
          <Strikethrough class="size-3.5" aria-hidden="true" />
        </IconButton>
        <IconButton label={t('compose.toolbar.orderedList')} size="sm" active={activeState.orderedList} disabled={sourceMode} onclick={() => exec('insertOrderedList')}>
          <ListOrdered class="size-3.5" aria-hidden="true" />
        </IconButton>
        <IconButton label={t('compose.toolbar.blockquote')} size="sm" active={activeState.blockquote} disabled={sourceMode} onclick={toggleBlockquote}>
          <Quote class="size-3.5" aria-hidden="true" />
        </IconButton>
        <IconButton label={t('compose.toolbar.indent')} size="sm" disabled={sourceMode} onclick={() => exec('indent')}>
          <IndentIncrease class="size-3.5" aria-hidden="true" />
        </IconButton>
        <IconButton label={t('compose.toolbar.outdent')} size="sm" disabled={sourceMode} onclick={() => exec('outdent')}>
          <IndentDecrease class="size-3.5" aria-hidden="true" />
        </IconButton>
        <span class="mx-0.5 h-4 w-px bg-border" aria-hidden="true"></span>
        <IconButton label={t('compose.toolbar.alignLeft')} size="sm" active={activeState.alignLeft} disabled={sourceMode} onclick={() => setAlign('left')}>
          <AlignLeft class="size-3.5" aria-hidden="true" />
        </IconButton>
        <IconButton label={t('compose.toolbar.alignCenter')} size="sm" active={activeState.alignCenter} disabled={sourceMode} onclick={() => setAlign('center')}>
          <AlignCenter class="size-3.5" aria-hidden="true" />
        </IconButton>
        <IconButton label={t('compose.toolbar.alignRight')} size="sm" active={activeState.alignRight} disabled={sourceMode} onclick={() => setAlign('right')}>
          <AlignRight class="size-3.5" aria-hidden="true" />
        </IconButton>
        <IconButton label={t('compose.toolbar.alignJustify')} size="sm" active={activeState.alignJustify} disabled={sourceMode} onclick={() => setAlign('justify')}>
          <AlignJustify class="size-3.5" aria-hidden="true" />
        </IconButton>
        <DropdownMenu items={blockItems} triggerLabel={t('compose.toolbar.blockType')} triggerTitle={t('compose.toolbar.blockType')} triggerClass="icon-btn icon-btn-sm">
          {#snippet trigger()}<Pilcrow class="size-3.5" aria-hidden="true" />{/snippet}
        </DropdownMenu>
        <Popover bind:open={colorOpen} triggerLabel={t('compose.toolbar.color')} triggerClass="icon-btn icon-btn-sm">
          {#snippet trigger()}<Baseline class="size-3.5" aria-hidden="true" />{/snippet}
          <div class="p-2">
            <ColorPickerPanel value={currentColor()} onApply={applyColor} onDefault={clearColor} />
          </div>
        </Popover>
        <Popover triggerLabel={t('compose.toolbar.fontSize')} triggerClass="icon-btn icon-btn-sm">
          {#snippet trigger()}<Type class="size-3.5" aria-hidden="true" />{/snippet}
          <div class="flex w-44 flex-col gap-1 p-1.5">
            {#each fontSizes as f (f.value || 'default')}
              <button type="button" class="menu-item" onclick={() => applyFontSize(f.value)}>
                {f.label}
              </button>
            {/each}
          </div>
        </Popover>
        <Popover bind:open={tableOpen} triggerLabel={t('compose.toolbar.table')} triggerClass="icon-btn icon-btn-sm">
          {#snippet trigger()}<Table2 class="size-3.5" aria-hidden="true" />{/snippet}
          <TableSizePicker onInsert={insertTable} />
          {#if activeState.table}
            <div class="mx-2 h-px bg-border"></div>
            <div class="flex flex-col gap-0.5 p-1">
              {#each tableActionItems as item, index (item.label)}
                {#if item.separatorBefore}<div class="menu-separator"></div>{/if}
                <button
                  type="button"
                  class="menu-item items-center"
                  disabled={item.disabled}
                  onclick={() => { item.onSelect?.(); tableOpen = false; }}
                >
                  {#if item.icon}<item.icon class="size-3.5 shrink-0" aria-hidden="true" />{/if}
                  <span>{item.label}</span>
                </button>
              {/each}
            </div>
          {/if}
        </Popover>
        <IconButton label={t('compose.toolbar.clear')} size="sm" disabled={sourceMode} onclick={clearFormatting}>
          <RemoveFormatting class="size-3.5" aria-hidden="true" />
        </IconButton>
      </div>
    </div>

    <div class="ml-auto flex items-center gap-0.5">
      {#if fullDocument}
        <IconButton
          label={sourceMode ? t('compose.toolbar.visual') : t('compose.toolbar.htmlSource')}
          size="sm"
          active={sourceMode}
          onclick={toggleSourceMode}
        >
          {#if sourceMode}<Eye class="size-3.5" aria-hidden="true" />{:else}<CodeXml class="size-3.5" aria-hidden="true" />{/if}
        </IconButton>
      {/if}
      {#if toolbarEnd}
        <span class="mx-0.5 h-4 w-px bg-border" aria-hidden="true"></span>
        {@render toolbarEnd()}
      {/if}
      {#if !sourceMode}
        <div class="md:hidden">
          <DropdownMenu items={moreItems} triggerLabel={t('compose.toolbar.more')} triggerTitle={t('compose.toolbar.more')} triggerClass="icon-btn icon-btn-sm">
            {#snippet trigger()}<Ellipsis class="size-4" aria-hidden="true" />{/snippet}
          </DropdownMenu>
        </div>
      {/if}
    </div>
  </div>

  {#if sourceMode && fullDocument}
    <div class="border-b border-border bg-muted/20 px-3 py-1.5 text-xs text-muted-foreground">{t('compose.toolbar.sourceHint')}</div>
  {/if}

  <div class={cn('rich-body relative', sourceMode && fullDocument && 'md:grid md:grid-cols-2')}>
    <div class={cn('min-w-0 border-border md:border-r', !(sourceMode && fullDocument) && 'hidden')}>
      <div bind:this={sourceHost} class="html-source-editor"></div>
    </div>
    <div class="rich-canvas relative min-w-0">
      {#if isEmpty && placeholder && !sourceMode}
        <div class="pointer-events-none absolute left-4 top-3.5 z-[1] text-sm text-muted-foreground" aria-hidden="true">{placeholder}</div>
      {/if}
      <iframe
        bind:this={iframeEl}
        class="rich-iframe block w-full border-0 bg-white"
        sandbox="allow-same-origin"
        referrerpolicy="no-referrer"
        title={ariaLabel || t('compose.toolbarLabel')}
        srcdoc={iframeSrcdoc}
        onload={handleIframeLoad}
      ></iframe>
    </div>
  </div>
</div>

<Dialog bind:open={linkOpen} title={t('compose.toolbar.link')} size="sm" closeOnOutsideClick={false}>
  <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); applyLink(); }}>
    <FormField label={t('compose.toolbar.linkUrl')} id="rich-link-url" error={linkError}>
      <Input id="rich-link-url" bind:value={linkUrl} placeholder="https://example.com" invalid={Boolean(linkError)} autocomplete="off" />
    </FormField>
    <div class="flex flex-wrap justify-end gap-2">
      {#if activeState.link}
        <Button variant="ghost" type="button" onclick={removeLink}><Unlink class="size-3.5" aria-hidden="true" /> {t('compose.toolbar.linkRemove')}</Button>
      {/if}
      <Button variant="outline" type="button" onclick={closeLink}>{t('common.cancel')}</Button>
      <Button variant="primary" type="submit">{t('compose.toolbar.linkApply')}</Button>
    </div>
  </form>
</Dialog>

<Dialog bind:open={colorDialogOpen} title={t('compose.toolbar.color')} size="sm" closeOnOutsideClick={false}>
  <div class="flex justify-center">
    <ColorPickerPanel value={currentColor()} onApply={applyColor} onDefault={clearColor} />
  </div>
</Dialog>

<Dialog bind:open={tableDialogOpen} title={t('compose.toolbar.tableInsert')} size="sm" closeOnOutsideClick={false}>
  <div class="flex justify-center">
    <TableSizePicker onInsert={insertTable} />
  </div>
</Dialog>
