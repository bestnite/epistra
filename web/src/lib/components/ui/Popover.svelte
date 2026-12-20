<script lang="ts">
  import type { Snippet } from 'svelte';
  import { Popover } from 'bits-ui';
  import { cn } from '$lib/utils';

  let {
    open = $bindable(false),
    triggerLabel,
    triggerClass = 'icon-btn',
    trigger,
    children,
    align = 'start',
    side = 'bottom',
    contentClass = ''
  }: {
    open?: boolean;
    triggerLabel: string;
    triggerClass?: string;
    trigger?: Snippet;
    children?: Snippet;
    align?: 'start' | 'center' | 'end';
    side?: 'top' | 'bottom' | 'left' | 'right';
    contentClass?: string;
  } = $props();
</script>

<Popover.Root bind:open>
  <Popover.Trigger class={triggerClass} aria-label={triggerLabel} title={triggerLabel}>
    {@render trigger?.()}
  </Popover.Trigger>
  <Popover.Portal>
    <Popover.Content class={cn('popover-content', contentClass)} {align} {side} sideOffset={6}>
      {@render children?.()}
    </Popover.Content>
  </Popover.Portal>
</Popover.Root>
