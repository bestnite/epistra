<script lang="ts">
  import type { Snippet } from 'svelte';
  import type { HTMLAttributes } from 'svelte/elements';
  import { CircleAlert, CheckCircle2, TriangleAlert, Info } from '@lucide/svelte';
  import { cn } from '$lib/utils';

  type BannerVariant = 'default' | 'warning' | 'success' | 'destructive';

  let {
    variant = 'default',
    role,
    className = '',
    icon,
    actions,
    children,
    ...rest
  }: {
    variant?: BannerVariant;
    role?: string;
    className?: string;
    icon?: Snippet;
    actions?: Snippet;
    children: Snippet;
  } & Omit<HTMLAttributes<HTMLDivElement>, 'class' | 'role' | 'children'> = $props();

  const resolvedRole = $derived(role ?? (variant === 'destructive' ? 'alert' : 'status'));
</script>

<div
  class={cn('banner items-center', variant !== 'default' && `banner-${variant}`, className)}
  role={resolvedRole}
  {...rest}
>
  <span class="inline-flex shrink-0 items-center justify-center" aria-hidden="true">
    {#if icon}
      {@render icon()}
    {:else if variant === 'destructive'}
      <CircleAlert class="size-4" />
    {:else if variant === 'success'}
      <CheckCircle2 class="size-4" />
    {:else if variant === 'warning'}
      <TriangleAlert class="size-4" />
    {:else}
      <Info class="size-4" />
    {/if}
  </span>
  <div class="min-w-0 flex-1">{@render children()}</div>
  {#if actions}
    <div class="flex shrink-0 items-center gap-1.5">{@render actions()}</div>
  {/if}
</div>
