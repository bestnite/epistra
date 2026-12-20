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
</script>

{#if tooltip}
  <Tooltip.Root>
    <Tooltip.Trigger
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
