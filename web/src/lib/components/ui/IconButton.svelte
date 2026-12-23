<script lang="ts">
  import type { Snippet } from 'svelte';
  import { cn } from '$lib/utils';
  import { Tooltip } from 'bits-ui';

  let {
    label,
    disabled = false,
    active = false,
    variant = 'ghost',
    size = 'md',
    className = '',
    onclick,
    children,
    tooltip = true,
    ...rest
  }: {
    label: string;
    disabled?: boolean;
    active?: boolean;
    variant?: 'ghost' | 'outline';
    size?: 'sm' | 'md';
    className?: string;
    onclick?: (event: MouseEvent) => void;
    children?: Snippet;
    tooltip?: boolean;
    [key: string]: unknown;
  } = $props();

  const classes = $derived(
    cn('icon-btn', size === 'sm' && 'icon-btn-sm', className)
  );

  const LONG_PRESS_MS = 450;
  const MOVE_CANCEL_PX = 10;

  let open = $state(false);
  let lastPointerType = '';
  let longPressTimer: ReturnType<typeof setTimeout> | undefined;
  let activePointerId: number | null = null;
  let pressOrigin: { x: number; y: number } | null = null;
  let longPressed = false;
  let suppressClick = false;

  function clearTimer() {
    if (longPressTimer !== undefined) {
      clearTimeout(longPressTimer);
      longPressTimer = undefined;
    }
  }

  function resetPress() {
    clearTimer();
    activePointerId = null;
    pressOrigin = null;
  }

  function onPointerDown(e: PointerEvent) {
    lastPointerType = e.pointerType;
    if (e.pointerType !== 'touch' || disabled || activePointerId !== null) return;
    activePointerId = e.pointerId;
    pressOrigin = { x: e.clientX, y: e.clientY };
    longPressed = false;
    suppressClick = false;
    longPressTimer = setTimeout(() => {
      longPressTimer = undefined;
      if (activePointerId === null) return;
      longPressed = true;
      suppressClick = true;
      open = true;
    }, LONG_PRESS_MS);
  }

  function onPointerMove(e: PointerEvent) {
    if (activePointerId !== e.pointerId || !pressOrigin || longPressed) return;
    if (Math.hypot(e.clientX - pressOrigin.x, e.clientY - pressOrigin.y) > MOVE_CANCEL_PX) {
      resetPress();
      suppressClick = false;
    }
  }

  function onPointerUp(e: PointerEvent) {
    if (activePointerId !== e.pointerId) return;
    const shown = longPressed;
    resetPress();
    if (!shown) return;
    longPressed = false;
    open = false;
  }

  function onPointerCancel(e: PointerEvent) {
    if (activePointerId !== e.pointerId) return;
    resetPress();
    longPressed = false;
    suppressClick = false;
    open = false;
  }

  function onPointerLeave() {
    if (activePointerId === null || longPressed) return;
    resetPress();
    suppressClick = false;
  }

  function onKeyDown() {
    // A keyboard activation is not followed by a pointerdown to clear the flag.
    lastPointerType = '';
    suppressClick = false;
  }

  function onContextMenu(e: MouseEvent) {
    if (lastPointerType === 'touch') e.preventDefault();
  }

  function handleClick(e: MouseEvent) {
    if (suppressClick) {
      suppressClick = false;
      e.preventDefault();
      e.stopPropagation();
      return;
    }
    onclick?.(e);
  }
</script>

{#if tooltip}
  <Tooltip.Root bind:open>
    <Tooltip.Trigger
      type="button"
      class={classes}
      data-active={active ? 'true' : undefined}
      data-variant={variant}
      aria-label={label}
      aria-pressed={active || undefined}
      {disabled}
      {...rest}
      onclick={handleClick}
      onpointerdown={onPointerDown}
      onpointermove={onPointerMove}
      onpointerup={onPointerUp}
      onpointercancel={onPointerCancel}
      onpointerleave={onPointerLeave}
      onkeydown={onKeyDown}
      oncontextmenu={onContextMenu}
    >
      {@render children?.()}
    </Tooltip.Trigger>
    <Tooltip.Portal>
      <Tooltip.Content side="bottom" sideOffset={5} class="tooltip-content">
        {label}
      </Tooltip.Content>
    </Tooltip.Portal>
  </Tooltip.Root>
{:else}
  <button
    type="button"
    class={classes}
    data-active={active ? 'true' : undefined}
    data-variant={variant}
    aria-label={label}
    aria-pressed={active || undefined}
    {disabled}
    {onclick}
    {...rest}
  >
    {@render children?.()}
  </button>
{/if}
