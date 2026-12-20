<script lang="ts">
  import { onDestroy } from 'svelte';
  import { t } from '$lib/i18n/index.svelte';
  import { clampWidth } from '$lib/layout-widths';
  import { cn } from '$lib/utils';

  let {
    value,
    min,
    max,
    step = 16,
    label,
    direction = 1,
    onsize,
    onreset,
    class: className = ''
  }: {
    value: number;
    min: number;
    max: number;
    step?: number;
    label: string;
    /** 1: dragging right increases value (left sidebar list width); -1: dragging right decreases value (right reader width). */
    direction?: 1 | -1;
    onsize: (next: number) => void;
    onreset?: () => void;
    class?: string;
  } = $props();

  let dragging = $state(false);
  let activePointerId: number | null = null;
  let dragTarget: HTMLElement | null = null;
  let startX = 0;
  let startValue = 0;
  let previousCursor = '';
  let previousUserSelect = '';

  function restoreBodyStyles() {
    if (typeof document === 'undefined' || !document.body) return;
    document.body.style.cursor = previousCursor;
    document.body.style.userSelect = previousUserSelect;
  }

  function endDrag(pointerId?: number) {
    if (activePointerId === null) return;
    if (pointerId !== undefined && pointerId !== activePointerId) return;

    const id = activePointerId;
    const target = dragTarget;
    activePointerId = null;
    dragTarget = null;
    dragging = false;

    if (target && typeof target.releasePointerCapture === 'function') {
      try {
        target.releasePointerCapture(id);
      } catch {
        // The pointer may already have released its capture.
      }
    }
    restoreBodyStyles();
  }

  function onPointerDown(event: PointerEvent & { currentTarget: EventTarget & HTMLDivElement }) {
    if (event.button !== 0 || activePointerId !== null) return;

    const target = event.currentTarget;
    activePointerId = event.pointerId;
    dragTarget = target;
    startX = event.clientX;
    startValue = value;
    dragging = true;

    if (typeof target.setPointerCapture === 'function') {
      try {
        target.setPointerCapture(event.pointerId);
      } catch {
        // A failed capture still leaves dragging active while the pointer is over the handle.
      }
    }

    if (typeof document !== 'undefined' && document.body) {
      previousCursor = document.body.style.cursor;
      previousUserSelect = document.body.style.userSelect;
      document.body.style.cursor = 'col-resize';
      document.body.style.userSelect = 'none';
    }
  }

  function onPointerMove(event: PointerEvent) {
    if (activePointerId === null || event.pointerId !== activePointerId) return;
    const raw = startValue + (event.clientX - startX) * direction;
    onsize(clampWidth(Math.round(raw), min, max));
  }

  function onPointerUp(event: PointerEvent) {
    endDrag(event.pointerId);
  }

  function onPointerCancel(event: PointerEvent) {
    endDrag(event.pointerId);
  }

  function onLostPointerCapture(event: PointerEvent) {
    endDrag(event.pointerId);
  }

  function onKeyDown(event: KeyboardEvent) {
    let next: number;
    if (event.key === 'ArrowRight') {
      next = clampWidth(value + direction * step, min, max);
    } else if (event.key === 'ArrowLeft') {
      next = clampWidth(value - direction * step, min, max);
    } else if (event.key === 'Home') {
      next = clampWidth(min, min, max);
    } else if (event.key === 'End') {
      next = clampWidth(max, min, max);
    } else {
      return;
    }
    event.preventDefault();
    onsize(next);
  }

  onDestroy(() => {
    endDrag();
  });
</script>

<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
<!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
<div
  role="separator"
  aria-orientation="vertical"
  aria-valuemin={Math.round(min)}
  aria-valuemax={Math.round(max)}
  aria-valuenow={Math.round(value)}
  aria-label={label}
  title={`${label} · ${t('layout.resetWidthHint')}`}
  tabindex="0"
  class={cn('pane-splitter', className)}
  data-dragging={dragging}
  onpointerdown={onPointerDown}
  onpointermove={onPointerMove}
  onpointerup={onPointerUp}
  onpointercancel={onPointerCancel}
  onlostpointercapture={onLostPointerCapture}
  onkeydown={onKeyDown}
  ondblclick={() => onreset?.()}
></div>
