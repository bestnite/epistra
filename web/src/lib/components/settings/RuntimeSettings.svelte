<script lang="ts">
  import type { MailboxView, SettingsResponse } from '$lib/api';
  import { t } from '$lib/i18n/index.svelte';
  import BackgroundSection from '$lib/components/settings/BackgroundSection.svelte';
  import MaintenanceSection from '$lib/components/settings/MaintenanceSection.svelte';
  import RegistryFields from '$lib/components/settings/RegistryFields.svelte';

  let {
    response,
    mailboxId = '',
    mailboxes = [],
    onSaved,
    onNavigate,
    dirty = $bindable(false)
  }: {
    response: SettingsResponse;
    mailboxId?: string;
    mailboxes?: MailboxView[];
    onSaved: (resp: SettingsResponse) => void;
    onNavigate: (section: string) => void;
    dirty?: boolean;
  } = $props();

  let backgroundDirty = $state(false);
  let limitsDirty = $state(false);

  $effect(() => {
    dirty = backgroundDirty || limitsDirty;
  });
</script>

<div class="flex flex-col gap-4">
  <div id="maintenance">
    <MaintenanceSection {mailboxes} {onNavigate} />
  </div>

  <div id="background">
    <BackgroundSection {response} {mailboxId} {mailboxes} {onSaved} bind:dirty={backgroundDirty} />
  </div>

  <section id="limits">
    <h2 class="mb-2 text-sm font-semibold">{t('settings.runtime.limitsTitle')}</h2>
    <RegistryFields
      keys={['limits.maxConcurrentRequests', 'limits.maxPerHost', 'limits.requestTimeoutSeconds', 'limits.uploadBudgetMB', 'limits.retryBudget', 'limits.historyRetentionDays']}
      {response}
      {mailboxId}
      {mailboxes}
      bind:dirty={limitsDirty}
      {onSaved}
    />
  </section>
</div>
