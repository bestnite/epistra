<script lang="ts">
  import { api } from '$lib/api';
  import { t, localizeError } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';

  let {
    open = $bindable(false),
    mailboxId,
    mailboxName = '',
    allowNone = false,
    initialSince = '',
    onDone
  }: {
    open?: boolean;
    mailboxId: string;
    mailboxName?: string;
    allowNone?: boolean;
    initialSince?: string;
    onDone?: () => void | Promise<void>;
  } = $props();

  type Preset = '30d' | '6m' | '1y' | 'custom';
  let choice = $state<'all' | 'since'>('since');
  let preset = $state<Preset>('1y');
  let customDate = $state('');
  let busy = $state(false);
  let error = $state('');
  let wasOpen = false;

  const today = $derived(localDate(new Date().toISOString()));
  const presets: Array<{ id: Preset; label: string }> = [
    { id: '30d', label: 'settings.historyDownload.30d' },
    { id: '6m', label: 'settings.historyDownload.6m' },
    { id: '1y', label: 'settings.historyDownload.1y' },
    { id: 'custom', label: 'settings.historyDownload.custom' }
  ];

  function pad(n: number): string {
    return String(n).padStart(2, '0');
  }

  function localDate(iso: string): string {
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return '';
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
  }

  $effect(() => {
    if (open && !wasOpen) {
      wasOpen = true;
      error = '';
      busy = false;
      if (!allowNone && initialSince) {
        choice = 'since';
        preset = 'custom';
        customDate = localDate(initialSince);
      } else if (!allowNone) {
        choice = 'all';
        preset = '1y';
        customDate = '';
      } else {
        choice = 'since';
        preset = '1y';
        customDate = '';
      }
    } else if (!open) {
      wasOpen = false;
    }
  });

  function selectedSince(): string | null {
    if (preset === 'custom') {
      if (!customDate) return null;
      const d = new Date(`${customDate}T00:00:00`);
      if (Number.isNaN(d.getTime()) || d.getTime() > Date.now()) return null;
      return d.toISOString();
    }
    const d = new Date();
    if (preset === '30d') d.setDate(d.getDate() - 30);
    else if (preset === '6m') d.setMonth(d.getMonth() - 6);
    else d.setFullYear(d.getFullYear() - 1);
    return d.toISOString();
  }

  function skip(): void {
    open = false;
  }

  async function submit(): Promise<void> {
    if (!mailboxId || busy) return;
    error = '';
    let body: { mode: 'all' } | { mode: 'since'; since: string };
    if (choice === 'all') {
      body = { mode: 'all' };
    } else {
      const since = selectedSince();
      if (!since) {
        error = t('settings.historyDownload.dateRequired');
        return;
      }
      body = { mode: 'since', since };
    }
    busy = true;
    try {
      await api.mailboxes.archiveStart(mailboxId, body);
      app.toast({ title: t('settings.archive.started'), variant: 'success' });
      open = false;
      await onDone?.();
    } catch (err) {
      error = localizeError(err);
    } finally {
      busy = false;
    }
  }
</script>

<Dialog
  bind:open
  title={t('settings.historyDownload.title')}
  description={t('settings.historyDownload.description')}
  size="md"
  closeOnOutsideClick={false}
>
  <div class="flex flex-col gap-3">
    {#if mailboxName}
      <p class="text-xs text-muted-foreground">{mailboxName}</p>
    {/if}
    {#if error}
      <Banner variant="destructive" role="alert">
        {#snippet children()}<span>{error}</span>{/snippet}
      </Banner>
    {/if}
    <label class="flex cursor-pointer items-start gap-2.5 rounded-md border border-border px-3 py-2.5">
      <input type="radio" name="history-download-range" value="all" bind:group={choice} class="mt-0.5" />
      <span class="min-w-0">
        <span class="block text-sm font-medium">{t('settings.historyDownload.full')}</span>
        <span class="mt-0.5 block text-xs text-muted-foreground">{t('settings.historyDownload.fullHint')}</span>
      </span>
    </label>
    <div class="rounded-md border border-border px-3 py-2.5">
      <label class="flex cursor-pointer items-start gap-2.5">
        <input type="radio" name="history-download-range" value="since" bind:group={choice} class="mt-0.5" />
        <span class="min-w-0">
          <span class="block text-sm font-medium">{t('settings.historyDownload.since')}</span>
          <span class="mt-0.5 block text-xs text-muted-foreground">{t('settings.historyDownload.sinceHint')}</span>
        </span>
      </label>
      {#if choice === 'since'}
        <div class="ml-6 mt-2 flex flex-wrap gap-1.5">
          {#each presets as p (p.id)}
            <Button
              variant={preset === p.id ? 'primary' : 'outline'}
              size="sm"
              onclick={() => { preset = p.id; }}
            >
              {t(p.label)}
            </Button>
          {/each}
        </div>
        {#if preset === 'custom'}
          <label class="ml-6 mt-2 flex flex-wrap items-center gap-2 text-xs">
            <span class="text-muted-foreground">{t('settings.historyDownload.fromDate')}</span>
            <Input type="date" max={today} bind:value={customDate} className="w-auto" />
          </label>
        {/if}
      {/if}
    </div>
    <p class="text-xs text-muted-foreground">{t('settings.historyDownload.newMailNote')}</p>
    <div class="mt-1 flex flex-wrap justify-end gap-2">
      {#if allowNone}
        <Button variant="ghost" disabled={busy} onclick={skip}>{t('settings.historyDownload.skip')}</Button>
      {:else}
        <Button variant="ghost" disabled={busy} onclick={() => { open = false; }}>{t('common.cancel')}</Button>
      {/if}
      <Button variant="primary" loading={busy} onclick={() => void submit()}>{t('settings.historyDownload.confirm')}</Button>
    </div>
  </div>
</Dialog>
