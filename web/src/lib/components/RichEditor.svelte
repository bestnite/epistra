<script lang="ts">
  import { onMount, type Snippet } from 'svelte';
  import { Editor, Node, mergeAttributes } from '@tiptap/core';
  import StarterKit from '@tiptap/starter-kit';
  import Underline from '@tiptap/extension-underline';
  import Link from '@tiptap/extension-link';
  import Image from '@tiptap/extension-image';
  import { TextStyle, Color, FontSize } from '@tiptap/extension-text-style';
  import TextAlign from '@tiptap/extension-text-align';
  import { Table, TableRow, TableHeader, TableCell } from '@tiptap/extension-table';
  import DOMPurify from 'dompurify';
  import { t } from '$lib/i18n/index.svelte';
  import { cn } from '$lib/utils';
  import { diffCodePoints } from '$lib/utils/textDiff';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import DropdownMenu, { type MenuItem } from '$lib/components/ui/DropdownMenu.svelte';
  import Popover from '$lib/components/ui/Popover.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import FormField from '$lib/components/FormField.svelte';
  import { registerEditableController } from '$lib/editable-context';
  import {
    Undo2, Redo2, Bold, Italic, Underline as UnderlineIcon, Strikethrough, List, ListOrdered,
    Quote, IndentIncrease, IndentDecrease, AlignLeft, AlignCenter, AlignRight, AlignJustify,
    Link as LinkIcon, Unlink, Table2, ImagePlus, Eraser, Baseline, Type, Ellipsis,
    TableProperties, Rows3, Columns3, Trash2, RemoveFormatting, Heading2
  } from '@lucide/svelte';

  interface ImagePickResult {
    uploadId: string;
    previewUrl: string;
    alt?: string;
  }

  let {
    value = $bindable(''),
    placeholder = '',
    ariaLabel = '',
    compact = false,
    imageUrls = {},
    onPickImage,
    toolbarEnd
  }: {
    value?: string;
    placeholder?: string;
    ariaLabel?: string;
    compact?: boolean;
    imageUrls?: Record<string, string>;
    onPickImage?: (file: File, pos: number) => void;
    toolbarEnd?: Snippet;
  } = $props();

  const SignatureBlock = Node.create({
    name: 'signatureBlock',
    group: 'block',
    content: 'block*',
    defining: true,
    parseHTML() {
      return [{ tag: 'div[data-mail-signature]' }];
    },
    renderHTML({ HTMLAttributes }) {
      return ['div', mergeAttributes(HTMLAttributes, { 'data-mail-signature': 'auto', class: 'mail-signature-block' }), 0];
    }
  });

  const MailImage = Image.extend({
    addAttributes() {
      return {
        src: { default: null },
        alt: { default: null },
        title: { default: null },
        uploadId: {
          default: null,
          parseHTML: (el: HTMLElement) => el.getAttribute('data-upload-id'),
          renderHTML: (attrs: Record<string, unknown>) => (attrs.uploadId ? { 'data-upload-id': attrs.uploadId } : {})
        }
      };
    }
  });

  let editorEl = $state<HTMLDivElement | null>(null);
  let fileInput = $state<HTMLInputElement | null>(null);
  let editor: Editor | null = null;
  let rev = $state(0);
  let isEmpty = $state(true);
  let lastEmitted = '';
  let mounted = false;

  // Link dialog state
  let linkOpen = $state(false);
  let linkUrl = $state('');
  let linkError = $state('');
  let hadSelectionForLink = 0;

  const extensions = [
    StarterKit.configure({ link: false, underline: false }),
    Underline,
    Link.configure({ openOnClick: false, autolink: true, linkOnPaste: true, protocols: ['http', 'https', 'mailto'] }),
    MailImage.configure({ inline: true, allowBase64: false }),
    TextStyle,
    Color,
    FontSize,
    TextAlign.configure({ types: ['heading', 'paragraph'] }),
    Table.configure({ resizable: false }),
    TableRow,
    TableHeader,
    TableCell,
    SignatureBlock
  ];

  function renderForEditor(raw: string): string {
    if (!raw) return '';
    const doc = new DOMParser().parseFromString(`<div id="root">${raw}</div>`, 'text/html');
    const root = doc.getElementById('root');
    if (!root) return '';
    root.querySelectorAll('img').forEach((img) => {
      const uid = img.getAttribute('data-upload-id');
      if (uid) {
        img.setAttribute('data-upload-id', uid);
        img.setAttribute('src', imageUrls[uid] || '');
        if (!img.hasAttribute('alt')) img.setAttribute('alt', '');
      } else {
        img.remove();
      }
    });
    root.querySelectorAll('script, style, iframe, object, embed, form').forEach((n) => n.remove());
    return root.innerHTML;
  }

  function serializeFromEditor(ed: Editor): string {
    if (ed.isEmpty) return '';
    const doc = new DOMParser().parseFromString(`<div id="root">${ed.getHTML()}</div>`, 'text/html');
    const root = doc.getElementById('root');
    if (!root) return '';
    root.querySelectorAll('img').forEach((img) => {
      const uid = img.getAttribute('data-upload-id');
      if (!uid) {
        img.remove();
        return;
      }
      // Serialize private upload references only; never leak blob or remote URLs.
      Array.from(img.attributes).forEach((attr) => {
        if (!['data-upload-id', 'alt', 'title'].includes(attr.name)) img.removeAttribute(attr.name);
      });
      img.setAttribute('data-upload-id', uid);
    });
    root.querySelectorAll('[contenteditable], [draggable]').forEach((el) => {
      el.removeAttribute('contenteditable');
      el.removeAttribute('draggable');
    });
    return root.innerHTML;
  }

  function bump() {
    rev += 1;
    if (editor) {
      isEmpty = editor.isEmpty;
    }
  }

  function ping() {
    rev += 1;
    if (editor) isEmpty = editor.isEmpty;
  }

  // ProseMirror emits selection/blur synchronously while Svelte may still be
  // flushing an update (for example when a click disables the send button).
  // Defer those bookkeeping writes out of the flush to avoid state_unsafe_mutation.
  function schedulePing() {
    setTimeout(() => {
      if (mounted) ping();
    }, 0);
  }

  function emitFromEditor(ed: Editor) {
    const next = serializeFromEditor(ed);
    lastEmitted = next;
    if (next !== value) value = next;
    bump();
  }

  onMount(() => {
    if (!editorEl) return;
    const initial = renderForEditor(value);
    lastEmitted = value;
    editor = new Editor({
      element: editorEl,
      extensions,
      content: initial,
      editorProps: {
        attributes: {
          class: 'focus:outline-none',
          'aria-label': ariaLabel,
          role: 'textbox',
          'aria-multiline': 'true'
        },
        transformPastedHTML(html: string) {
          const clean = DOMPurify.sanitize(html, {
            FORBID_TAGS: ['img', 'script', 'style', 'iframe', 'object', 'embed', 'form', 'input', 'button', 'link', 'meta'],
            FORBID_ATTR: ['style', 'srcset', 'onerror', 'onload']
          });
          return clean;
        }
      },
      onUpdate({ editor: ed }) {
        emitFromEditor(ed);
      },
      onSelectionUpdate() {
        schedulePing();
      },
      onFocus() {
        schedulePing();
      },
      onBlur() {
        schedulePing();
      }
    });
    mounted = true;
    isEmpty = editor.isEmpty;
    const unregisterContextMenu = registerEditableController(editor.view.dom as HTMLElement, {
      readOnly: () => !editor?.isEditable,
      selectionText: () => {
        const ed = editor;
        if (!ed) return '';
        const { from, to } = ed.state.selection;
        return from === to ? '' : ed.state.doc.textBetween(from, to, ' ', ' ');
      },
      focus: () => {
        editor?.commands.focus();
      },
      insertText: (text: string) => {
        const ed = editor;
        if (!ed) return;
        ed.commands.focus();
        ed.view.pasteText(text);
      },
      deleteSelection: () => {
        editor?.chain().focus().deleteSelection().run();
      },
      selectAll: () => {
        editor?.chain().focus().selectAll().run();
      }
    });
    editorEl.addEventListener('paste', handleEditorPaste, true);
    return () => {
      unregisterContextMenu();
      editorEl?.removeEventListener('paste', handleEditorPaste, true);
      editor?.destroy();
      editor = null;
      mounted = false;
    };
  });

  // External value changes (loading another draft / resetting signature).
  $effect(() => {
    const external = value;
    if (!mounted || !editor) return;
    if (external === lastEmitted) return;
    const html = renderForEditor(external);
    lastEmitted = external;
    editor.commands.setContent(html, { emitUpdate: false });
    isEmpty = editor.isEmpty;
    rev += 1;
  });

  // Keep preview URLs for already-inserted images in sync without rewriting the bound HTML.
  $effect(() => {
    const urls = imageUrls;
    if (!mounted || !editor) return;
    const ed = editor;
    let tr = ed.state.tr;
    let changed = false;
    ed.state.doc.descendants((node, pos) => {
      if (node.type.name === 'image' && node.attrs.uploadId) {
        const desired = urls[node.attrs.uploadId] || '';
        if (node.attrs.src !== desired) {
          tr = tr.setNodeMarkup(pos, undefined, { ...node.attrs, src: desired });
          changed = true;
        }
      }
    });
    if (changed) ed.view.dispatch(tr);
  });

  $effect(() => {
    if (editor) editor.view.dom.setAttribute('aria-label', ariaLabel);
    if (editor) editor.view.dom.setAttribute('data-placeholder', placeholder);
  });

  function handleEditorPaste(event: ClipboardEvent) {
    if (!onPickImage || !editor) return;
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
    const pos = editor.state.selection.from;
    for (const file of files) onPickImage(file, pos);
  }

  function handleFilePick(event: Event) {
    const input = event.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    if (file && editor && onPickImage) {
      onPickImage(file, editor.state.selection.from);
    }
    input.value = '';
  }

  function can(fn: () => boolean | undefined): boolean {
    rev;
    try {
      return Boolean(fn());
    } catch {
      return false;
    }
  }

  function active(name: string, attrs?: Record<string, unknown>): boolean {
    rev;
    try {
      return editor?.isActive(name, attrs) ?? false;
    } catch {
      return false;
    }
  }

  function run(fn: (chain: any) => unknown) {
    if (!editor) return;
    const chain = editor.chain().focus();
    fn(chain);
    rev += 1;
  }

  export function insertHtmlAt(html: string, pos?: number) {
    if (!editor) return;
    const at = pos ?? editor.state.selection.from;
    editor.chain().focus().insertContentAt(Math.max(0, Math.min(at, editor.state.doc.content.size)), html).run();
    rev += 1;
  }

  export function insertImageAt(image: ImagePickResult, pos?: number) {
    if (!editor) return;
    const at = pos ?? editor.state.selection.from;
    const clamped = Math.max(0, Math.min(at, editor.state.doc.content.size));
    editor.chain().focus().insertContentAt(clamped, {
      type: 'image',
      attrs: { src: image.previewUrl, alt: image.alt ?? '', uploadId: image.uploadId }
    }).run();
    rev += 1;
  }

  export function insertImage(image: ImagePickResult) {
    if (!editor) return;
    editor.chain().focus().setImage({ src: image.previewUrl, alt: image.alt ?? '', uploadId: image.uploadId } as never).run();
    rev += 1;
  }

  export function updateImageAlt(uploadId: string, alt: string) {
    if (!editor) return;
    const ed = editor;
    let tr = ed.state.tr;
    let changed = false;
    ed.state.doc.descendants((node, pos) => {
      if (node.type.name === 'image' && node.attrs.uploadId === uploadId) {
        tr = tr.setNodeMarkup(pos, undefined, { ...node.attrs, alt });
        changed = true;
      }
    });
    if (changed) {
      ed.view.dispatch(tr);
      rev += 1;
    }
  }

  export function removeUploadImage(uploadId: string): boolean {
    if (!editor) return false;
    const ed = editor;
    const ranges: { from: number; to: number }[] = [];
    ed.state.doc.descendants((node, pos) => {
      if (node.type.name === 'image' && node.attrs.uploadId === uploadId) {
        ranges.push({ from: pos, to: pos + node.nodeSize });
      }
    });
    if (!ranges.length) return false;
    const tr = ed.state.tr;
    for (const r of ranges.sort((a, b) => b.from - a.from)) tr.delete(r.from, r.to);
    ed.view.dispatch(tr);
    rev += 1;
    return true;
  }

  function firstQuotePos(): number | null {
    if (!editor) return null;
    let found: number | null = null;
    editor.state.doc.descendants((node, pos) => {
      if (found !== null) return false;
      if (node.type.name === 'blockquote' && pos > 0) {
        found = pos;
        return false;
      }
      return true;
    });
    return found;
  }

  export function insertSignature(html: string, beforeQuote = true): string | null {
    if (!editor) return null;
    const wrapped = `<div data-mail-signature="auto">${html}</div>`;
    const quotePos = beforeQuote ? firstQuotePos() : null;
    if (quotePos !== null) {
      editor.chain().focus().insertContentAt(quotePos, wrapped).run();
    } else {
      editor.chain().focus().insertContentAt(editor.state.doc.content.size, wrapped).run();
    }
    rev += 1;
    return signatureState()?.baseline ?? null;
  }

  export function appendBlock(html: string): void {
    if (!editor) return;
    editor.chain().focus().insertContentAt(editor.state.doc.content.size, html).run();
    rev += 1;
  }

  export function signatureState(): { present: boolean; baseline: string } | null {
    if (!editor) return null;
    const ed = editor;
    let result: { present: boolean; baseline: string } | null = null;
    ed.state.doc.descendants((node, pos) => {
      if (result) return false;
      if (node.type.name === 'signatureBlock') {
        const slice = ed.state.doc.slice(pos, pos + node.nodeSize);
        result = {
          present: true,
          baseline: JSON.stringify(slice.content.toJSON())
        };
        return false;
      }
      return true;
    });
    return result;
  }

  export function replaceSignature(html: string, beforeQuote = true): boolean {
    if (!editor) return false;
    const ed = editor;
    let range: { from: number; to: number } | null = null;
    ed.state.doc.descendants((node, pos) => {
      if (range) return false;
      if (node.type.name === 'signatureBlock') {
        range = { from: pos, to: pos + node.nodeSize };
        return false;
      }
      return true;
    });
    if (!range) {
      insertSignature(html, beforeQuote);
      return false;
    }
    const wrapped = `<div data-mail-signature="auto">${html}</div>`;
    const r = range as { from: number; to: number };
    ed.chain().focus().insertContentAt({ from: r.from, to: r.to }, wrapped).run();
    rev += 1;
    return true;
  }

  export function removeSignature(): boolean {
    if (!editor) return false;
    const ed = editor;
    let range: { from: number; to: number } | null = null;
    ed.state.doc.descendants((node, pos) => {
      if (range) return false;
      if (node.type.name === 'signatureBlock') {
        range = { from: pos, to: pos + node.nodeSize };
        return false;
      }
      return true;
    });
    if (!range) return false;
    const r = range as { from: number; to: number };
    ed.view.dispatch(ed.state.tr.delete(r.from, r.to));
    rev += 1;
    return true;
  }

  export function focus() {
    editor?.commands.focus();
  }

  export function getHtml(): string {
    return editor ? serializeFromEditor(editor) : value;
  }

  export function getText(): string {
    return editor?.getText({ blockSeparator: '\n' }) ?? '';
  }

  export function selectionPos(): number {
    return editor?.state.selection.from ?? 0;
  }

  interface RichPolishUnit {
    ch: string;
    pos: number;
    marks: readonly any[];
  }

  interface RichPolishPart {
    units: RichPolishUnit[];
    text: string;
  }

  interface RichPolishSnapshot {
    key: string;
    scope: 'selection' | 'body';
    text: string;
    skipped: boolean;
    docJson: string;
    parts: RichPolishPart[];
  }

  let polishSeq = 0;
  let polishSnapshot: RichPolishSnapshot | null = null;

  function buildPolishSnapshot(scope: 'selection' | 'body', from: number, to: number) {
    const ed = editor;
    if (!ed) return null;
    const parts: RichPolishPart[] = [];
    let skipped = false;
    const hasSelection = scope === 'selection';
    ed.state.doc.descendants((node: any, pos: number) => {
      if (node.type.name === 'signatureBlock') return false;
      if (!node.isTextblock) return true;
      const contentStart = pos + 1;
      let relFrom = 0;
      let relTo = node.content.size;
      if (hasSelection) {
        const absFrom = Math.max(from, contentStart);
        const absTo = Math.min(to, contentStart + node.content.size);
        if (absFrom >= absTo) return false;
        relFrom = absFrom - contentStart;
        relTo = absTo - contentStart;
      }
      let eligible = true;
      node.forEach((child: any) => {
        if (!child.isText) eligible = false;
      });
      if (!eligible || node.textContent.includes('\n') || node.textContent.includes('\r')) {
        if (node.textContent.trim() || (hasSelection && relFrom < relTo)) skipped = true;
        return false;
      }
      const units: RichPolishUnit[] = [];
      node.forEach((child: any, offset: number) => {
        if (!child.isText) return;
        const sliceFrom = Math.max(relFrom, offset);
        const sliceTo = Math.min(relTo, offset + child.nodeSize);
        if (sliceFrom >= sliceTo) return;
        const str = child.text.slice(sliceFrom - offset, sliceTo - offset);
        const childPos = contentStart + sliceFrom;
        let i = 0;
        while (i < str.length) {
          const cp = str.codePointAt(i);
          if (cp === undefined) break;
          const ch = String.fromCodePoint(cp);
          units.push({ ch, pos: childPos + i, marks: child.marks });
          i += ch.length;
        }
      });
      if (!units.length) return false;
      const text = units.map((unit) => unit.ch).join('');
      if (!text.trim()) return false;
      parts.push({ units, text });
      return false;
    });
    return { scope, text: parts.map((part) => part.text).join('\n'), skipped, parts, docJson: JSON.stringify(ed.state.doc.toJSON()) };
  }

  export function polishTarget(): { key: string; text: string; scope: 'selection' | 'body'; skipped: boolean; unsupported: boolean } {
    const ed = editor;
    if (!ed) return { key: '', text: '', scope: 'body', skipped: false, unsupported: true };
    const selection = ed.state.selection;
    const scope: 'selection' | 'body' = selection.empty ? 'body' : 'selection';
    const built = buildPolishSnapshot(scope, selection.from, selection.to);
    if (!built || built.parts.length === 0) {
      return { key: '', text: '', scope, skipped: built?.skipped ?? false, unsupported: Boolean(built?.skipped) };
    }
    polishSeq += 1;
    const snapshot: RichPolishSnapshot = { ...built, key: `rich-polish-${polishSeq}` };
    polishSnapshot = snapshot;
    return { key: snapshot.key, text: snapshot.text, scope, skipped: snapshot.skipped, unsupported: false };
  }

  export function applyPolish(key: string, newText: string): 'ok' | 'changed' | 'unsupported' {
    const ed = editor;
    const snapshot = polishSnapshot;
    if (!ed || !snapshot || snapshot.key !== key || JSON.stringify(ed.state.doc.toJSON()) !== snapshot.docJson) {
      return 'changed';
    }
    const lines = newText.replace(/\r\n?/g, '\n').split('\n');
    if (lines.length !== snapshot.parts.length) return 'unsupported';
    const operations: { from: number; to: number; inserted: string; marks: readonly any[] }[] = [];
    for (let i = 0; i < snapshot.parts.length; i += 1) {
      const part = snapshot.parts[i];
      const next = lines[i];
      if (next === part.text) continue;
      const edits = diffCodePoints(part.text, next);
      if (!edits) return 'unsupported';
      for (const edit of edits) {
        const units = part.units;
        let from: number;
        let to: number;
        let marks: readonly any[];
        if (edit.start < edit.end) {
          from = units[edit.start].pos;
          const last = units[edit.end - 1];
          to = last.pos + last.ch.length;
          marks = units[edit.start].marks;
        } else {
          if (edit.start < units.length) {
            from = units[edit.start].pos;
          } else {
            const last = units[units.length - 1];
            from = last.pos + last.ch.length;
          }
          to = from;
          if (edit.start > 0) marks = units[edit.start - 1].marks;
          else marks = units[0].marks;
        }
        operations.push({ from, to, inserted: edit.inserted, marks });
      }
    }
    if (!operations.length) {
      polishSnapshot = null;
      return 'ok';
    }
    operations.sort((a, b) => b.from - a.from || b.to - a.to);
    const tr = ed.state.tr;
    for (const op of operations) {
      if (!op.inserted) {
        if (op.to > op.from) tr.delete(op.from, op.to);
      } else if (op.to > op.from) {
        tr.replaceWith(op.from, op.to, ed.schema.text(op.inserted, op.marks as any));
      } else {
        tr.insert(op.from, ed.schema.text(op.inserted, op.marks as any));
      }
    }
    if (!tr.docChanged) return 'ok';
    ed.view.dispatch(tr);
    rev += 1;
    polishSnapshot = null;
    return 'ok';
  }

  export function insertBlocksBeforeSignature(html: string): void {
    if (!editor || !html) return;
    const ed = editor;
    let insertPos = ed.state.doc.content.size;
    ed.state.doc.forEach((node: any, offset: number) => {
      if (node.type.name === 'signatureBlock' && insertPos === ed.state.doc.content.size) insertPos = offset;
    });
    ed.chain().focus().insertContentAt(insertPos, html).run();
    rev += 1;
  }

  export function replaceBodyKeepSignature(html: string): void {
    if (!editor || !html) return;
    const ed = editor;
    let sigFrom = -1;
    let sigTo = -1;
    ed.state.doc.forEach((node: any, offset: number) => {
      if (sigFrom >= 0) return;
      if (node.type.name === 'signatureBlock') {
        sigFrom = offset;
        sigTo = offset + node.nodeSize;
      }
    });
    if (sigFrom < 0) {
      ed.chain().focus().insertContentAt({ from: 0, to: ed.state.doc.content.size }, html).run();
      rev += 1;
      return;
    }
    const tr = ed.state.tr;
    if (sigTo < ed.state.doc.content.size) tr.delete(sigTo, ed.state.doc.content.size);
    if (sigFrom > 0) tr.delete(0, sigFrom);
    if (tr.docChanged) ed.view.dispatch(tr);
    ed.chain().focus().insertContentAt(0, html).run();
    rev += 1;
  }


  function openPicker() {
    fileInput?.click();
  }

  function openLinkDialog() {
    if (!editor) return;
    hadSelectionForLink = editor.state.selection.from;
    linkUrl = (editor.getAttributes('link').href as string) || '';
    linkError = '';
    linkOpen = true;
  }

  function applyLink() {
    if (!editor) return;
    const url = linkUrl.trim();
    if (!/^(https?:\/\/|mailto:)/i.test(url)) {
      linkError = t('compose.toolbar.linkInvalid');
      return;
    }
    editor.chain().focus().setTextSelection(hadSelectionForLink).extendMarkRange('link').setLink({ href: url }).run();
    linkOpen = false;
    rev += 1;
  }

  function removeLink() {
    if (!editor) return;
    editor.chain().focus().setTextSelection(hadSelectionForLink).extendMarkRange('link').unsetLink().run();
    linkOpen = false;
    rev += 1;
  }

  const tableItems = $derived<MenuItem[]>([
    { label: t('compose.toolbar.tableInsert'), icon: Table2, onSelect: () => run((c) => c.insertTable({ rows: 3, cols: 3, withHeaderRow: true }).run()) },
    { label: t('compose.toolbar.tableAddRow'), icon: Rows3, onSelect: () => run((c) => c.addRowAfter().run()), disabled: !active('table') },
    { label: t('compose.toolbar.tableAddCol'), icon: Columns3, onSelect: () => run((c) => c.addColumnAfter().run()), disabled: !active('table') },
    { label: t('compose.toolbar.tableDeleteRow'), icon: Trash2, onSelect: () => run((c) => c.deleteRow().run()), disabled: !active('table') },
    { label: t('compose.toolbar.tableDeleteCol'), icon: Trash2, onSelect: () => run((c) => c.deleteColumn().run()), disabled: !active('table') },
    { label: t('compose.toolbar.tableToggleHeader'), icon: Heading2, onSelect: () => run((c) => c.toggleHeaderRow().run()), disabled: !active('table') },
    { label: t('compose.toolbar.tableDelete'), icon: Trash2, destructive: true, separatorBefore: true, onSelect: () => run((c) => c.deleteTable().run()), disabled: !active('table') }
  ]);

  const colors = [
    { value: '', label: t('compose.toolbar.colorDefault') },
    { value: '#b91c1c', label: '#b91c1c' },
    { value: '#c2410c', label: '#c2410c' },
    { value: '#15803d', label: '#15803d' },
    { value: '#1d4ed8', label: '#1d4ed8' },
    { value: '#7e22ce', label: '#7e22ce' }
  ];

  const fontSizes = $derived([
    { value: '', label: t('compose.toolbar.fontDefault') },
    { value: '12px', label: t('compose.toolbar.fontSmall') },
    { value: '14px', label: t('compose.toolbar.fontNormal') },
    { value: '18px', label: t('compose.toolbar.fontLarge') },
    { value: '24px', label: t('compose.toolbar.fontXLarge') }
  ]);

  const moreItems = $derived<MenuItem[]>([
    { label: t('compose.toolbar.underline'), icon: UnderlineIcon, onSelect: () => run((c) => c.toggleUnderline().run()) },
    { label: t('compose.toolbar.strike'), icon: Strikethrough, onSelect: () => run((c) => c.toggleStrike().run()) },
    { label: t('compose.toolbar.orderedList'), icon: ListOrdered, onSelect: () => run((c) => c.toggleOrderedList().run()) },
    { label: t('compose.toolbar.blockquote'), icon: Quote, onSelect: () => run((c) => c.toggleBlockquote().run()) },
    { label: t('compose.toolbar.indent'), icon: IndentIncrease, onSelect: () => run((c) => c.sinkListItem('listItem').run()), disabled: !can(() => editor?.can().chain().sinkListItem('listItem').run()) },
    { label: t('compose.toolbar.outdent'), icon: IndentDecrease, onSelect: () => run((c) => c.liftListItem('listItem').run()), disabled: !can(() => editor?.can().chain().liftListItem('listItem').run()) },
    { label: t('compose.toolbar.alignLeft'), icon: AlignLeft, onSelect: () => run((c) => c.setTextAlign('left').run()) },
    { label: t('compose.toolbar.alignCenter'), icon: AlignCenter, onSelect: () => run((c) => c.setTextAlign('center').run()) },
    { label: t('compose.toolbar.alignRight'), icon: AlignRight, onSelect: () => run((c) => c.setTextAlign('right').run()) },
    { label: t('compose.toolbar.alignJustify'), icon: AlignJustify, onSelect: () => run((c) => c.setTextAlign('justify').run()) },
    ...fontSizes.map((f) => ({
      label: `${t('compose.toolbar.fontSize')}: ${f.label}`,
      icon: Type,
      onSelect: () => run((c) => (f.value ? c.setFontSize(f.value).run() : c.unsetFontSize().run()))
    })),
    ...colors.map((c) => ({
      label: `${t('compose.toolbar.color')}: ${c.label}`,
      icon: Baseline,
      onSelect: () => run((ch) => (c.value ? ch.setColor(c.value).run() : ch.unsetColor().run()))
    })),
    ...tableItems,
    { label: t('compose.toolbar.clear'), icon: Eraser, separatorBefore: true, onSelect: () => run((c) => c.unsetAllMarks().clearNodes().run()) }
  ]);
