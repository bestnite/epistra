<script lang="ts">
  import type { MailboxView } from '$lib/api';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import { mailboxStateLabel, providerName, t } from '$lib/i18n/index.svelte';
  import { initials } from '$lib/utils';

  let {
    open = $bindable(false),
    mailboxes = [],
    defaultMailboxId = '',
    onpick
  }: {
    open?: boolean;
    mailboxes: MailboxView[];
    defaultMailboxId?: string;
    onpick: (mailboxId: string) => void;
  } = $props();

  const sortedMailboxes = $derived(
    [...mailboxes].sort(
      (a, b) => (a.sortOrder ?? 0) - (b.sortOrder ?? 0) || a.email.localeCompare(b.email)
    )
  );

  function customName(m: MailboxView): string {
    const name = (m.name ?? '').trim();
    if (!name || name === m.email.trim() || name === providerName(m.provider)) return '';
    return name;
  }

  function choose(m: MailboxView) {
    open = false;
    onpick(m.id);
  }
</script>

<Dialog
  bind:open
  title={t('compose.pickSenderTitle')}
  description={t('compose.pickSenderDescription')}
  size="sm"
>
  {#if sortedMailboxes.length === 0}
    <p class="py-1 text-xs text-muted-foreground">{t('sidebar.noMailboxes')}</p>
  {:else}
    <ul class="-m-1 flex max-h-72 min-w-0 flex-col gap-1.5 overflow-y-auto overscroll-contain p-1 sm:max-h-80">
      {#each sortedMailboxes as m (m.id)}
        {@const name = customName(m)}
        {@const isDefault = m.id === defaultMailboxId}
        <li class="min-w-0">
          <button
            type="button"
            class="flex w-full min-w-0 items-center gap-2.5 rounded-md border border-border bg-card px-2.5 py-2 text-left transition-colors hover:bg-muted focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring sm:px-3"
            onclick={() => choose(m)}
          >
            <span
              class="inline-flex size-8 shrink-0 items-center justify-center rounded-full bg-muted text-xs font-semibold text-foreground"
              aria-hidden="true"
            >
              {initials(name || m.email, m.email)}
            </span>
            <span class="flex min-w-0 flex-1 flex-col gap-0.5">
              <span class="flex min-w-0 items-center gap-1.5">
                <span class="min-w-0 flex-1 truncate text-sm font-medium text-foreground">{m.email}</span>
                {#if isDefault}
                  <Badge variant="outline" className="shrink-0">{t('compose.defaultSender')}</Badge>
                {/if}
              </span>
              {#if name}
                <span class="truncate text-xs text-muted-foreground">{name}</span>
              {/if}
              {#if m.state !== 'active'}
                <span class="flex min-w-0 items-start gap-1.5 text-[0.7rem] leading-4 text-muted-foreground">
                  <span class="mt-[0.2rem] size-1.5 shrink-0 rounded-full bg-warning" aria-hidden="true"></span>
                  <span class="min-w-0 break-words">{mailboxStateLabel(m.state)}</span>
                </span>
              {/if}
            </span>
          </button>
        </li>
      {/each}
    </ul>
  {/if}
  <div class="mt-3 flex justify-end">
    <Button variant="secondary" size="sm" onclick={() => { open = false; }}>{t('common.cancel')}</Button>
  </div>
</Dialog>
