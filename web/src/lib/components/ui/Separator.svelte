<script lang="ts">
  import { cn } from '$lib/utils';
  let { className = '', vertical = false }: { className?: string; vertical?: boolean } = $props();
</script>

<div role="separator" aria-orientation={vertical ? 'vertical' : 'horizontal'} class={cn(vertical ? 'w-px self-stretch bg-border' : 'h-px w-full bg-border', className)}></div>
