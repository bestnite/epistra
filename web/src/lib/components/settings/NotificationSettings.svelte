<script lang="ts">
  import type { MailboxView, SettingsResponse } from '$lib/api';
  import NotificationsSection from '$lib/components/settings/NotificationsSection.svelte';
  import RoutingSection from '$lib/components/settings/RoutingSection.svelte';
  import { router } from '$lib/router.svelte';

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

  let notificationsDirty = $state(false);

  $effect(() => {
    dirty = notificationsDirty;
  });
</script>

<div class="flex flex-col gap-4">
  <NotificationsSection {response} {mailboxId} {onSaved} bind:dirty={notificationsDirty} />

  <div id="routing">
    <RoutingSection {mailboxes} onOpenInbox={() => router.navigate(router.mainHref())} />
  </div>
</div>
