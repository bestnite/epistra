<script lang="ts">
  import { onMount } from 'svelte';
  import { ApiError, api, type AIConfig, type AIConfigInput } from '$lib/api';
  import { SUPPORTED_LOCALES, t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Textarea from '$lib/components/ui/Textarea.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import FormField from '$lib/components/FormField.svelte';
  import ErrorSummary, { type SummaryError } from '$lib/components/ui/ErrorSummary.svelte';
  import { Sparkles } from '@lucide/svelte';

  let { dirty = $bindable(false) }: { dirty?: boolean } = $props();

  let config = $state<AIConfig | null>(null);
  let loading = $state(true);
  let loadError = $state('');
  let loaded = $state(false);

  let baseUrl = $state('');
  let model = $state('');
  let summaryLanguage = $state('zh-CN');
  let systemPrompt = $state('');
  let apiKey = $state('');
  let clearKey = $state(false);
  let baseline = $state({ baseUrl: '', model: '', summaryLanguage: 'zh-CN', systemPrompt: '' });

  let saving = $state(false);
  let saveError = $state('');
  let fieldErrors = $state<Record<string, string>>({});

  const languageOptions = $derived(
    SUPPORTED_LOCALES.map((code) => ({ value: code, label: t(`option.${code}`) }))
  );
  const keyHint = $derived(
    config?.apiKeyConfigured ? t('settings.ai.apiKey.configured') : t('settings.ai.apiKey.notConfigured')
  );
  const keyPlaceholder = $derived(
    config?.apiKeyConfigured ? t('settings.ai.apiKey.placeholderStored') : t('settings.ai.apiKey.placeholderNew')
  );

  $effect(() => {
    const storedKey = config?.apiKeyConfigured === true;
    dirty = loaded && (
      baseUrl !== baseline.baseUrl ||
      model !== baseline.model ||
      summaryLanguage !== baseline.summaryLanguage ||
      systemPrompt !== baseline.systemPrompt ||
      apiKey.trim() !== '' ||
      (clearKey && storedKey)
    );
  });

  onMount(() => {
    void loadConfig();
  });

  function applyLoaded(res: AIConfig) {
    config = res;
    baseUrl = res.baseUrl || '';
    model = res.model || '';
    summaryLanguage = res.summaryLanguage || 'zh-CN';
    systemPrompt = res.systemPrompt || '';
    baseline = { baseUrl, model, summaryLanguage, systemPrompt };
    apiKey = '';
    clearKey = false;
    loaded = true;
  }

  async function loadConfig() {
    loading = true;
    loadError = '';
    saveError = '';
    fieldErrors = {};
    try {
      const res = await api.ai.getConfig();
      applyLoaded(res);
      dirty = false;
    } catch (err) {
      loadError = t('settings.ai.loadFailed', { reason: localizeError(err) });
    } finally {
      loading = false;
    }
  }

  function fieldLabel(field: string): string {
    switch (field) {
      case 'baseUrl': return t('settings.ai.baseUrl.label');
      case 'model': return t('settings.ai.model.label');
      case 'summaryLanguage': return t('settings.ai.language.label');
      case 'systemPrompt': return t('settings.ai.systemPrompt.label');
      case 'apiKey': return t('settings.ai.apiKey.label');
      default: return field;
    }
  }

  const summaryErrors = $derived<SummaryError[]>(
    Object.entries(fieldErrors).map(([field, message]) => ({
      field,
      label: fieldLabel(field),
      message
    }))
  );

  async function save() {
    if (saving || !dirty) return;
    saving = true;
    fieldErrors = {};
    saveError = '';
    const input: AIConfigInput = {
      baseUrl: baseUrl.trim(),
      model: model.trim(),
      summaryLanguage,
      systemPrompt: systemPrompt.trim()
    };
    const nextKey = apiKey.trim();
    if (nextKey) input.apiKey = nextKey;
    else if (clearKey && config?.apiKeyConfigured) input.clearApiKey = true;
    try {
      const res = await api.ai.putConfig(input);
      config = res;
      baseUrl = res.baseUrl || '';
      model = res.model || '';
      summaryLanguage = res.summaryLanguage || 'zh-CN';
      systemPrompt = res.systemPrompt || '';
      baseline = { baseUrl, model, summaryLanguage, systemPrompt };
      apiKey = '';
      clearKey = false;
      dirty = false;
      app.toast({ title: t('settings.ai.saved'), variant: 'success' });
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        const fields = err.fieldErrors();
        const known: Record<string, string> = {};
        const unknown: string[] = [];
        for (const [field, message] of Object.entries(fields)) {
          if (field === 'baseUrl' || field === 'model' || field === 'summaryLanguage' || field === 'systemPrompt' || field === 'apiKey') {
            known[field] = message;
          } else {
            unknown.push(message);
          }
        }
        fieldErrors = known;
        saveError = unknown.length ? unknown.join(' ') : localizeApiErrorWithCode(err);
      } else {
        saveError = localizeError(err);
      }
    } finally {
      saving = false;
    }
  }
