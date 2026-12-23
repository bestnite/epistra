<script lang="ts">
  import { onDestroy } from 'svelte';
  import { ApiError, api } from '$lib/api';
  import { currentLocale, localizeError, t } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { CircleAlert, LoaderCircle, PencilLine, Sparkles } from '@lucide/svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import DropdownMenu, { type MenuItem } from '$lib/components/ui/DropdownMenu.svelte';
  import Textarea from '$lib/components/ui/Textarea.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';

  interface PolishTarget {
    key: string;
    text: string;
    scope: 'selection' | 'body';
    skipped: boolean;
  }

  type PolishTargetResult =
    | (PolishTarget & { ok: true })
    | { ok: false; reason: 'empty' | 'unsupported' | 'too_long' };

  type Stage = 'input' | 'loading' | 'writePreview' | 'polishPreview' | 'error';

  let {
    disabled = false,
    getWriteContext,
    getPolishTarget,
    applyPolish,
    insertWrite,
    replaceWrite
  }: {
    disabled?: boolean;
    getWriteContext: () => { subject: string; quote: string };
    getPolishTarget: () => PolishTargetResult;
    applyPolish: (key: string, text: string) => 'ok' | 'changed' | 'unsupported';
    insertWrite: (text: string) => void;
    replaceWrite: (text: string) => void;
  } = $props();

  let open = $state(false);
  let action = $state<'write' | 'polish'>('write');
  let stage = $state<Stage>('input');
  let instruction = $state('');
  let inputError = $state('');
  let preview = $state('');
  let errorText = $state('');
  let target = $state<PolishTarget | null>(null);
  let lastWrite = $state<{ subject: string; instruction: string; quote: string } | null>(null);
  let requestSeq = 0;
  let controller: AbortController | null = null;
  let destroyed = false;

  const menuItems = $derived<MenuItem[]>([
    {
      label: t('compose.ai.writeAction'),
      hint: t('compose.ai.writeActionHint'),
      icon: PencilLine,
      disabled: disabled,
      onSelect: openWrite
    },
    {
      label: t('compose.ai.polishAction'),
      hint: t('compose.ai.polishActionHint'),
      icon: Sparkles,
      disabled: disabled,
      onSelect: startPolish
    }
  ]);

  const dialogTitle = $derived.by(() => {
    switch (stage) {
      case 'input':
        return t('compose.ai.writeTitle');
      case 'loading':
        return action === 'write' ? t('compose.ai.loadingTitleWrite') : t('compose.ai.loadingTitlePolish');
      case 'writePreview':
        return t('compose.ai.writePreviewTitle');
      case 'polishPreview':
        return t('compose.ai.polishPreviewTitle');
      default:
        return t('compose.ai.errorTitle');
    }
  });

  const dialogDescription = $derived.by(() => {
    switch (stage) {
      case 'input':
        return t('compose.ai.writeDesc');
      case 'loading':
        return action === 'write' ? t('compose.ai.loadingWrite') : t('compose.ai.loadingPolish');
      case 'writePreview':
        return t('compose.ai.writePreviewDesc');
      case 'polishPreview':
        return target?.scope === 'selection' ? t('compose.ai.polishPreviewSelection') : t('compose.ai.polishPreviewBody');
      default:
        return '';
    }
  });

  const canRetry = $derived(action === 'write' ? Boolean(lastWrite) : Boolean(target));

  onDestroy(() => {
    destroyed = true;
    abortRequest();
  });

  function abortRequest() {
    requestSeq += 1;
    if (controller) {
      controller.abort();
      controller = null;
    }
  }

  function closeDialog() {
    abortRequest();
    open = false;
  }

  function onOpenChange(next: boolean) {
    if (!next) {
      abortRequest();
      controller = null;
    }
  }

  function localizeComposeAIError(err: unknown): string {
    if (err instanceof ApiError) {
      switch ((err.title || '').toLowerCase()) {
        case 'ai_not_configured':
          return t('compose.ai.error.notConfigured');
        case 'ai_config_invalid':
          return t('compose.ai.error.configInvalid');
        case 'ai_timeout':
          return t('compose.ai.error.timeout');
        case 'ai_upstream':
          return t('compose.ai.error.upstream');
        case 'ai_invalid_response':
          return t('compose.ai.error.invalidResponse');
        case 'ai_unavailable':
          return t('compose.ai.error.unavailable');
        case 'validation_failed':
          return t('compose.ai.error.validation');
        default:
          break;
      }
    }
    return localizeError(err);
  }

  function openWrite() {
    if (disabled) return;
    abortRequest();
    action = 'write';
    stage = 'input';
    instruction = '';
    inputError = '';
    errorText = '';
    preview = '';
    target = null;
    lastWrite = null;
    open = true;
  }

  function submitWrite() {
    if (disabled) return;
    const context = getWriteContext();
    const trimmedInstruction = instruction.trim();
    if (!context.subject.trim() && !trimmedInstruction) {
      inputError = t('compose.ai.error.needSubjectOrInstruction');
      return;
    }
    if (Array.from(trimmedInstruction).length > 4000) {
      inputError = t('compose.ai.error.instructionTooLong');
      return;
    }
    inputError = '';
    void requestWrite(context.subject, trimmedInstruction, context.quote);
  }

  async function requestWrite(subject: string, requested: string, quote: string) {
    abortRequest();
    lastWrite = { subject, instruction: requested, quote };
    action = 'write';
    inputError = '';
    errorText = '';
    preview = '';
    stage = 'loading';
    const seq = requestSeq;
    const ctrl = new AbortController();
    controller = ctrl;
    try {
      const res = await api.ai.composeWrite({
        subject,
        instruction: requested,
        quote,
        uiLocale: currentLocale()
      }, ctrl.signal);
      if (destroyed || seq !== requestSeq || ctrl.signal.aborted) return;
      controller = null;
      const text = (res?.text || '').trim();
      if (!text) {
        errorText = t('compose.ai.error.invalidResponse');
        stage = 'error';
        return;
      }
      preview = text;
      stage = 'writePreview';
    } catch (err) {
      if (destroyed || seq !== requestSeq || ctrl.signal.aborted) return;
      controller = null;
      errorText = localizeComposeAIError(err);
      stage = 'error';
    }
  }

  function startPolish() {
    if (disabled) return;
    const result = getPolishTarget();
    if (!result.ok) {
      const key = result.reason === 'too_long'
        ? 'compose.ai.error.tooLong'
        : result.reason === 'unsupported'
          ? 'compose.ai.error.unsupported'
          : 'compose.ai.error.empty';
      app.toast({ title: t(key) });
      return;
    }
    abortRequest();
    action = 'polish';
    target = { key: result.key, text: result.text, scope: result.scope, skipped: result.skipped };
    instruction = '';
    inputError = '';
    errorText = '';
    preview = '';
    open = true;
    void requestPolish(target);
  }

  async function requestPolish(snapshot: PolishTarget) {
    abortRequest();
    action = 'polish';
    target = snapshot;
    errorText = '';
    preview = '';
    stage = 'loading';
    const seq = requestSeq;
    const ctrl = new AbortController();
    controller = ctrl;
    try {
      const res = await api.ai.composePolish({
        text: snapshot.text,
        uiLocale: currentLocale()
      }, ctrl.signal);
      if (destroyed || seq !== requestSeq || ctrl.signal.aborted) return;
      controller = null;
      const text = (res?.text || '').trim();
      if (!text) {
        errorText = t('compose.ai.error.invalidResponse');
        stage = 'error';
        return;
      }
      if (text === snapshot.text) {
        open = false;
        app.toast({ title: t('compose.ai.noChanges') });
        return;
      }
      preview = text;
      stage = 'polishPreview';
    } catch (err) {
      if (destroyed || seq !== requestSeq || ctrl.signal.aborted) return;
      controller = null;
      errorText = localizeComposeAIError(err);
      stage = 'error';
    }
  }

  function retry() {
    if (action === 'write' && lastWrite) {
      void requestWrite(lastWrite.subject, lastWrite.instruction, lastWrite.quote);
    } else if (action === 'polish' && target) {
      void requestPolish(target);
    }
  }

  function applyWrite(mode: 'insert' | 'replace') {
    if (!preview) return;
    try {
      if (mode === 'insert') insertWrite(preview);
      else replaceWrite(preview);
      closeDialog();
      app.toast({ title: t('compose.ai.applied'), variant: 'success' });
    } catch {
      errorText = t('compose.ai.error.apply');
      stage = 'error';
    }
  }

  function applyPolished() {
    if (!target || !preview) return;
    const result = applyPolish(target.key, preview);
    if (result === 'ok') {
      closeDialog();
      app.toast({ title: t('compose.ai.applied'), variant: 'success' });
    } else if (result === 'changed') {
      errorText = t('compose.ai.error.changed');
      stage = 'error';
    } else {
      errorText = t('compose.ai.error.unsupportedResult');
      stage = 'error';
    }
  }
