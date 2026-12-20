<script lang="ts">
  import { t } from '$lib/i18n/index.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';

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
  <Banner variant="destructive" className="items-start" tabindex={-1}>
    <div class="flex flex-col gap-1.5">
      <div class="flex items-center gap-2 font-medium">
        <span>{title || t('settings.errorSummaryTitle')}</span>
        <span class="font-normal opacity-80">({errors.length})</span>
      </div>
      <ul class="flex flex-col gap-0.5">
        {#each errors as err (err.field)}
          <li>
            <button type="button" class="text-left underline underline-offset-2 hover:opacity-80" onclick={() => jump(err.field)}>
              {err.label}: {err.message}
            </button>
          </li>
        {/each}
      </ul>
    </div>
  </Banner>
{/if}
