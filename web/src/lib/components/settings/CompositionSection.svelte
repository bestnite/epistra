<script lang="ts">
  import { onDestroy, tick } from 'svelte';
  import DOMPurify from 'dompurify';
  import { ApiError, api, type MailboxView, type SettingsResponse } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode, settingLabel } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { cn, formatBytes } from '$lib/utils';
  import RegistryFields from '$lib/components/settings/RegistryFields.svelte';
  import RichEditor from '$lib/components/RichEditor.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Textarea from '$lib/components/ui/Textarea.svelte';
  import ErrorSummary, { type SummaryError } from '$lib/components/ui/ErrorSummary.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import { Save, RotateCcw, ImagePlus, Eye, X, LoaderCircle, CircleAlert, Info, Image as ImageIcon } from '@lucide/svelte';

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

  let regDirty = $state(false);
  let sigDirty = $state(false);
  let html = $state('');
  let sigText = $state('');
  let inlineUploadIds = $state<string[]>([]);
  let imageUrls = $state<Record<string, string>>({});
  let uploadNames = $state<Record<string, string>>({});
  let richEditor = $state<any>(null);
  let fileInput = $state<HTMLInputElement | null>(null);
  let savingSig = $state(false);
  let sigError = $state('');
  let fieldErrors = $state<Record<string, string>>({});
  let resetting = $state(false);
  let uploading = $state(false);
  let dragActive = $state(false);
  let showPreview = $state(true);

  let baseline = '';
  let lastLoadedKey = '';
  let ownedUrls = new Set<string>();
  let initDone = $state(false);

  $effect(() => {
    dirty = regDirty || sigDirty;
  });

  const signatureItem = $derived(response.snapshot?.items?.['compose.signature'] || null);
  const effectiveSig = $derived.by(() => {
    const item = signatureItem;
    const v = (item?.value ?? {}) as { html?: string; text?: string; inlineUploadIds?: string[] };
    return {
      html: typeof v.html === 'string' ? v.html : '',
      text: typeof v.text === 'string' ? v.text : '',
      inlineUploadIds: Array.isArray(v.inlineUploadIds) ? v.inlineUploadIds : []
    };
  });
  const sigKey = $derived(`${mailboxId || 'global'}|${JSON.stringify(effectiveSig)}`);
  const hasOverride = $derived(Boolean(mailboxId) ? signatureItem?.mailbox !== undefined && signatureItem?.mailbox !== null : signatureItem?.global !== undefined && signatureItem?.global !== null);
  const sigScopeLabel = $derived(mailboxId ? t('settings.privacy.exceptionsMailboxScope', { mailbox: mailboxes.find((m) => m.id === mailboxId)?.name || mailboxId }) : t('settings.globalScope'));

  $effect(() => {
    if (!initDone) return;
    const key = sigKey;
    if (key !== lastLoadedKey) void loadSignature();
  });

  $effect(() => {
    if (initDone) return;
    initDone = true;
    void loadSignature();
  });

  onDestroy(() => {
    for (const u of ownedUrls) {
      try { URL.revokeObjectURL(u); } catch { /* ignore */ }
    }
    ownedUrls.clear();
  });

  function snapshotSig(): string {
    return JSON.stringify({ html, text: sigText, inlineUploadIds });
  }

  function revokePreviews() {
    for (const u of ownedUrls) {
      try { URL.revokeObjectURL(u); } catch { /* ignore */ }
    }
    ownedUrls.clear();
    imageUrls = {};
  }

  async function loadSignature() {
    lastLoadedKey = sigKey;
    const sig = effectiveSig;
    html = sig.html;
    sigText = sig.text;
    inlineUploadIds = [...sig.inlineUploadIds];
    revokePreviews();
    baseline = snapshotSig();
    sigDirty = false;
    sigError = '';
    fieldErrors = {};
    await tick();
    void hydrateImages(inlineUploadIds);
  }

  async function hydrateImages(ids: string[]) {
    for (const id of ids) {
      if (imageUrls[id]) continue;
      try {
        const blob = await api.uploads.contentBlob(id);
        const url = URL.createObjectURL(blob);
        ownedUrls.add(url);
        imageUrls = { ...imageUrls, [id]: url };
      } catch {
        // preview placeholder only
      }
    }
  }

  $effect(() => {
    const snap = snapshotSig();
    if (!initDone) return;
    sigDirty = snap !== baseline;
    if (sigDirty) sigError = '';
  });

  function renderPreview(srcHtml: string, urls: Record<string, string>): string {
    try {
      const doc = new DOMParser().parseFromString(`<div id="sig-preview">${srcHtml}</div>`, 'text/html');
      doc.querySelectorAll('img[data-upload-id]').forEach((img) => {
        const id = img.getAttribute('data-upload-id') || '';
        if (urls[id]) img.setAttribute('src', urls[id]);
      });
      return DOMPurify.sanitize(doc.getElementById('sig-preview')?.innerHTML || '', {
        ALLOWED_TAGS: ['p', 'br', 'div', 'span', 'strong', 'b', 'em', 'i', 'u', 's', 'a', 'ul', 'ol', 'li', 'blockquote', 'table', 'thead', 'tbody', 'tr', 'td', 'th', 'h1', 'h2', 'h3', 'h4', 'img', 'hr', 'sub', 'sup', 'code', 'pre'],
        ALLOWED_ATTR: ['href', 'title', 'target', 'rel', 'class', 'style', 'src', 'alt', 'width', 'height', 'colspan', 'rowspan', 'data-upload-id']
      });
    } catch {
      return '';
    }
  }
  const previewHtml = $derived(renderPreview(html, imageUrls));

  async function handlePickImage(file: File, pos: number) {
    if (uploading) return;
    if (!['image/png', 'image/jpeg', 'image/gif', 'image/webp'].includes(file.type)) {
      app.toast({ title: t('compose.upload.unsupportedInline'), variant: 'warning' });
      return;
    }
    uploading = true;
    sigError = '';
    const previewUrl = URL.createObjectURL(file);
    ownedUrls.add(previewUrl);
    try {
      const up = await api.uploads.upload(file, { mailboxId: mailboxId || 'global', inline: true });
      uploadNames = { ...uploadNames, [up.id]: up.filename };
      imageUrls = { ...imageUrls, [up.id]: previewUrl };
      inlineUploadIds = [...new Set([...inlineUploadIds, up.id])];
      await tick();
      richEditor?.insertImageAt({ uploadId: up.id, previewUrl, alt: '' }, pos);
      await tick();
    } catch (err) {
      try { URL.revokeObjectURL(previewUrl); } catch { /* ignore */ }
      ownedUrls.delete(previewUrl);
      app.toast({ title: t('settings.composition.signatureUploadFailed', { reason: localizeError(err) }), variant: 'destructive' });
    } finally {
      uploading = false;
    }
  }

  function handleFileInput(e: Event) {
    const input = e.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    input.value = '';
    if (file) void handlePickImage(file, richEditor?.selectionPos?.() ?? 0);
  }

  function removeInline(uploadId: string) {
    try { richEditor?.removeUploadImage?.(uploadId); } catch { /* ignore */ }
    inlineUploadIds = inlineUploadIds.filter((id) => id !== uploadId);
    const urls = { ...imageUrls };
    delete urls[uploadId];
    imageUrls = urls;
  }

  function validateSig(): Record<string, string> {
    const errs: Record<string, string> = {};
    if (inlineUploadIds.some((id) => !imageUrls[id])) {
      // keep, server validates existence
    }
    return errs;
  }

  const summaryErrors = $derived.by<SummaryError[]>(() => Object.entries(fieldErrors).map(([field, message]) => ({
    field: `sig-${field}`,
    label: field === 'compose.signature' ? settingLabel('compose.signature') : field,
    message
  })));

  async function saveSignature() {
    if (savingSig) return;
    sigError = '';
    fieldErrors = validateSig();
    if (Object.keys(fieldErrors).length) return;
    savingSig = true;
    try {
      const value = { html, text: sigText, inlineUploadIds: [...inlineUploadIds] };
      const resp = await api.settings.put({
        scope: mailboxId ? 'mailbox' : 'global',
        ownerId: mailboxId || 'global',
        mailboxId: mailboxId || undefined,
        values: { 'compose.signature': value }
      });
      baseline = snapshotSig();
      sigDirty = false;
      onSaved(resp);
      app.toast({ title: t('settings.savedSection'), variant: 'success' });
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        fieldErrors = err.fieldErrors();
        sigError = localizeApiErrorWithCode(err);
      } else {
        sigError = localizeError(err);
      }
    } finally {
      savingSig = false;
    }
  }

  async function resetSignature() {
    if (resetting) return;
    resetting = true;
    sigError = '';
    try {
      const resp = await api.settings.deleteOverride(mailboxId ? 'mailbox' : 'global', mailboxId || 'global', 'compose.signature');
      onSaved(resp);
      app.toast({ title: t('common.done'), variant: 'success', duration: 1600 });
    } catch (err) {
      sigError = localizeError(err);
    } finally {
      resetting = false;
    }
  }