</script>

<div class={cn('rich-editor overflow-hidden rounded-md border border-input bg-background', compact && 'rich-signature')} onpaste={handleEditorPaste}>
  <div class="flex flex-wrap items-center gap-0.5 border-b border-border bg-muted/35 px-1.5 py-1" role="toolbar" aria-label={t('compose.toolbarLabel')}>
    <IconButton label={t('compose.toolbar.undo')} size="sm" disabled={!can(() => editor?.can().chain().undo().run())} onclick={() => run((c) => c.undo().run())}>
      <Undo2 class="size-3.5" aria-hidden="true" />
    </IconButton>
    <IconButton label={t('compose.toolbar.redo')} size="sm" disabled={!can(() => editor?.can().chain().redo().run())} onclick={() => run((c) => c.redo().run())}>
      <Redo2 class="size-3.5" aria-hidden="true" />
    </IconButton>
    <span class="mx-0.5 h-4 w-px bg-border" aria-hidden="true"></span>
    <IconButton label={t('compose.toolbar.bold')} size="sm" active={active('bold')} onclick={() => run((c) => c.toggleBold().run())}>
      <Bold class="size-3.5" aria-hidden="true" />
    </IconButton>
    <IconButton label={t('compose.toolbar.italic')} size="sm" active={active('italic')} onclick={() => run((c) => c.toggleItalic().run())}>
      <Italic class="size-3.5" aria-hidden="true" />
    </IconButton>
    <IconButton label={t('compose.toolbar.link')} size="sm" active={active('link')} onclick={openLinkDialog}>
      <LinkIcon class="size-3.5" aria-hidden="true" />
    </IconButton>
    <IconButton label={t('compose.toolbar.bulletList')} size="sm" active={active('bulletList')} onclick={() => run((c) => c.toggleBulletList().run())}>
      <List class="size-3.5" aria-hidden="true" />
    </IconButton>
    {#if onPickImage}
      <IconButton label={t('compose.toolbar.image')} size="sm" onclick={openPicker}>
        <ImagePlus class="size-3.5" aria-hidden="true" />
      </IconButton>
      <input bind:this={fileInput} type="file" accept="image/png,image/jpeg,image/gif,image/webp" class="hidden" onchange={handleFilePick} aria-hidden="true" tabindex="-1" />
    {/if}

    <div class="hidden items-center gap-0.5 md:flex">
      <span class="mx-0.5 h-4 w-px bg-border" aria-hidden="true"></span>
      <IconButton label={t('compose.toolbar.underline')} size="sm" active={active('underline')} onclick={() => run((c) => c.toggleUnderline().run())}>
        <UnderlineIcon class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.strike')} size="sm" active={active('strike')} onclick={() => run((c) => c.toggleStrike().run())}>
        <Strikethrough class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.orderedList')} size="sm" active={active('orderedList')} onclick={() => run((c) => c.toggleOrderedList().run())}>
        <ListOrdered class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.blockquote')} size="sm" active={active('blockquote')} onclick={() => run((c) => c.toggleBlockquote().run())}>
        <Quote class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.indent')} size="sm" disabled={!can(() => editor?.can().chain().sinkListItem('listItem').run())} onclick={() => run((c) => c.sinkListItem('listItem').run())}>
        <IndentIncrease class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.outdent')} size="sm" disabled={!can(() => editor?.can().chain().liftListItem('listItem').run())} onclick={() => run((c) => c.liftListItem('listItem').run())}>
        <IndentDecrease class="size-3.5" aria-hidden="true" />
      </IconButton>
      <span class="mx-0.5 h-4 w-px bg-border" aria-hidden="true"></span>
      <IconButton label={t('compose.toolbar.alignLeft')} size="sm" active={active('paragraph', { textAlign: 'left' }) || active('heading', { textAlign: 'left' })} onclick={() => run((c) => c.setTextAlign('left').run())}>
        <AlignLeft class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.alignCenter')} size="sm" active={active('paragraph', { textAlign: 'center' }) || active('heading', { textAlign: 'center' })} onclick={() => run((c) => c.setTextAlign('center').run())}>
        <AlignCenter class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.alignRight')} size="sm" active={active('paragraph', { textAlign: 'right' }) || active('heading', { textAlign: 'right' })} onclick={() => run((c) => c.setTextAlign('right').run())}>
        <AlignRight class="size-3.5" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('compose.toolbar.alignJustify')} size="sm" active={active('paragraph', { textAlign: 'justify' }) || active('heading', { textAlign: 'justify' })} onclick={() => run((c) => c.setTextAlign('justify').run())}>
        <AlignJustify class="size-3.5" aria-hidden="true" />
      </IconButton>
      <Popover triggerLabel={t('compose.toolbar.color')} triggerClass="icon-btn icon-btn-sm">
        {#snippet trigger()}<Baseline class="size-3.5" aria-hidden="true" />{/snippet}
        <div class="flex w-44 flex-col gap-1 p-1.5">
          {#each colors as c (c.value || 'default')}
            <button type="button" class="menu-item items-center" onclick={() => run((ch) => (c.value ? ch.setColor(c.value).run() : ch.unsetColor().run()))}>
              {#if c.value}
                <span class="size-3.5 rounded-sm border border-border" style={`background:${c.value}`}></span>
              {:else}
                <Baseline class="size-3.5" aria-hidden="true" />
              {/if}
              <span>{c.label}</span>
            </button>
          {/each}
        </div>
      </Popover>
      <Popover triggerLabel={t('compose.toolbar.fontSize')} triggerClass="icon-btn icon-btn-sm">
        {#snippet trigger()}<Type class="size-3.5" aria-hidden="true" />{/snippet}
        <div class="flex w-44 flex-col gap-1 p-1.5">
          {#each fontSizes as f (f.value || 'default')}
            <button type="button" class="menu-item" onclick={() => run((ch) => (f.value ? ch.setFontSize(f.value).run() : ch.unsetFontSize().run()))}>
              {f.label}
            </button>
          {/each}
        </div>
      </Popover>
      <DropdownMenu items={tableItems} triggerLabel={t('compose.toolbar.table')} triggerTitle={t('compose.toolbar.table')} triggerClass="icon-btn icon-btn-sm">
        {#snippet trigger()}<Table2 class="size-3.5" aria-hidden="true" />{/snippet}
      </DropdownMenu>
      <IconButton label={t('compose.toolbar.clear')} size="sm" onclick={() => run((c) => c.unsetAllMarks().clearNodes().run())}>
        <RemoveFormatting class="size-3.5" aria-hidden="true" />
      </IconButton>
    </div>

    <div class="ml-auto flex items-center gap-0.5">
      {#if toolbarEnd}
        <span class="mx-0.5 h-4 w-px bg-border" aria-hidden="true"></span>
        {@render toolbarEnd()}
      {/if}
      <div class="md:hidden">
        <DropdownMenu items={moreItems} triggerLabel={t('compose.toolbar.more')} triggerTitle={t('compose.toolbar.more')} triggerClass="icon-btn icon-btn-sm">
          {#snippet trigger()}<Ellipsis class="size-4" aria-hidden="true" />{/snippet}
        </DropdownMenu>
      </div>
    </div>
  </div>

  <div class="relative">
    {#if isEmpty && placeholder}
      <div class="pointer-events-none absolute left-4 top-3.5 z-[1] text-sm text-muted-foreground" aria-hidden="true">{placeholder}</div>
    {/if}
    <div bind:this={editorEl}></div>
  </div>
</div>

<Dialog bind:open={linkOpen} title={t('compose.toolbar.link')} size="sm" closeOnOutsideClick={false}>
  <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); applyLink(); }}>
    <FormField label={t('compose.toolbar.linkUrl')} id="rich-link-url" error={linkError}>
      <Input id="rich-link-url" bind:value={linkUrl} placeholder="https://example.com" invalid={Boolean(linkError)} autocomplete="off" />
    </FormField>
    <div class="flex flex-wrap justify-end gap-2">
      {#if active('link')}
        <Button variant="ghost" type="button" onclick={removeLink}><Unlink class="size-3.5" aria-hidden="true" /> {t('compose.toolbar.linkRemove')}</Button>
      {/if}
      <Button variant="outline" type="button" onclick={() => { linkOpen = false; linkError = ''; }}>{t('common.cancel')}</Button>
      <Button variant="primary" type="submit">{t('compose.toolbar.linkApply')}</Button>
    </div>
  </form>
</Dialog>
