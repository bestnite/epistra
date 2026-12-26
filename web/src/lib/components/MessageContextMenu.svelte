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

  const enabledIds = $derived(items.filter((item) => !item.disabled).map((item) => item.id));
  const activeId = $derived(enabledIds[activeIndex] ?? '');

  function enabledItems(): HTMLButtonElement[] {
    if (!menuEl) return [];
    return Array.from(menuEl.querySelectorAll<HTMLButtonElement>('[role="menuitem"]:not(:disabled)'));
  }

  function setActive(index: number) {
    const list = enabledItems();
    if (!list.length) {
      activeIndex = -1;
      return;
    }
    const next = ((index % list.length) + list.length) % list.length;
    activeIndex = next;
    list[next]?.scrollIntoView({ block: 'nearest' });
    list[next]?.focus({ preventScroll: true });
  }

  function moveActive(delta: 1 | -1) {
    const count = enabledIds.length;
    if (!count) return;
    if (activeIndex < 0) {
      setActive(delta > 0 ? 0 : count - 1);
      return;
    }
    setActive(activeIndex + delta);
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

  function chooseActive() {
    const item = items.find((entry) => entry.id === activeId);
    if (item) choose(item);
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
      if (event.isComposing) return;
      if (event.key === 'Escape') {
        event.preventDefault();
        event.stopPropagation();
        close(true);
      } else if (event.key === 'ArrowDown') {
        event.preventDefault();
        event.stopPropagation();
        moveActive(1);
      } else if (event.key === 'ArrowUp') {
        event.preventDefault();
        event.stopPropagation();
        moveActive(-1);
      } else if (event.key === 'Home') {
        event.preventDefault();
        event.stopPropagation();
        setActive(0);
      } else if (event.key === 'End') {
        event.preventDefault();
        event.stopPropagation();
        setActive(enabledIds.length - 1);
      } else if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        event.stopPropagation();
        chooseActive();
      } else if (event.key === 'Tab') {
        event.preventDefault();
        event.stopPropagation();
        close(true);
      }
    };

    window.addEventListener('pointerdown', onPointerDown, true);
    window.addEventListener('scroll', onScroll, true);
    window.addEventListener('resize', onResize);
    window.addEventListener('keydown', onWindowKeydown, true);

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
      setActive(0);
    })();

    return () => {
      cancelled = true;
      window.removeEventListener('pointerdown', onPointerDown, true);
      window.removeEventListener('scroll', onScroll, true);
      window.removeEventListener('resize', onResize);
      window.removeEventListener('keydown', onWindowKeydown, true);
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
    data-mail-context-menu="true"
    class="menu-content fixed max-h-[min(70dvh,28rem)] overflow-y-auto"
    class:menu-enter={positioned}
    style:left={`${posX}px`}
    style:top={`${posY}px`}
    style:visibility={positioned ? undefined : 'hidden'}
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
        data-menu-item-id={item.id}
        class={cn(
          'menu-item hover:bg-[var(--muted)] focus:bg-[var(--muted)]',
          activeId === item.id && 'bg-[var(--muted)]',
          item.destructive && 'text-destructive'
        )}
        disabled={item.disabled}
        onmouseenter={() => {
          const index = enabledIds.indexOf(item.id);
          if (index >= 0) activeIndex = index;
        }}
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
