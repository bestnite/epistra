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
  import SettingsCard from '$lib/components/settings/SettingsCard.svelte';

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
  <SettingsCard id="system-about" title={t('settings.about.title')} description={t('settings.about.tagline')}>
    {#snippet icon()}<Info class="size-4" aria-hidden="true" />{/snippet}
    <dl class="grid gap-x-4 gap-y-3 text-xs sm:grid-cols-2">
      <div>
        <dt class="flex items-center gap-1.5 text-xs text-muted-foreground"><Tag class="size-3.5" aria-hidden="true" /> {t('settings.about.version')}</dt>
        <dd class="mt-0.5 font-mono text-sm font-semibold">{status.version || '—'}</dd>
      </div>
      <div>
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
        <div class="sm:col-span-2">
          <dt class="flex items-center gap-1.5 text-xs text-muted-foreground"><Clock class="size-3.5" aria-hidden="true" /> {t('settings.about.startedAt')}</dt>
          <dd class="mt-0.5 text-sm font-semibold">{fmtDate(status.startedAt)}</dd>
        </div>
      {/if}
    </dl>
  </SettingsCard>
{/if}
