<script lang="ts">
  import { onMount } from 'svelte';
  import { api, type StatusResponse } from '$lib/api';
  import { t, localizeError } from '$lib/i18n/index.svelte';
  import { formatDate as fmtDate } from '$lib/utils';
  import { statusStore } from '$lib/status.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import { Info, Tag, GitBranch, Clock, ExternalLink } from '@lucide/svelte';

  const repoUrl = 'https://git.nite07.com/nite/epistra';
  const repoLabel = 'git.nite07.com/nite/epistra';

  let status = $state<StatusResponse | null>(null);
  let loading = $state(true);
  let loadError = $state('');

  onMount(() => {
    void load();
  });

  async function load() {
    loading = true;
    loadError = '';
    try {
      status = await statusStore.refresh();
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
    }
  }
</script>

{#if loadError}
  <Banner variant="destructive">
    {#snippet actions()}<Button variant="outline" size="sm" onclick={load}>{t('common.retry')}</Button>{/snippet}
    <span class="flex-1">{loadError}</span>
  </Banner>
{/if}

{#if loading && !status}
  <div class="flex flex-col gap-3">
    <Skeleton className="h-28 w-full" /><Skeleton className="h-20 w-full" />
  </div>
{:else if status}
  <section class="panel">
    <div class="flex items-start gap-3">
      <div class="flex size-10 shrink-0 items-center justify-center rounded-lg border border-border bg-muted/40 text-primary">
        <Info class="size-5" aria-hidden="true" />
      </div>
      <div class="min-w-0">
        <h2 class="text-base font-semibold">{t('common.appName')}</h2>
        <p class="mt-0.5 text-sm text-muted-foreground">{t('settings.about.tagline')}</p>
      </div>
    </div>
  </section>

  <section class="panel">
    <dl class="grid gap-2 text-xs sm:grid-cols-2">
      <div class="rounded-md border border-border bg-muted/25 p-2.5">
        <dt class="flex items-center gap-1.5 text-xs text-muted-foreground"><Tag class="size-3.5" aria-hidden="true" /> {t('settings.about.version')}</dt>
        <dd class="mt-0.5 font-mono text-sm font-semibold">{status.version || '—'}</dd>
      </div>
      <div class="rounded-md border border-border bg-muted/25 p-2.5">
        <dt class="flex items-center gap-1.5 text-xs text-muted-foreground"><GitBranch class="size-3.5" aria-hidden="true" /> {t('settings.about.repository')}</dt>
        <dd class="mt-0.5">
          <a
            class="inline-flex items-center gap-1 break-all font-mono text-sm font-semibold text-primary underline-offset-2 hover:underline"
            href={repoUrl}
            target="_blank"
            rel="noopener noreferrer"
            title={t('settings.about.repositoryHint')}
          >
            {repoLabel}
            <ExternalLink class="size-3.5 shrink-0" aria-hidden="true" />
          </a>
        </dd>
      </div>
      {#if status.startedAt}
        <div class="rounded-md border border-border bg-muted/25 p-2.5 sm:col-span-2">
          <dt class="flex items-center gap-1.5 text-xs text-muted-foreground"><Clock class="size-3.5" aria-hidden="true" /> {t('settings.about.startedAt')}</dt>
          <dd class="mt-0.5 text-sm font-semibold">{fmtDate(status.startedAt)}</dd>
        </div>
      {/if}
    </dl>
  </section>
{/if}
