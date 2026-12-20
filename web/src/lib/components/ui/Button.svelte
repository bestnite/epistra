<script lang="ts">
  import type { Snippet } from 'svelte';
  import { cn } from '$lib/utils';
  import { LoaderCircle } from '@lucide/svelte';

  let {
    variant = 'secondary',
    size = 'md',
    type = 'button',
    disabled = false,
    loading = false,
    className = '',
    onclick,
    children,
    title,
    ariaLabel,
    ...rest
  }: {
    variant?: 'primary' | 'secondary' | 'ghost' | 'outline' | 'destructive';
    size?: 'sm' | 'md';
    type?: 'button' | 'submit' | 'reset';
    disabled?: boolean;
    loading?: boolean;
    className?: string;
    onclick?: (event: MouseEvent) => void;
    children?: Snippet;
    title?: string;
    ariaLabel?: string;
    [key: string]: unknown;
  } = $props();

  const variantClass: Record<string, string> = {
    primary: 'btn-primary',
    secondary: 'btn-secondary',
    ghost: 'btn-ghost',
    outline: 'btn-outline',
    destructive: 'btn-destructive'
  };
</script>

<button
  {type}
  class={cn('btn', variantClass[variant], size === 'sm' && 'btn-sm', className)}
  disabled={disabled || loading}
  aria-label={ariaLabel}
  aria-busy={loading || undefined}
  {title}
  {onclick}
  {...rest}
>
  {#if loading}
    <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
  {/if}
  {@render children?.()}
</button>
