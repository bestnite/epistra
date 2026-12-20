<script lang="ts">
  import type { Snippet } from 'svelte';
  import { cn } from '$lib/utils';

  let {
    variant = 'muted',
    className = '',
    title,
    children
  }: {
    variant?: 'muted' | 'outline' | 'primary' | 'secondary' | 'warning' | 'success' | 'destructive';
    className?: string;
    title?: string;
    children?: Snippet;
  } = $props();

  const variants: Record<string, string> = {
    muted: '',
    secondary: '',
    outline: 'badge-outline',
    primary: 'badge-primary',
    warning: 'badge-warning',
    success: 'badge-success',
    destructive: 'badge-destructive'
  };
</script>

<span class={cn('badge', variants[variant], className)} {title}>{@render children?.()}</span>
