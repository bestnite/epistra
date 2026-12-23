<script lang="ts">
  import { onMount } from 'svelte';
  import { ClipboardPaste, Copy, Scissors, SquareDashed } from '@lucide/svelte';
  import MessageContextMenu, { type ContextMenuItem } from '$lib/components/MessageContextMenu.svelte';
  import { t } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import {
    domSelectionSnapshot,
    EDITABLE_CONTEXT_MENU_EVENT,
    resolveEditable,
    restoreDomSelection,
    type EditableContextMenuDetail,
    type EditableTarget
  } from '$lib/editable-context';

  let open = $state(false);
  let x = $state(0);
  let y = $state(0);
  let items = $state<ContextMenuItem[]>([]);

  async function writeClipboard(text: string): Promise<boolean> {
    try {
      if (!navigator.clipboard?.writeText) return false;
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      return false;
    }
  }

  function toastError(title: string): void {
    app.toast({ title, variant: 'destructive' });
  }

  function copySelection(target: EditableTarget | null, text: string, range: Range | null): void {
    void (async () => {
      if (await writeClipboard(text)) return;
      // Fallback: let the browser copy the restored selection synchronously.
      if (target) {
        target.focus();
      } else if (range) {
        restoreDomSelection(range);
      }
      try {
        if (document.execCommand('copy')) return;
      } catch {
        // Fall through to the toast.
      }
      toastError(t('common.copyFailed'));
    })();
  }

  function cutSelection(target: EditableTarget): void {
    if (target.cut()) return;
    void (async () => {
      if (!(await writeClipboard(target.text))) {
        toastError(t('common.copyFailed'));
        return;
      }
      target.deleteSelection();
    })();
  }

  async function pasteSelection(target: EditableTarget): Promise<void> {
    let text: string;
    try {
      if (!navigator.clipboard?.readText) throw new Error('clipboard unavailable');
      text = await navigator.clipboard.readText();
    } catch {
      toastError(t('common.pasteBlocked'));
      return;
    }
    if (!text) return;
    target.insertText(text);
  }

  function presentMenu(
    editable: EditableTarget | null,
    selection: { text: string; range: Range | null },
    atX: number,
    atY: number
  ): void {
    const next: ContextMenuItem[] = [];
    if (editable && !editable.readOnly && selection.text) {
      next.push({
        id: 'cut',
        label: t('common.cut'),
        icon: Scissors,
        onSelect: () => cutSelection(editable)
      });
    }
    if (selection.text) {
      next.push({
        id: 'copy',
        label: t('common.copy'),
        icon: Copy,
        onSelect: () => copySelection(editable, selection.text, selection.range)
      });
    }
    if (editable && !editable.readOnly) {
      next.push({
        id: 'paste',
        label: t('common.paste'),
        icon: ClipboardPaste,
        onSelect: () => { void pasteSelection(editable); }
      });
    }
    if (editable) {
      next.push({
        id: 'select-all',
        label: t('common.selectAll'),
        icon: SquareDashed,
        separatorBefore: next.length > 0,
        onSelect: () => editable.selectAll()
      });
    }
    if (!next.length) return;

    items = next;
    x = atX;
    y = atY;
    open = true;
  }

  function onContextMenu(event: MouseEvent): void {
    if (event.defaultPrevented) return;

    const editable = resolveEditable(event.target);
    const selection = editable ? { text: editable.text, range: editable.range } : domSelectionSnapshot();

    // Keep the browser menu suppressed across the app; only open our menu when
    // there is an editing action or a copyable selection to offer.
    event.preventDefault();
    if (!editable && !selection.text) return;

    presentMenu(editable, selection, event.clientX, event.clientY);
  }

  function onForwardedContextMenu(event: Event): void {
    const detail = (event as CustomEvent<EditableContextMenuDetail>).detail;
    if (!detail?.target) return;
    presentMenu(detail.target, { text: detail.target.text, range: detail.target.range }, detail.x, detail.y);
  }

  onMount(() => {
    window.addEventListener('contextmenu', onContextMenu);
    window.addEventListener(EDITABLE_CONTEXT_MENU_EVENT, onForwardedContextMenu);
    return () => {
      window.removeEventListener('contextmenu', onContextMenu);
      window.removeEventListener(EDITABLE_CONTEXT_MENU_EVENT, onForwardedContextMenu);
    };
  });
</script>

<MessageContextMenu bind:open {x} {y} label={t('common.editMenu')} {items} />
