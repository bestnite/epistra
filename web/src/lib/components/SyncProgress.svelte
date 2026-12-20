<script lang="ts">
  import type { SyncProgress as SyncProgressState } from '$lib/api';
  import { t } from '$lib/i18n/index.svelte';
  import { LoaderCircle } from '@lucide/svelte';

  interface Props {
    mailbox: { name: string; progress?: SyncProgressState };
    showName?: boolean;
  }

  let { mailbox, showName = false }: Props = $props();

  const progress = $derived(mailbox.progress);
  const total = $derived(progress?.total && progress.total > 0 ? progress.total : 0);
  const percent = $derived(
    progress && total > 0
      ? Math.max(0, Math.min(100, Math.floor((progress.processed / total) * 100)))
      : null
  );
  const label = $derived.by(() => {
    const p = progress;
    if (!p) return t('sync.waiting');
    if (p.phase === 'baseline') {
      if (p.total && p.total > 0) {
        return t('sync.baselineTotal', { processed: Math.min(p.processed, p.total), total: p.total });
      }
      return t('sync.baseline', { processed: p.processed });
    }
    if (p.phase === 'incremental') {
      return p.processed > 0
        ? t('sync.incrementalProcessed', { processed: p.processed })
        : t('sync.incremental');
    }
    if (p.phase === 'rebuild') {
      if (p.total && p.total > 0) {
        return t('sync.rebuildTotal', { processed: Math.min(p.processed, p.total), total: p.total });
      }
      return t('sync.rebuild', { processed: p.processed });
    }
    return t('sync.preparing');
  });
  const displayLabel = $derived(showName ? `${mailbox.name} · ${label}` : label);
</script>

<div class="sync-progress">
  <div class="sync-progress-head">
    <LoaderCircle class="size-3.5 shrink-0 animate-spin" aria-hidden="true" />
    <span class="min-w-0 flex-1 truncate">{displayLabel}</span>
    {#if percent !== null}<span class="sync-progress-percent">{percent}%</span>{/if}
  </div>
  <div
    class="sync-progress-track"
    role="progressbar"
    aria-label={displayLabel}
    aria-valuetext={displayLabel}
    aria-valuemin={0}
    aria-valuemax={total > 0 ? total : undefined}
    aria-valuenow={percent ?? undefined}
  >
    {#if percent !== null}
      <div class="sync-progress-fill" style:width={`${percent}%`}></div>
    {:else}
      <div class="sync-progress-indeterminate"></div>
    {/if}
  </div>
</div>
