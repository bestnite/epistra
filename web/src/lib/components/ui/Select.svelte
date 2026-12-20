<script lang="ts">
  import { Select } from 'bits-ui';
  import { ChevronDown, Check } from '@lucide/svelte';
  import { cn } from '$lib/utils';

  export interface SelectOption {
    value: string;
    label: string;
    disabled?: boolean;
  }

  let {
    value = $bindable(''),
    options = [],
    placeholder = '',
    disabled = false,
    className = '',
    id,
    ariaLabel,
    name,
    onValueChange
  }: {
    value?: string;
    options?: SelectOption[];
    placeholder?: string;
    disabled?: boolean;
    className?: string;
    id?: string;
    ariaLabel?: string;
    name?: string;
    onValueChange?: (value: string) => void;
  } = $props();

  const selected = $derived(options.find((o) => o.value === value));
</script>

<Select.Root
  type="single"
  bind:value
  {name}
  {disabled}
  items={options}
  onValueChange={(v) => {
    onValueChange?.(v);
  }}
>
  <Select.Trigger id={id} class={cn('select-trigger', className)} aria-label={ariaLabel} {disabled}>
    <span class={cn('truncate', !selected && 'text-muted-foreground')}>
      {selected?.label || placeholder || value}
    </span>
    <ChevronDown class="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
  </Select.Trigger>
  <Select.Portal>
    <Select.Content class="select-content" sideOffset={4}>
      <Select.Viewport>
        {#each options as option (option.value)}
          <Select.Item value={option.value} label={option.label} disabled={option.disabled} class="select-item">
            <span class="flex size-3.5 items-center justify-center">
              {#if option.value === value}
                <Check class="size-3.5" aria-hidden="true" />
              {/if}
            </span>
            <span class="truncate">{option.label}</span>
          </Select.Item>
        {/each}
      </Select.Viewport>
    </Select.Content>
  </Select.Portal>
</Select.Root>
