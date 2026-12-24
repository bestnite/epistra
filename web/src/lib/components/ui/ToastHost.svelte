<script lang="ts">
  import { app } from '$lib/state.svelte';
  import { t } from '$lib/i18n/index.svelte';
  import { X, CircleAlert, CheckCircle2, Info, TriangleAlert } from '@lucide/svelte';
  import { fly } from 'svelte/transition';
  import { motionDuration } from '$lib/motion';
  import { cn } from '$lib/utils';
</script>

<div
  class="pointer-events-none fixed bottom-3 right-3 z-[120] flex w-[min(24rem,calc(100vw-1.5rem))] flex-col gap-2"
  aria-live="polite"
  aria-atomic="false"
>
  {#each app.toasts as toast (toast.id)}
    <div
      class={cn(
        'pointer-events-auto flex items-start gap-2.5 rounded-lg border bg-popover px-3 py-2.5 text-popover-foreground shadow-[var(--shadow-pop)]',
        toast.variant === 'destructive' && 'border-destructive/50',
        toast.variant === 'warning' && 'border-warning-border',
        toast.variant === 'success' && 'border-success-border'
      )}
      role={toast.variant === 'destructive' ? 'alert' : 'status'}
      transition:fly={{ y: 8, duration: motionDuration(140) }}
    >
      <span class="flex h-5 shrink-0 items-center" aria-hidden="true">
        {#if toast.variant === 'destructive'}
          <CircleAlert class="size-4 text-destructive" />
        {:else if toast.variant === 'success'}
          <CheckCircle2 class="size-4 text-success-fg" />
        {:else if toast.variant === 'warning'}
          <TriangleAlert class="size-4 text-warning-fg" />
        {:else}
          <Info class="size-4 text-muted-foreground" />
        {/if}
      </span>
      <div class="min-w-0 flex-1">
        <p class="text-sm font-medium leading-5">{toast.title}</p>
        {#if toast.description}
          <p class="mt-0.5 text-xs leading-relaxed text-muted-foreground">{toast.description}</p>
        {/if}
        {#if toast.action}
          <button
            type="button"
            class="btn btn-outline btn-sm mt-2"
            onclick={() => {
              toast.action?.onClick();
              app.dismissToast(toast.id);
            }}
          >
            {toast.action.label}
          </button>
        {/if}
      </div>
      <div class="flex h-5 shrink-0 items-center">
        <button
          type="button"
          class="icon-btn icon-btn-sm -mr-1 shrink-0"
          aria-label={t('toast.close')}
          onclick={() => app.dismissToast(toast.id)}
        >
          <X class="size-3.5" aria-hidden="true" />
        </button>
      </div>
    </div>
  {/each}
</div>
