<script lang="ts">
  import type { Snippet } from 'svelte';
  import { AlertDialog } from 'bits-ui';
  import { cn } from '$lib/utils';
  import { t } from '$lib/i18n/index.svelte';

  let {
    open = $bindable(false),
    title,
    description = '',
    confirmLabel,
    cancelLabel,
    destructive = false,
    pending = false,
    confirmDisabled = false,
    onConfirm,
    onCancel,
    children
  }: {
    open?: boolean;
    title: string;
    description?: string;
    confirmLabel?: string;
    cancelLabel?: string;
    destructive?: boolean;
    pending?: boolean;
    confirmDisabled?: boolean;
    onConfirm?: () => void;
    onCancel?: () => void;
    children?: Snippet;
  } = $props();

  function keepContextMenuOpen(event: PointerEvent): void {
    const target = event.target;
    if (target instanceof Element && target.closest('[data-mail-context-menu]')) {
      event.preventDefault();
    }
  }
</script>

<AlertDialog.Root bind:open>
  <AlertDialog.Portal>
    <AlertDialog.Overlay class="dialog-overlay" />
    <AlertDialog.Content class="dialog-content max-w-[30rem]" onInteractOutside={keepContextMenuOpen}>
      <div class="px-4 pt-4 pb-2">
        <AlertDialog.Title class="text-base font-semibold leading-5 tracking-tight">{title}</AlertDialog.Title>
        <AlertDialog.Description class={cn('mt-1.5 text-sm leading-relaxed text-muted-foreground', !description && 'sr-only')}>
          {description || title}
        </AlertDialog.Description>
      </div>
      {#if children}
        <div class="px-4 pb-3 text-sm leading-relaxed">
          {@render children()}
        </div>
      {/if}
      <div class="dialog-footer">
        <AlertDialog.Cancel
          class="btn btn-outline"
          disabled={pending}
          onclick={() => onCancel?.()}
        >
          {cancelLabel || t('common.cancel')}
        </AlertDialog.Cancel>
        <AlertDialog.Action
          class={cn('btn', destructive ? 'btn-destructive' : 'btn-primary')}
          disabled={pending || confirmDisabled}
          onclick={() => onConfirm?.()}
        >
          {pending ? t('common.working') : (confirmLabel || t('common.confirm'))}
        </AlertDialog.Action>
      </div>
    </AlertDialog.Content>
  </AlertDialog.Portal>
</AlertDialog.Root>
