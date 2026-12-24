<script module lang="ts">
  import type { Component } from 'svelte';

  export interface ContextMenuItem {
    id: string;
    label: string;
    icon?: Component;
    iconClass?: string;
    onSelect: () => void;
    disabled?: boolean;
    destructive?: boolean;
    separatorBefore?: boolean;
    hint?: string;
  }
</script>

<script lang="ts">
  import { tick } from 'svelte';
  import { cn } from '$lib/utils';

  let {
    open = $bindable(false),
    x = 0,
    y = 0,
    label,
    items = [],
    trigger = null,
    onclose
  }: {
    open?: boolean;
    x?: number;
    y?: number;
    label: string;
    items?: ContextMenuItem[];
    trigger?: HTMLElement | null;
    onclose?: () => void;
  } = $props();

  let menuEl = $state<HTMLDivElement | null>(null);
  let posX = $state(0);
  let posY = $state(0);
  let positioned = $state(false);
  let activeIndex = $state(-1);
  let returnFocusEl: HTMLElement | null = null;

  function enabledItems(): HTMLButtonElement[] {
    if (!menuEl) return [];
    return Array.from(menuEl.querySelectorAll<HTMLButtonElement>('[role="menuitem"]:not(:disabled)'));
  }

  function focusItem(index: number) {
    const list = enabledItems();
    if (!list.length) {
      activeIndex = -1;
      menuEl?.focus({ preventScroll: true });
      return;
    }
    const next = ((index % list.length) + list.length) % list.length;
    activeIndex = next;
    list[next]?.focus({ preventScroll: true });
  }

  function close(restoreFocus = false) {
    if (!open) return;
    open = false;
    if (restoreFocus && returnFocusEl && returnFocusEl.isConnected) {
      returnFocusEl.focus({ preventScroll: true });
    }
    onclose?.();
  }

  function choose(item: ContextMenuItem) {
    if (item.disabled) return;
    close(true);
    item.onSelect();
  }

  function onMenuKeydown(event: KeyboardEvent) {
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      close(true);
    } else if (event.key === 'ArrowDown') {
      event.preventDefault();
      focusItem(activeIndex + 1);
    } else if (event.key === 'ArrowUp') {
      event.preventDefault();
      focusItem(activeIndex < 0 ? -1 : activeIndex - 1);
    } else if (event.key === 'Home') {
      event.preventDefault();
      focusItem(0);
    } else if (event.key === 'End') {
      event.preventDefault();
      focusItem(enabledItems().length - 1);
    } else if (event.key === 'Tab') {
      event.preventDefault();
      close(true);
    }
  }

  $effect(() => {
    if (!open) {
      positioned = false;
      activeIndex = -1;
      return;
    }
    returnFocusEl = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    posX = x;
    posY = y;
    positioned = false;

    const triggerEl = trigger;
    const contains = (target: EventTarget | null) => target instanceof Node && Boolean(menuEl?.contains(target));
    const onPointerDown = (event: PointerEvent) => {
      if (contains(event.target)) return;
      if (triggerEl && event.target instanceof Node && triggerEl.contains(event.target)) return;
      close(false);
    };
    const onScroll = (event: Event) => {
      if (contains(event.target)) return;
      close(false);
    };
    const onResize = () => close(false);
    const onWindowKeydown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault();
        event.stopPropagation();
        close(true);
      }
    };

    window.addEventListener('pointerdown', onPointerDown, true);
    window.addEventListener('scroll', onScroll, true);
    window.addEventListener('resize', onResize);
    window.addEventListener('keydown', onWindowKeydown);

    let cancelled = false;
    void (async () => {
      await tick();
      if (cancelled || !open || !menuEl) return;
      const rect = menuEl.getBoundingClientRect();
      const margin = 8;
      const maxX = Math.max(margin, window.innerWidth - rect.width - margin);
      const maxY = Math.max(margin, window.innerHeight - rect.height - margin);
      posX = Math.max(margin, Math.min(x, maxX));
      posY = Math.max(margin, Math.min(y, maxY));
      positioned = true;
      await tick();
      if (cancelled || !open) return;
      focusItem(0);
    })();

    return () => {
      cancelled = true;
      window.removeEventListener('pointerdown', onPointerDown, true);
      window.removeEventListener('scroll', onScroll, true);
      window.removeEventListener('resize', onResize);
      window.removeEventListener('keydown', onWindowKeydown);
    };
  });
</script>

{#if open}
  <div
    bind:this={menuEl}
    role="menu"
    aria-label={label}
    aria-orientation="vertical"
    tabindex="-1"
    class="menu-content fixed max-h-[min(70dvh,28rem)] overflow-y-auto"
    class:menu-enter={positioned}
    style:left={`${posX}px`}
    style:top={`${posY}px`}
    style:visibility={positioned ? undefined : 'hidden'}
    onkeydown={onMenuKeydown}
    oncontextmenu={(event) => event.preventDefault()}
  >
    {#each items as item (item.id)}
      {#if item.separatorBefore}
        <div class="menu-separator" role="separator"></div>
      {/if}
      <button
        type="button"
        role="menuitem"
        tabindex="-1"
        class={cn('menu-item hover:bg-[var(--muted)] focus:bg-[var(--muted)]', item.destructive && 'text-destructive')}
        disabled={item.disabled}
        onclick={() => choose(item)}
      >
        {#if item.icon}
          <item.icon class={cn('mt-0.5 size-3.5 shrink-0', item.iconClass)} aria-hidden="true" />
        {/if}
        <span class="flex min-w-0 flex-1 flex-col gap-0.5">
          <span class="truncate">{item.label}</span>
          {#if item.hint}
            <span class="whitespace-normal text-xs leading-snug text-muted-foreground">{item.hint}</span>
          {/if}
        </span>
      </button>
    {/each}
  </div>
{/if}
