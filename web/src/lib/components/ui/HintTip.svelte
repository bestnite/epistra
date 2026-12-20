<script lang="ts">
  import { Info } from '@lucide/svelte';
  import Tooltip from '$lib/components/ui/Tooltip.svelte';
  import { cn } from '$lib/utils';

  let {
    text,
    ariaLabel,
    className = ''
  }: {
    text: string;
    ariaLabel?: string;
    className?: string;
  } = $props();
</script>

{#if text}
  <Tooltip
    {text}
    ariaLabel={ariaLabel || text}
    triggerClass={cn(
      'inline-flex size-5 shrink-0 items-center justify-center rounded-full text-muted-foreground transition-colors hover:bg-muted hover:text-foreground',
      className
    )}
  >
    <Info class="size-3.5" aria-hidden="true" />
  </Tooltip>
{/if}
