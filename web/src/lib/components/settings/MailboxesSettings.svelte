<script lang="ts">
  import type { MailboxView } from '$lib/api';
  import ConnectionsSection from '$lib/components/settings/ConnectionsSection.svelte';
  import MailboxProfileSection from '$lib/components/settings/MailboxProfileSection.svelte';

  let {
    mailboxes = [],
    mailboxId = '',
    onChanged,
    dirty = $bindable(false)
  }: {
    mailboxes: MailboxView[];
    mailboxId?: string;
    onChanged: () => void | Promise<void>;
    dirty?: boolean;
  } = $props();

  let profileDirty = $state(false);

  $effect(() => {
    dirty = profileDirty;
  });
</script>

<div class="flex flex-col gap-4">
  <div id="connections">
    <ConnectionsSection {mailboxes} {onChanged} />
  </div>

  <div id="folders">
    <MailboxProfileSection {mailboxes} {mailboxId} {onChanged} bind:dirty={profileDirty} />
  </div>
</div>
