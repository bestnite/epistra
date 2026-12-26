<script lang="ts">
  import type { Snippet } from 'svelte';
  import { Dialog } from 'bits-ui';
  import { X } from '@lucide/svelte';
  import { t } from '$lib/i18n/index.svelte';
  import { cn } from '$lib/utils';

  let {
    open = $bindable(false),
    title,
    description = '',
    size = 'md',
    className = '',
    children,
    footer,
    bodyClass = '',
    closeOnOutsideClick = true,
    onOpenChange
  }: {
    open?: boolean;
    title: string;
    description?: string;
    size?: 'sm' | 'md' | 'lg' | 'xl';
    className?: string;
    children?: Snippet;
    footer?: Snippet;
    bodyClass?: string;
    closeOnOutsideClick?: boolean;
    onOpenChange?: (open: boolean) => void;
  } = $props();

  const widths: Record<string, string> = {
    sm: '[--dialog-width:26rem]',
    md: '[--dialog-width:34rem]',
    lg: '[--dialog-width:46rem]',
    xl: '[--dialog-width:62rem]'
  };

  function keepContextMenuOpen(event: PointerEvent): void {
    const target = event.target;
    if (target instanceof Element && target.closest('[data-mail-context-menu]')) {
      event.preventDefault();
    }
  }
</script>

<Dialog.Root bind:open onOpenChange={(next) => onOpenChange?.(next)}>
  <Dialog.Portal>
    <Dialog.Overlay class="dialog-overlay" />
    <Dialog.Content
      class={cn('dialog-content', widths[size], className)}
      interactOutsideBehavior={closeOnOutsideClick ? 'close' : 'ignore'}
      onInteractOutside={keepContextMenuOpen}
    >
      <div class="dialog-header">
        <div class="min-w-0">
          <Dialog.Title class="text-base font-semibold leading-5 tracking-tight">{title}</Dialog.Title>
          <Dialog.Description class={description ? 'mt-1 text-xs leading-relaxed text-muted-foreground' : 'sr-only'}>
            {description || title}
          </Dialog.Description>
        </div>
        <Dialog.Close
          class="icon-btn -mr-1.5 -mt-1 shrink-0"
          aria-label={t('common.close')}
        >
          <X class="size-4" aria-hidden="true" />
        </Dialog.Close>
      </div>
      <div class={cn('dialog-body', bodyClass)}>
        {@render children?.()}
      </div>
      {#if footer}
        <div class="dialog-footer">
          {@render footer()}
        </div>
      {/if}
    </Dialog.Content>
  </Dialog.Portal>
</Dialog.Root>
