<script lang="ts">
  import { cn } from '$lib/utils';
  let { className = '' }: { className?: string } = $props();
</script>

<div class={cn('skeleton h-4 w-full', className)} aria-hidden="true"></div>
