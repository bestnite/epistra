<script lang="ts">
  import type { MailboxView, SettingsResponse } from '$lib/api';
  import RegistryFields from '$lib/components/settings/RegistryFields.svelte';
  import PrivacySection from '$lib/components/settings/PrivacySection.svelte';

  let {
    response,
    mailboxId = '',
    mailboxes = [],
    onSaved,
    dirty = $bindable(false)
  }: {
    response: SettingsResponse;
    mailboxId?: string;
    mailboxes?: MailboxView[];
    onSaved: (resp: SettingsResponse) => void;
    dirty?: boolean;
  } = $props();

  let viewDirty = $state(false);
  let privacyDirty = $state(false);

  $effect(() => {
    dirty = viewDirty || privacyDirty;
  });
</script>

<div class="flex flex-col gap-4">
  <section>
    <RegistryFields
      keys={['reading.mode', 'reading.markReadDelaySeconds', 'reading.markReadPolicy', 'reader.showUnsubscribe', 'reader.showCodeCopy', 'reader.showSenderActions', 'reader.showSummaryAction', 'reader.oneClickUnsubscribe', 'reader.codeDetection']}
      {response}
      {mailboxId}
      {mailboxes}
      bind:dirty={viewDirty}
      {onSaved}
    />
  </section>

  <div id="privacy">
    <PrivacySection {response} {mailboxId} {mailboxes} {onSaved} bind:dirty={privacyDirty} />
  </div>
</div>
