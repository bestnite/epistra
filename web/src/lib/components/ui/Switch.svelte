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
    'relative inline-flex h-[1.15rem] w-8 shrink-0 items-center rounded-full border border-transparent bg-input transition-colors data-[state=checked]:bg-primary disabled:cursor-not-allowed disabled:opacity-50',
    className
  )}
>
  {#snippet children({ checked })}
    <Switch.Thumb
      class={cn(
        'block size-3.5 rounded-full bg-background shadow-sm transition-transform data-[state=checked]:translate-x-[0.9rem] data-[state=unchecked]:translate-x-[0.1rem]',
        checked && 'translate-x-[0.9rem] bg-primary-foreground'
      )}
    />
  {/snippet}
</Switch.Root>