</script>

{#if loading}
  <div class="flex flex-col gap-3">
    <Skeleton className="h-24 w-full" />
    <Skeleton className="h-24 w-full" />
  </div>
{:else if loadError}
  <Banner variant="destructive">
    {#snippet actions()}<Button variant="outline" size="sm" onclick={() => { void loadConfig(); }}>{t('common.retry')}</Button>{/snippet}
    <span class="flex-1">{loadError}</span>
  </Banner>
{:else if config}
  <div class="flex flex-col gap-4">
    <section class="panel">
      <h2 class="flex items-center gap-1.5 text-sm font-semibold">
        <Sparkles class="size-4" aria-hidden="true" /> {t('settings.ai.providerTitle')}
        <HintTip text={t('settings.ai.providerHint')} ariaLabel={t('common.helpLabel', { label: t('settings.ai.providerTitle') })} />
      </h2>

      <ErrorSummary errors={summaryErrors} />
      {#if saveError}
        <Banner variant="destructive" className="mt-2"><span class="flex-1">{saveError}</span></Banner>
      {/if}

      <form class="mt-3 flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void save(); }}>
        <FormField
          label={t('settings.ai.baseUrl.label')}
          id="field-baseUrl"
          hint={t('settings.ai.baseUrl.hint')}
          error={fieldErrors.baseUrl || ''}
        >
          <Input
            id="field-baseUrl"
            bind:value={baseUrl}
            placeholder={t('settings.ai.baseUrl.placeholder')}
            invalid={Boolean(fieldErrors.baseUrl)}
            autocomplete="url"
            spellcheck="false"
          />
        </FormField>

        <FormField
          label={t('settings.ai.model.label')}
          id="field-model"
          error={fieldErrors.model || ''}
        >
          <Input
            id="field-model"
            bind:value={model}
            placeholder={t('settings.ai.model.placeholder')}
            invalid={Boolean(fieldErrors.model)}
            autocomplete="off"
            spellcheck="false"
          />
        </FormField>

        <FormField
          label={t('settings.ai.apiKey.label')}
          id="field-apiKey"
          hint={keyHint}
          error={fieldErrors.apiKey || ''}
        >
          <Input
            id="field-apiKey"
            type="password"
            bind:value={apiKey}
            placeholder={keyPlaceholder}
            invalid={Boolean(fieldErrors.apiKey)}
            autocomplete="new-password"
            spellcheck="false"
            disabled={clearKey}
            oninput={() => { if (clearKey) clearKey = false; }}
          />
          {#if config.apiKeyConfigured}
            <label class="mt-1 flex items-center gap-2 text-xs">
              <Checkbox
                checked={clearKey}
                onCheckedChange={(checked) => {
                  clearKey = checked;
                  if (checked) apiKey = '';
                }}
                ariaLabel={t('settings.ai.apiKey.clear')}
              />
              <span>{t('settings.ai.apiKey.clear')}</span>
            </label>
            {#if clearKey}
              <p class="hint-text">{t('settings.ai.apiKey.clearHint')}</p>
            {/if}
          {/if}
        </FormField>

        <FormField
          label={t('settings.ai.language.label')}
          id="field-summaryLanguage"
          hint={t('settings.ai.language.hint')}
          error={fieldErrors.summaryLanguage || ''}
        >
          <Select
            id="field-summaryLanguage"
            value={summaryLanguage}
            options={languageOptions}
            ariaLabel={t('settings.ai.language.label')}
            onValueChange={(v) => { summaryLanguage = v; }}
          />
        </FormField>

        <FormField
          label={t('settings.ai.systemPrompt.label')}
          id="field-systemPrompt"
          hint={t('settings.ai.systemPrompt.hint')}
          error={fieldErrors.systemPrompt || ''}
        >
          <Textarea
            id="field-systemPrompt"
            rows={7}
            bind:value={systemPrompt}
            invalid={Boolean(fieldErrors.systemPrompt)}
            spellcheck="false"
            className="font-mono text-xs"
            aria-label={t('settings.ai.systemPrompt.label')}
          />
        </FormField>

        <div class="flex justify-end border-t border-border pt-3">
          <Button variant="primary" type="submit" loading={saving} disabled={!dirty || saving}>
            {saving ? t('common.saving') : t('common.save')}
          </Button>
        </div>
      </form>
    </section>
  </div>
{/if}