</script>

<div class="flex flex-wrap items-center gap-2 border-b border-border px-3 py-2">
  <DropdownMenu items={menuItems} triggerLabel={t('compose.ai.menu')} triggerClass="inline-flex h-7 items-center gap-1.5 rounded-md border border-border bg-background px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-muted disabled:cursor-not-allowed disabled:opacity-50">
    {#snippet trigger()}
      <Sparkles class="size-3.5" aria-hidden="true" />
      <span>{t('compose.ai.menu')}</span>
    {/snippet}
  </DropdownMenu>
  <span class="text-xs text-muted-foreground">{t('compose.ai.toolbarHint')}</span>
</div>

<Dialog bind:open title={dialogTitle} description={dialogDescription} size="lg" closeOnOutsideClick={false} onOpenChange={onOpenChange}>
  {#if stage === 'input'}
    <div class="flex flex-col gap-3">
      {#if inputError}
        <Banner variant="destructive"><span class="flex-1">{inputError}</span></Banner>
      {/if}
      <label class="label-text" for="compose-ai-instruction">{t('compose.ai.instructionLabel')}</label>
      <Textarea
        id="compose-ai-instruction"
        rows={4}
        maxlength={4000}
        bind:value={instruction}
        placeholder={t('compose.ai.instructionPlaceholder')}
        aria-label={t('compose.ai.instructionLabel')}
      />
      <p class="hint-text">{t('compose.ai.writeDataHint')}</p>
      <div class="flex flex-wrap justify-end gap-2">
        <Button variant="ghost" onclick={closeDialog}>{t('common.cancel')}</Button>
        <Button variant="primary" onclick={submitWrite}><Sparkles class="size-3.5" aria-hidden="true" /> {t('compose.ai.generate')}</Button>
      </div>
    </div>
  {:else if stage === 'loading'}
    <div class="flex flex-col gap-4">
      <div class="flex items-center gap-2 text-sm text-muted-foreground" role="status">
        <LoaderCircle class="size-4 animate-spin" aria-hidden="true" />
        <span>{action === 'write' ? t('compose.ai.loadingWrite') : t('compose.ai.loadingPolish')}</span>
      </div>
      <div class="flex justify-end">
        <Button variant="ghost" onclick={closeDialog}>{t('common.cancel')}</Button>
      </div>
    </div>
  {:else if stage === 'writePreview'}
    <div class="flex flex-col gap-3">
      <Textarea value={preview} rows={12} readonly aria-label={t('compose.ai.writePreviewTitle')} />
      <p class="hint-text">{t('compose.ai.writeApplyHint')}</p>
      <div class="flex flex-wrap justify-end gap-2">
        <Button variant="ghost" onclick={closeDialog}>{t('common.cancel')}</Button>
        <Button variant="outline" onclick={() => applyWrite('insert')}>{t('compose.ai.insertBody')}</Button>
        <Button variant="primary" onclick={() => applyWrite('replace')}>{t('compose.ai.replaceBody')}</Button>
      </div>
    </div>
  {:else if stage === 'polishPreview'}
    <div class="flex flex-col gap-3">
      {#if target?.skipped}
        <Banner variant="warning"><span class="flex-1">{t('compose.ai.polishSkippedHint')}</span></Banner>
      {/if}
      <div class="grid gap-3 md:grid-cols-2">
        <div class="flex min-w-0 flex-col gap-1">
          <p class="label-text">{t('compose.ai.original')}</p>
          <Textarea value={target?.text || ''} rows={11} readonly aria-label={t('compose.ai.original')} className="font-mono text-xs" />
        </div>
        <div class="flex min-w-0 flex-col gap-1">
          <p class="label-text">{t('compose.ai.corrected')}</p>
          <Textarea value={preview} rows={11} readonly aria-label={t('compose.ai.corrected')} className="font-mono text-xs" />
        </div>
      </div>
      <div class="flex flex-wrap justify-end gap-2">
        <Button variant="ghost" onclick={closeDialog}>{t('common.cancel')}</Button>
        <Button variant="primary" onclick={applyPolished}>{t('compose.ai.applyChanges')}</Button>
      </div>
    </div>
  {:else}
    <div class="flex flex-col gap-4">
      <Banner variant="destructive">
        {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
        <span class="flex-1">{errorText}</span>
      </Banner>
      <div class="flex flex-wrap justify-end gap-2">
        <Button variant="ghost" onclick={closeDialog}>{t('common.close')}</Button>
        {#if canRetry}
          <Button variant="outline" onclick={retry}>{t('common.retry')}</Button>
        {/if}
      </div>
    </div>
  {/if}
</Dialog>
