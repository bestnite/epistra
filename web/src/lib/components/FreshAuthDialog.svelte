<script lang="ts">
  import { Dialog } from 'bits-ui';
  import { onDestroy, onMount } from 'svelte';
  import { t } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import { ShieldCheck, LoaderCircle } from '@lucide/svelte';

  $effect(() => {
    if (app.reauth.open && !app.reauth.pending) {
      // Focus after the dialog mounts.
      setTimeout(() => (document.getElementById('reauth-password') as HTMLInputElement | null)?.focus(), 30);
    }
  });

  onDestroy(() => {
    app.reauth.password = '';
  });

  function handleOpenChange(next: boolean) {
    if (next) {
      app.reauth.open = true;
      return;
    }
    if (app.reauth.pending) {
      app.reauth.open = true;
      return;
    }
    app.cancelReauth();
  }

  function submit(e: Event) {
    e.preventDefault();
    if (app.reauth.pending) return;
    void app.submitReauth(app.reauth.password);
  }
</script>

<Dialog.Root bind:open={app.reauth.open} onOpenChange={handleOpenChange}>
  <Dialog.Portal>
    <Dialog.Overlay class="dialog-overlay dialog-overlay-top" />
    <Dialog.Content class="dialog-content dialog-content-top max-w-[28rem] animate-in" interactOutsideBehavior="ignore" onEscapeKeydown={(e) => { if (app.reauth.pending) e.preventDefault(); }}>
      <div class="dialog-header">
        <div class="flex items-start gap-2.5">
          <span class="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-full bg-muted"><ShieldCheck class="size-4 text-muted-foreground" aria-hidden="true" /></span>
          <div class="min-w-0">
            <Dialog.Title class="text-base font-semibold leading-5 tracking-tight">{t('auth.reauthTitle')}</Dialog.Title>
            <Dialog.Description class="mt-1 text-xs leading-relaxed text-muted-foreground">{t('auth.reauthBody')}</Dialog.Description>
          </div>
        </div>
      </div>
      <form onsubmit={submit}>
        <div class="dialog-body flex flex-col gap-3">
          {#if app.reauth.error}
            <Banner variant="destructive">
              <span>{app.reauth.error}</span>
            </Banner>
          {/if}
          <label class="flex flex-col gap-1">
            <span class="label-text">{t('auth.password')}</span>
            <Input
              id="reauth-password"
              type="password"
              autocomplete="current-password"
              value={app.reauth.password}
              disabled={app.reauth.pending}
              placeholder={t('auth.password')}
              aria-label={t('auth.password')}
              oninput={(e) => { app.reauth.password = e.currentTarget.value; }}
            />
          </label>
          <p class="text-xs text-muted-foreground">{t('auth.reauthBody')}</p>
        </div>
        <div class="dialog-footer">
          <Button type="button" variant="outline" disabled={app.reauth.pending} onclick={() => app.cancelReauth()}>{t('auth.reauthCancel')}</Button>
          <Button type="submit" variant="primary" loading={app.reauth.pending}>
            {app.reauth.pending ? t('auth.reauthWorking') : t('auth.reauthSubmit')}
          </Button>
        </div>
      </form>
    </Dialog.Content>
  </Dialog.Portal>
</Dialog.Root>
