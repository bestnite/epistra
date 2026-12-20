<script lang="ts">
  import type { Snippet } from 'svelte';
  import { router } from '$lib/router.svelte';
  import { cn } from '$lib/utils';

  let {
    href,
    className = '',
    replace = false,
    onclick,
    children,
    ...rest
  }: {
    href: string;
    className?: string;
    replace?: boolean;
    onclick?: (event: MouseEvent) => void;
    children?: Snippet;
    [key: string]: unknown;
  } = $props();

  function handle(e: MouseEvent) {
    onclick?.(e);
    if (e.defaultPrevented) return;
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) return;
    if (!href.startsWith('/')) return;
    e.preventDefault();
    router.navigate(href, { replace });
  }
</script>

<a {href} class={cn('cursor-pointer', className)} onclick={handle} {...rest}>
  {@render children?.()}
</a>
