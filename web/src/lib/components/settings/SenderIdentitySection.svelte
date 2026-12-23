<script lang="ts">
  import { tick } from 'svelte';
  import { ApiError, api, type MailboxView } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { router } from '$lib/router.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import { Save, AtSign } from '@lucide/svelte';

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

  let displayName = $state('');
  let saving = $state(false);
  let saveError = $state('');
  let loadedFor = $state('');
  let baseline = $state('');
  let lastMailboxKey = '';
  let lastFocusKey = '';

  const mailbox = $derived(mailboxes.find((m) => m.id === mailboxId) || null);

  $effect(() => {
    const mid = mailboxId;
    const mb = mailbox;
    if (!mid) {
      loadedFor = '';
      lastMailboxKey = '';
      return;
    }
    if (!mb) return;
    const key = `${mb.id}|${mb.updatedAt || ''}`;
    if (loadedFor === mid && lastMailboxKey === key) return;
    displayName = mb.displayName || '';
    baseline = displayName;
    saveError = '';
    loadedFor = mid;
    lastMailboxKey = key;
  });

  $effect(() => {
    dirty = Boolean(mailboxId) && loadedFor === mailboxId && displayName !== baseline;
  });

  $effect(() => {
    const focus = router.route.query.get('focus') || '';
    if (focus !== 'identity') {
      lastFocusKey = '';
      return;
    }
    const mid = mailboxId;
    if (!mailbox || loadedFor !== mid) return;
    const key = `${mid}:${focus}`;
    if (lastFocusKey === key) return;
    lastFocusKey = key;
    void tick().then(() => {
      if (`${mailboxId}:${router.route.query.get('focus') || ''}` !== key) return;
      const input = document.getElementById('sender-display-name') as HTMLInputElement | null;
      input?.focus({ preventScroll: true });
    });
  });

  async function save() {
    if (!mailbox || saving) return;
    saveError = '';
    const next = displayName.trim();
    saving = true;
    try {
      await api.mailboxes.patch(mailbox.id, { displayName: next });
      displayName = next;
      baseline = next;
      await onChanged();
      // Parent reload replaces the mailbox object; force init on next run.
      lastMailboxKey = '';
      loadedFor = '';
      app.toast({ title: t('settings.identity.saved'), variant: 'success' });
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        saveError = localizeApiErrorWithCode(err);
      } else {
        saveError = localizeError(err);
      }
    } finally {
      saving = false;
    }
  }
</script>

<div id="identity">
  {#if !mailboxId}
    <section class="panel">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <AtSign class="size-4" aria-hidden="true" /> {t('settings.compose.senderTitle')}
        <HintTip text={t('settings.identity.displayNameHint')} ariaLabel={t('common.helpLabel', { label: t('settings.compose.senderTitle') })} />
      </h2>
      <p class="mt-2 text-xs text-muted-foreground">
        {mailboxes.length ? t('settings.compose.senderSelect') : t('settings.identity.noMailboxes')}
      </p>
    </section>
  {:else if !mailbox}
    <section class="panel">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <AtSign class="size-4" aria-hidden="true" /> {t('settings.compose.senderTitle')}
        <HintTip text={t('settings.identity.displayNameHint')} ariaLabel={t('common.helpLabel', { label: t('settings.compose.senderTitle') })} />
      </h2>
      <Banner variant="warning" className="mt-3">
        {t('settings.identity.noMailboxes')}
      </Banner>
    </section>
  {:else}
    <section class="panel">
      <div class="flex flex-wrap items-start justify-between gap-2">
        <h2 class="flex items-center gap-1.5 text-sm font-semibold">
          <AtSign class="size-4" aria-hidden="true" /> {t('settings.compose.senderTitle')}
          <HintTip text={t('settings.identity.displayNameHint')} ariaLabel={t('common.helpLabel', { label: t('settings.compose.senderTitle') })} />
        </h2>
        <span class="text-xs text-muted-foreground">{mailbox.email}</span>
      </div>
      {#if saveError}<Banner variant="destructive" className="mt-3">{saveError}</Banner>{/if}
      <div class="mt-3 flex flex-col gap-3 sm:flex-row sm:items-end">
        <label class="flex flex-1 flex-col gap-1">
          <span class="label-text">{t('settings.identity.displayName')}</span>
          <Input id="sender-display-name" bind:value={displayName} aria-label={t('settings.identity.displayName')} />
        </label>
        <Button variant="primary" loading={saving} disabled={displayName === baseline} onclick={save}>
          {#if !saving}<Save class="size-4" aria-hidden="true" />{/if}
          {saving ? t('settings.savingSection') : t('settings.identity.save')}
        </Button>
      </div>
    </section>
  {/if}
</div>
