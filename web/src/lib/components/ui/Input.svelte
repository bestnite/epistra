<script lang="ts">
  import type { Snippet } from 'svelte';
  import { cn } from '$lib/utils';

  let {
    value = $bindable<any>(''),
    type = 'text',
    className = '',
    invalid = false,
    oninput,
    onkeydown,
    ...rest
  }: {
    value?: any;
    type?: string;
    className?: string;
    invalid?: boolean;
    oninput?: (event: Event & { currentTarget: HTMLInputElement }) => void;
    onkeydown?: (event: KeyboardEvent) => void;
    [key: string]: unknown;
  } = $props();
</script>

<input
  class={cn('input', className)}
  {type}
  bind:value
  aria-invalid={invalid || undefined}
  {oninput}
  {onkeydown}
  {...rest}
/>
