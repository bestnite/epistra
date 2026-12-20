<script lang="ts">
  import { Switch } from 'bits-ui';
  import { cn } from '$lib/utils';

  let {
    checked = $bindable(false),
    disabled = false,
    label = '',
    id,
    ariaLabel,
    onCheckedChange,
    className = ''
  }: {
    checked?: boolean;
    disabled?: boolean;
    label?: string;
    id?: string;
    ariaLabel?: string;
    onCheckedChange?: (checked: boolean) => void;
    className?: string;
  } = $props();
</script>

<Switch.Root
  bind:checked
  {disabled}
  {id}
  aria-label={ariaLabel || label || undefined}
  onCheckedChange={(v) => onCheckedChange?.(v)}
  class={cn(
    'relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border border-transparent bg-[color-mix(in_oklab,var(--foreground)_12%,var(--background))] transition-colors data-[state=checked]:bg-primary disabled:cursor-not-allowed disabled:opacity-50',
    className
  )}
>
  {#snippet children({ checked })}
    <Switch.Thumb
      class={cn(
        'block size-4 rounded-full bg-background transition-transform data-[state=checked]:translate-x-4 data-[state=unchecked]:translate-x-0.5',
        checked && 'translate-x-4 bg-primary-foreground'
      )}
    />
  {/snippet}
</Switch.Root>
