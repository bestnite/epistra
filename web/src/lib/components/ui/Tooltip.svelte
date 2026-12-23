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

  let open = $state(false);
  let touchTap = false;

  function onPointerDown(e: PointerEvent) {
    touchTap = e.pointerType === 'touch';
  }

  function onKeyDown() {
    touchTap = false;
  }

  function onClick(e: MouseEvent) {
    // Keyboard activation is left to focus handling.
    if (e.detail === 0) return;
    if (touchTap) {
      touchTap = false;
      // Stop bits-ui's own click handler from closing what the tap just toggled.
      e.preventDefault();
      open = !open;
      return;
    }
    if (open) open = false;
  }

  function onContextMenu(e: MouseEvent) {
    if (touchTap) e.preventDefault();
  }
</script>

<Tooltip.Root bind:open disableCloseOnTriggerClick>
  <Tooltip.Trigger
    type="button"
    class={triggerClass}
    aria-label={ariaLabel || text}
    onpointerdown={onPointerDown}
    onkeydown={onKeyDown}
    onclick={onClick}
    oncontextmenu={onContextMenu}
  >
    {@render children?.()}
  </Tooltip.Trigger>
  <Tooltip.Portal>
    <Tooltip.Content side="bottom" sideOffset={5} class="tooltip-content">
      {text}
    </Tooltip.Content>
  </Tooltip.Portal>
</Tooltip.Root>
