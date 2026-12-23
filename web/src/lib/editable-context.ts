/**
 * Context-menu helpers for editable elements.
 *
 * Native browser context menus cannot be styled, so the app renders its own
 * menu for inputs, textareas, contenteditable regions and text selections.
 * Rich editors can register a controller so paste/cut/select-all operate on
 * their internal state instead of mutating the DOM behind their back.
 */

const NON_TEXT_INPUT_TYPES = new Set([
  'button',
  'checkbox',
  'color',
  'file',
  'hidden',
  'image',
  'radio',
  'range',
  'reset',
  'submit'
]);

export interface EditableController {
  readOnly: () => boolean;
  selectionText: () => string;
  focus: () => void;
  insertText: (text: string) => void;
  deleteSelection: () => void;
  selectAll: () => void;
}

const controllers = new WeakMap<HTMLElement, EditableController>();

export function registerEditableController(
  el: HTMLElement,
  controller: EditableController
): () => void {
  controllers.set(el, controller);
  return () => {
    if (controllers.get(el) === controller) controllers.delete(el);
  };
}

export const EDITABLE_CONTEXT_MENU_EVENT = 'mail-editable-context-menu';

export interface EditableContextMenuDetail {
  target: EditableTarget;
  x: number;
  y: number;
}

export function openEditableContextMenu(target: EditableTarget, x: number, y: number): void {
  window.dispatchEvent(new CustomEvent<EditableContextMenuDetail>(EDITABLE_CONTEXT_MENU_EVENT, {
    detail: { target, x, y }
  }));
}

export interface EditableTarget {
  el: HTMLElement;
  readOnly: boolean;
  text: string;
  range: Range | null;
  focus: () => void;
  insertText: (text: string) => void;
  deleteSelection: () => void;
  selectAll: () => void;
  cut: () => boolean;
}

function fieldTarget(el: HTMLInputElement | HTMLTextAreaElement): EditableTarget {
  const start = el.selectionStart ?? el.value.length;
  const end = el.selectionEnd ?? start;
  const text = el.value.slice(start, end);
  const readOnly = el.readOnly || el.disabled;

  const restore = () => {
    el.focus({ preventScroll: true });
    try {
      el.setSelectionRange(start, end);
    } catch {
      // Some input types (email, number) reject selection ranges.
    }
  };

  const replace = (value: string) => {
    restore();
    let handled = false;
    try {
      handled = document.execCommand('insertText', false, value);
    } catch {
      handled = false;
    }
    if (handled) return;
    el.setRangeText(value, start, end, 'end');
    el.dispatchEvent(
      new InputEvent('input', {
        bubbles: true,
        inputType: value ? 'insertFromPaste' : 'deleteContentBackward',
        data: value || null
      })
    );
  };

  return {
    el,
    readOnly,
    text,
    range: null,
    focus: restore,
    insertText: replace,
    deleteSelection: () => replace(''),
    selectAll: () => {
      el.focus({ preventScroll: true });
      try {
        el.select();
      } catch {
        // Ignore inputs that do not support selection.
      }
    },
    cut: () => {
      if (readOnly || !text) return false;
      restore();
      try {
        return document.execCommand('cut');
      } catch {
        return false;
      }
    }
  };
}

function currentRangeInside(el: HTMLElement): Range | null {
  const sel = window.getSelection();
  if (!sel || sel.rangeCount === 0) return null;
  const range = sel.getRangeAt(0);
  if (!el.contains(range.commonAncestorContainer)) return null;
  return range.cloneRange();
}

function restoreDomRange(el: HTMLElement, range: Range | null): void {
  el.focus({ preventScroll: true });
  if (!range) return;
  const sel = window.getSelection();
  if (!sel) return;
  sel.removeAllRanges();
  sel.addRange(range);
}

function contentEditableTarget(el: HTMLElement): EditableTarget {
  const range = currentRangeInside(el);
  const text = range?.toString() ?? '';

  const deleteRange = () => {
    restoreDomRange(el, range);
    let handled = false;
    try {
      handled = document.execCommand('delete');
    } catch {
      handled = false;
    }
    if (handled) return;
    if (range) {
      range.deleteContents();
      el.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'deleteContentBackward', data: null }));
    }
  };

  return {
    el,
    readOnly: false,
    text,
    range,
    focus: () => restoreDomRange(el, range),
    insertText: (value) => {
      if (!value) {
        deleteRange();
        return;
      }
      restoreDomRange(el, range);
      let handled = false;
      try {
        handled = document.execCommand('insertText', false, value);
      } catch {
        handled = false;
      }
      if (handled) return;
      const targetRange = range ?? document.createRange();
      if (!range) {
        targetRange.selectNodeContents(el);
        targetRange.collapse(false);
      }
      targetRange.deleteContents();
      targetRange.insertNode(document.createTextNode(value));
      targetRange.collapse(false);
      const sel = window.getSelection();
      sel?.removeAllRanges();
      sel?.addRange(targetRange);
      el.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertFromPaste', data: value }));
    },
    deleteSelection: deleteRange,
    selectAll: () => {
      el.focus({ preventScroll: true });
      const range = document.createRange();
      range.selectNodeContents(el);
      const sel = window.getSelection();
      sel?.removeAllRanges();
      sel?.addRange(range);
    },
    cut: () => false
  };
}

function controllerTarget(el: HTMLElement, controller: EditableController): EditableTarget {
  return {
    el,
    readOnly: controller.readOnly(),
    text: controller.selectionText(),
    range: null,
    focus: controller.focus,
    insertText: (text) => {
      if (text) controller.insertText(text);
      else controller.deleteSelection();
    },
    deleteSelection: controller.deleteSelection,
    selectAll: controller.selectAll,
    cut: () => false
  };
}

export function editableRootOf(target: EventTarget | null): HTMLElement | null {
  if (!(target instanceof Element)) return null;
  let node: Element | null = target;
  while (node) {
    if (node instanceof HTMLElement && node.hasAttribute('contenteditable')) {
      const value = (node.getAttribute('contenteditable') || '').toLowerCase();
      if (value === 'false') return null;
      if (node.isContentEditable) return node;
    }
    node = node.parentElement;
  }
  return null;
}

export function resolveEditable(target: EventTarget | null): EditableTarget | null {
  if (!(target instanceof Element)) return null;

  const field = target.closest('input, textarea');
  if (field instanceof HTMLInputElement) {
    if (NON_TEXT_INPUT_TYPES.has(field.type)) return null;
    return fieldTarget(field);
  }
  if (field instanceof HTMLTextAreaElement) return fieldTarget(field);

  const root = editableRootOf(target);
  if (!root) return null;
  const controller = controllers.get(root);
  return controller ? controllerTarget(root, controller) : contentEditableTarget(root);
}

export function domSelectionSnapshot(): { text: string; range: Range | null } {
  const sel = window.getSelection();
  if (!sel || sel.isCollapsed || sel.rangeCount === 0) return { text: '', range: null };
  return { text: sel.toString(), range: sel.getRangeAt(0).cloneRange() };
}

export function restoreDomSelection(range: Range): void {
  const sel = window.getSelection();
  if (!sel) return;
  sel.removeAllRanges();
  sel.addRange(range);
}
