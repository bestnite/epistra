<script lang="ts">
  import type { Snippet } from 'svelte';
  import { cn } from '$lib/utils';

  let {
    className = '',
    viewportClass = '',
    children,
    onscroll,
    viewport = $bindable<HTMLDivElement | null>(null)
  }: {
    className?: string;
    viewportClass?: string;
    children?: Snippet;
    onscroll?: (event: Event & { currentTarget: HTMLDivElement }) => void;
    viewport?: HTMLDivElement | null;
  } = $props();
</script>

<div class={cn('scroll-area relative overflow-hidden', className)}>
  <div bind:this={viewport} class={cn('scroll-area h-full w-full', viewportClass)} {onscroll}>
    {@render children?.()}
  </div>
</div>
