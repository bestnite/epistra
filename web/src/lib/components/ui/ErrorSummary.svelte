<script lang="ts">
  import { t } from '$lib/i18n/index.svelte';
  import { CircleAlert } from '@lucide/svelte';

  export interface SummaryError {
    field: string;
    label: string;
    message: string;
  }

  let {
    title = '',
    errors = [],
    onjump
  }: {
    title?: string;
    errors: SummaryError[];
    onjump?: (field: string) => void;
  } = $props();

  function jump(field: string) {
    onjump?.(field);
    const el = document.getElementById(`field-${field}`) || document.querySelector(`[name="${field}"]`);
    if (el instanceof HTMLElement) {
      el.scrollIntoView({ block: 'center', behavior: 'smooth' });
      el.focus({ preventScroll: true });
    }
  }
</script>

{#if errors.length}
  <div class="banner banner-destructive flex-col gap-1.5" role="alert" tabindex="-1">
    <div class="flex items-center gap-2 font-medium">
      <CircleAlert class="size-4 shrink-0" aria-hidden="true" />
      <span>{title || t('settings.errorSummaryTitle')}</span>
      <span class="font-normal opacity-80">({errors.length})</span>
    </div>
    <ul class="flex flex-col gap-0.5 pl-6">
      {#each errors as err (err.field)}
        <li>
          <button type="button" class="text-left underline underline-offset-2 hover:opacity-80" onclick={() => jump(err.field)}>
            {err.label}: {err.message}
          </button>
        </li>
      {/each}
    </ul>
  </div>
{/if}
