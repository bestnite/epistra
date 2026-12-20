<script lang="ts">
  import { Checkbox } from 'bits-ui';
  import { Check, Minus } from '@lucide/svelte';
  import { cn } from '$lib/utils';

  let {
    checked = $bindable(false),
    indeterminate = false,
    disabled = false,
    label = '',
    id,
    ariaLabel,
    onCheckedChange,
    className = ''
  }: {
    checked?: boolean;
    indeterminate?: boolean;
    disabled?: boolean;
    label?: string;
    id?: string;
    ariaLabel?: string;
    onCheckedChange?: (checked: boolean) => void;
    className?: string;
  } = $props();
</script>

<Checkbox.Root
  bind:checked
  {indeterminate}
  {disabled}
  {id}
  aria-label={ariaLabel || (label ? undefined : undefined)}
  onCheckedChange={(v) => onCheckedChange?.(v)}
  class={cn(
    'peer size-4 shrink-0 rounded-[var(--radius-sm)] border border-input bg-background transition-colors data-[state=checked]:border-primary data-[state=checked]:bg-primary data-[state=checked]:text-primary-foreground data-[state=indeterminate]:border-primary data-[state=indeterminate]:bg-primary data-[state=indeterminate]:text-primary-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring disabled:cursor-not-allowed disabled:opacity-50 flex items-center justify-center',
    className
  )}
>
  {#snippet children({ checked, indeterminate: ind })}
    {#if ind}
      <Minus class="size-3" strokeWidth={3} aria-hidden="true" />
    {:else if checked}
      <Check class="size-3" strokeWidth={3} aria-hidden="true" />
    {/if}
  {/snippet}
</Checkbox.Root>
