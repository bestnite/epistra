<script lang="ts">
  import type { Snippet } from 'svelte';
  import { Tooltip } from 'bits-ui';

  let {
    text,
    children,
    triggerClass = 'inline-flex items-center justify-center',
    ariaLabel
  }: {
    text: string;
    children?: Snippet;
    triggerClass?: string;
    ariaLabel?: string;
  } = $props();
</script>

<Tooltip.Root>
  <Tooltip.Trigger type="button" class={triggerClass} aria-label={ariaLabel || text}>
    {@render children?.()}
  </Tooltip.Trigger>
  <Tooltip.Portal>
    <Tooltip.Content side="bottom" sideOffset={5} class="tooltip-content">
      {text}
    </Tooltip.Content>
  </Tooltip.Portal>
</Tooltip.Root>
