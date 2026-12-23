<script lang="ts">
  import type { MailboxView, SettingsResponse } from '$lib/api';
  import CompositionSection from '$lib/components/settings/CompositionSection.svelte';
  import SenderIdentitySection from '$lib/components/settings/SenderIdentitySection.svelte';

  let {
    response,
    mailboxId = '',
    mailboxes = [],
    onSaved,
    onMailboxChanged,
    dirty = $bindable(false)
  }: {
    response: SettingsResponse;
    mailboxId?: string;
    mailboxes?: MailboxView[];
    onSaved: (resp: SettingsResponse) => void;
    onMailboxChanged: () => void | Promise<void>;
    dirty?: boolean;
  } = $props();

  let composeDirty = $state(false);
  let identityDirty = $state(false);

  $effect(() => {
    dirty = composeDirty || identityDirty;
  });
</script>

<div class="flex flex-col gap-4">
  <CompositionSection {response} {mailboxId} {mailboxes} {onSaved} bind:dirty={composeDirty} />

  <SenderIdentitySection {mailboxes} {mailboxId} onChanged={onMailboxChanged} bind:dirty={identityDirty} />
</div>
