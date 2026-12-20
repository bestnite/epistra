<script lang="ts">
  import type { Snippet } from 'svelte';
  import { Tabs } from 'bits-ui';
  import { cn } from '$lib/utils';

  export interface TabItem {
    value: string;
    label: string;
    badge?: string | number;
    disabled?: boolean;
  }

  let {
    value = $bindable(''),
    items = [],
    ariaLabel = '',
    className = '',
    listClassName = '',
    children
  }: {
    value?: string;
    items?: TabItem[];
    ariaLabel?: string;
    className?: string;
    listClassName?: string;
    children?: Snippet;
  } = $props();
</script>

<Tabs.Root bind:value class={cn('flex flex-col gap-3', className)}>
  <Tabs.List
    aria-label={ariaLabel || undefined}
    class={cn('inline-flex w-fit max-w-full items-center gap-0.5 overflow-x-auto rounded-lg bg-muted p-0.5', listClassName)}
  >
    {#each items as item (item.value)}
      <Tabs.Trigger
        value={item.value}
        disabled={item.disabled}
        class="inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:text-foreground data-[state=active]:bg-background data-[state=active]:text-foreground data-[state=active]:shadow-xs disabled:opacity-45"
      >
        {item.label}
        {#if item.badge !== undefined}
          <span class="rounded-full bg-background/80 px-1.5 text-[10px] tabular-nums text-muted-foreground">{item.badge}</span>
        {/if}
      </Tabs.Trigger>
    {/each}
  </Tabs.List>
  {@render children?.()}
</Tabs.Root>