</script>

<div class="flex flex-col gap-4">
  <section>
    <h2 class="mb-2 text-sm font-semibold">{t('settings.composition.composeSectionTitle')}</h2>
    <RegistryFields
      keys={['compose.mode', 'compose.quoteReplies', 'compose.autosaveDelaySeconds', 'compose.defaultMailboxId']}
      {response}
      {mailboxId}
      {mailboxes}
      bind:dirty={regDirty}
      {onSaved}
    />
    <p class="mt-1.5 text-[11px] text-muted-foreground">{t('settings.composition.quoteRepliesHint')} · {t('settings.composition.autosaveHint')}</p>
  </section>

  <section class="panel">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <div>
        <h2 class="text-sm font-semibold">{t('settings.composition.signatureTitle')}</h2>
        <p class="mt-0.5 text-[11px] text-muted-foreground">{t('settings.composition.signatureScopeHint', { scope: sigScopeLabel })}</p>
      </div>
      <div class="flex flex-wrap items-center gap-1.5">
        <Badge variant={mailboxId ? 'primary' : 'secondary'}>{sigScopeLabel}</Badge>
        {#if hasOverride}
          <Badge variant="outline">{t('settings.overridden')}</Badge>
          <Button variant="ghost" size="sm" loading={resetting} disabled={savingSig} onclick={resetSignature}><RotateCcw class="size-3.5" aria-hidden="true" /> {t('settings.resetOverride')}</Button>
        {:else}
          <Badge variant="outline">{t('settings.inherited')}</Badge>
        {/if}
      </div>
    </div>

    <div class="mt-3 banner">
      <Info class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <div class="flex flex-col gap-0.5 text-[11px]">
        <span>{t('settings.composition.signatureModeNotice')}</span>
        {#if !mailboxId}<span>{t('settings.composition.signatureUploadGlobalHint')}</span>{/if}
      </div>
    </div>

    <ErrorSummary errors={summaryErrors} />
    {#if sigError}
      <div class="banner banner-destructive mt-2" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{sigError}</span></div>
    {/if}

    <div class="mt-3 grid gap-3 lg:grid-cols-2">
      <div class="flex min-w-0 flex-col gap-2">
        <div class="flex items-center justify-between gap-2">
          <span class="label-text">{t('settings.composition.signatureEditorLabel')}</span>
          <div class="flex items-center gap-1.5">
            <Button variant="outline" size="sm" loading={uploading} onclick={() => fileInput?.click()}><ImagePlus class="size-3.5" aria-hidden="true" /> {t('settings.composition.signatureUploadImage')}</Button>
            <input bind:this={fileInput} type="file" class="hidden" accept="image/png,image/jpeg,image/gif,image/webp" onchange={handleFileInput} aria-hidden="true" tabindex="-1" />
          </div>
        </div>
        <div class="overflow-hidden rounded-lg border border-border bg-background">
          <RichEditor
            bind:this={richEditor}
            bind:value={html}
            {imageUrls}
            placeholder={t('settings.composition.signaturePlaceholder')}
            ariaLabel={t('settings.composition.signatureEditorLabel')}
            compact
            onPickImage={handlePickImage}
          />
        </div>
        {#if inlineUploadIds.length > 0}
          <div class="rounded-lg border border-border bg-muted/20 p-2">
            <p class="mb-1 text-[11px] font-medium">{t('settings.composition.signatureInlineAssets')}</p>
            <ul class="flex flex-col gap-1">
              {#each inlineUploadIds as id (id)}
                <li class="flex items-center gap-2 rounded-md border border-border bg-background px-2 py-1 text-[11px]">
                  {#if imageUrls[id]}
                    <img src={imageUrls[id]} alt="" class="size-7 shrink-0 rounded border border-border object-cover" />
                  {:else}
                    <ImageIcon class="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                  {/if}
                  <span class="min-w-0 flex-1 truncate font-mono">{uploadNames[id] || id}</span>
                  <IconButton label={t('settings.composition.signatureRemoveImage', { name: uploadNames[id] || id })} size="sm" onclick={() => removeInline(id)}><X class="size-3.5" aria-hidden="true" /></IconButton>
                </li>
              {/each}
            </ul>
          </div>
        {/if}
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.composition.signatureTextLabel')}</span>
          <Textarea rows={3} bind:value={sigText} placeholder={t('settings.composition.signatureModeNotice')} aria-label={t('settings.composition.signatureTextLabel')} />
        </label>
      </div>

      <div class="flex min-w-0 flex-col gap-2">
        <div class="flex items-center justify-between">
          <span class="label-text">{t('settings.composition.signaturePreview')}</span>
          <Button variant="ghost" size="sm" aria-pressed={showPreview} onclick={() => { showPreview = !showPreview; }}><Eye class="size-3.5" aria-hidden="true" /> {t('settings.composition.signaturePreview')}</Button>
        </div>
        {#if showPreview}
          {#if previewHtml || sigText.trim()}
            <div class="scroll-area min-h-[10rem] rounded-lg border border-border bg-background p-3">
              {#if previewHtml}
                <div class="mail-prose text-[13px]" data-signature-preview>{@html previewHtml}</div>
              {:else}
                <pre class="whitespace-pre-wrap break-words font-sans text-[13px] leading-relaxed">{sigText}</pre>
              {/if}
            </div>
          {:else}
            <div class="flex min-h-[10rem] flex-col items-center justify-center gap-2 rounded-lg border border-dashed border-border p-4 text-center">
              <Eye class="size-5 text-muted-foreground" aria-hidden="true" />
              <p class="text-xs text-muted-foreground">{t('settings.composition.signaturePreviewEmpty')}</p>
            </div>
          {/if}
        {:else}
          <div class="flex min-h-[10rem] items-center justify-center rounded-lg border border-dashed border-border p-4 text-center text-xs text-muted-foreground">{t('settings.composition.signaturePreview')}</div>
        {/if}
        <p class="text-[10.5px] leading-relaxed text-muted-foreground">{t('settings.composition.signatureHint', { scope: sigScopeLabel })}</p>
      </div>
    </div>

    <div class="mt-3 flex flex-wrap items-center justify-end gap-2 border-t border-border pt-3">
      {#if sigDirty}
        <Button variant="ghost" size="sm" disabled={savingSig} onclick={loadSignature}>{t('settings.discardChanges')}</Button>
      {/if}
      <Button variant="primary" loading={savingSig} disabled={!sigDirty && !savingSig} onclick={saveSignature}>
        {#if !savingSig}<Save class="size-4" aria-hidden="true" />{/if}
        {savingSig ? t('settings.savingSection') : t('settings.composition.signatureSave')}
      </Button>
    </div>
  </section>
</div>
