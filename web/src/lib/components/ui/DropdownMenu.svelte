<script lang="ts">
  import type { Component, Snippet } from 'svelte';
  import { DropdownMenu } from 'bits-ui';
  import { MoreHorizontal } from '@lucide/svelte';
  import { cn } from '$lib/utils';

  export interface MenuItem {
    label: string;
    icon?: Component;
    onSelect?: () => void;
    disabled?: boolean;
    hint?: string;
    destructive?: boolean;
    separatorBefore?: boolean;
    checked?: boolean;
    id?: string;
  }

  let {
    items = [],
    triggerLabel,
    triggerTitle = '',
    triggerClass = 'icon-btn',
    trigger,
    align = 'end',
    contentClass = ''
  }: {
    items: MenuItem[];
    triggerLabel: string;
    triggerTitle?: string;
    triggerClass?: string;
    trigger?: Snippet;
    align?: 'start' | 'center' | 'end';
    contentClass?: string;
  } = $props();
</script>

<DropdownMenu.Root>
  <DropdownMenu.Trigger class={triggerClass} aria-label={triggerLabel} title={triggerTitle || triggerLabel}>
    {#if trigger}
      {@render trigger()}
    {:else}
      <MoreHorizontal class="size-4" aria-hidden="true" />
    {/if}
  </DropdownMenu.Trigger>
  <DropdownMenu.Portal>
    <DropdownMenu.Content class={cn('menu-content', contentClass)} {align} sideOffset={5}>
      {#each items as item, index (item.id ?? `${index}-${item.label}`)}
        {#if item.separatorBefore}
          <DropdownMenu.Separator class="menu-separator" />
        {/if}
        {#if item.label}
          <DropdownMenu.Item
            class={cn('menu-item', item.destructive && 'text-destructive')}
            disabled={item.disabled}
            onSelect={() => {
              if (!item.disabled) item.onSelect?.();
            }}
          >
            {#if item.icon}
              <item.icon class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
            {/if}
            <span class="flex min-w-0 flex-1 flex-col gap-0.5">
              <span class="flex items-center justify-between gap-3">
                <span class="truncate">{item.label}</span>
                {#if item.checked}
                  <span class="text-[10px] text-muted-foreground">✓</span>
                {/if}
              </span>
              {#if item.hint}
                <span class="whitespace-normal text-[11px] leading-snug text-muted-foreground">{item.hint}</span>
              {/if}
            </span>
          </DropdownMenu.Item>
        {/if}
      {/each}
    </DropdownMenu.Content>
  </DropdownMenu.Portal>
</DropdownMenu.Root>
