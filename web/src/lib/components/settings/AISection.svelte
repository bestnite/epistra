<script lang="ts">
  import { onMount } from 'svelte';
  import { ApiError, api, type AIConfig, type AIConfigInput } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Textarea from '$lib/components/ui/Textarea.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import SettingsCard from '$lib/components/settings/SettingsCard.svelte';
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

  let provider = $state('openai');
  let baseUrl = $state('');
  let model = $state('');
  let thinking = $state('default');
  let systemPrompt = $state('');
  let composePrompt = $state('');
  let polishPrompt = $state('');
  let apiKey = $state('');
  let clearKey = $state(false);
  let baseline = $state({ provider: 'openai', baseUrl: '', model: '', thinking: 'default', systemPrompt: '', composePrompt: '', polishPrompt: '' });

  let saving = $state(false);
  let saveError = $state('');
  let fieldErrors = $state<Record<string, string>>({});

  const keyHint = $derived(
    config?.apiKeyConfigured ? t('settings.ai.apiKey.configured') : t('settings.ai.apiKey.notConfigured')
  );
  const keyPlaceholder = $derived(
    config?.apiKeyConfigured ? t('settings.ai.apiKey.placeholderStored') : t('settings.ai.apiKey.placeholderNew')
  );
  const providerOptions = $derived([
    { value: 'openai', label: t('settings.ai.protocol.openai') },
    { value: 'anthropic', label: t('settings.ai.protocol.anthropic') }
  ]);
  const thinkingOptions = [
    { value: 'default', label: 'default' },
    { value: 'none', label: 'none' },
    { value: 'low', label: 'low' },
    { value: 'medium', label: 'medium' },
    { value: 'high', label: 'high' },
    { value: 'xhigh', label: 'xhigh' },
    { value: 'max', label: 'max' }
  ];
  const baseUrlHint = $derived(
    provider === 'anthropic' ? t('settings.ai.baseUrl.hintAnthropic') : t('settings.ai.baseUrl.hint')
  );
  const baseUrlPlaceholder = $derived(
    provider === 'anthropic' ? t('settings.ai.baseUrl.placeholderAnthropic') : t('settings.ai.baseUrl.placeholder')
  );
  const modelPlaceholder = $derived(
    provider === 'anthropic' ? t('settings.ai.model.placeholderAnthropic') : t('settings.ai.model.placeholder')
  );

  $effect(() => {
    const storedKey = config?.apiKeyConfigured === true;
    dirty = loaded && (
      provider !== baseline.provider ||
      baseUrl !== baseline.baseUrl ||
      model !== baseline.model ||
      thinking !== baseline.thinking ||
      systemPrompt !== baseline.systemPrompt ||
      composePrompt !== baseline.composePrompt ||
      polishPrompt !== baseline.polishPrompt ||
      apiKey.trim() !== '' ||
      (clearKey && storedKey)
    );
  });

  onMount(() => {
    void loadConfig();
  });

  function applyLoaded(res: AIConfig) {
    config = res;
    provider = res.provider || 'openai';
    baseUrl = res.baseUrl || '';
    model = res.model || '';
    thinking = res.thinking || 'default';
    systemPrompt = res.systemPrompt || '';
    composePrompt = res.composePrompt || '';
    polishPrompt = res.polishPrompt || '';
    baseline = { provider, baseUrl, model, thinking, systemPrompt, composePrompt, polishPrompt };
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
      case 'provider': return t('settings.ai.protocol.label');
      case 'baseUrl': return t('settings.ai.baseUrl.label');
      case 'model': return t('settings.ai.model.label');
      case 'thinking': return t('settings.ai.thinking.label');
      case 'systemPrompt': return t('settings.ai.systemPrompt.label');
      case 'composePrompt': return t('settings.ai.composePrompt.label');
      case 'polishPrompt': return t('settings.ai.polishPrompt.label');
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
      provider: provider === 'anthropic' ? 'anthropic' : 'openai',
      baseUrl: baseUrl.trim(),
      model: model.trim(),
      thinking: thinking as AIConfigInput['thinking'],
      systemPrompt: systemPrompt.trim(),
      composePrompt: composePrompt.trim(),
      polishPrompt: polishPrompt.trim()
    };
    const nextKey = apiKey.trim();
    if (nextKey) input.apiKey = nextKey;
    else if (clearKey && config?.apiKeyConfigured) input.clearApiKey = true;
    try {
      const res = await api.ai.putConfig(input);
      config = res;
      provider = res.provider || 'openai';
      baseUrl = res.baseUrl || '';
      model = res.model || '';
      thinking = res.thinking || 'default';
      systemPrompt = res.systemPrompt || '';
      composePrompt = res.composePrompt || '';
      polishPrompt = res.polishPrompt || '';
      baseline = { provider, baseUrl, model, thinking, systemPrompt, composePrompt, polishPrompt };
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
          if (field === 'provider' || field === 'baseUrl' || field === 'model' || field === 'thinking' || field === 'systemPrompt' || field === 'composePrompt' || field === 'polishPrompt' || field === 'apiKey') {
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
    <SettingsCard id="ai-provider" title={t('settings.ai.providerTitle')} help={t('settings.ai.providerHint')}>
      {#snippet icon()}<Sparkles class="size-4" aria-hidden="true" />{/snippet}

      <ErrorSummary errors={summaryErrors} />
      {#if saveError}
        <Banner variant="destructive" className="mt-2"><span class="flex-1">{saveError}</span></Banner>
      {/if}

      <form id="ai-provider-form" class="mt-3 flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void save(); }}>
        <div class="grid gap-3 sm:grid-cols-2">
          <FormField
            label={t('settings.ai.protocol.label')}
            id="field-provider"
            error={fieldErrors.provider || ''}
          >
            <Select
              id="field-provider"
              value={provider}
              options={providerOptions}
              ariaLabel={t('settings.ai.protocol.label')}
              onValueChange={(value) => { provider = value; }}
            />
          </FormField>

          <FormField
            label={t('settings.ai.thinking.label')}
            id="field-thinking"
            hint={t('settings.ai.thinking.hint')}
            error={fieldErrors.thinking || ''}
          >
            <Select
              id="field-thinking"
              value={thinking}
              options={thinkingOptions}
              ariaLabel={t('settings.ai.thinking.label')}
              onValueChange={(value) => { thinking = value; }}
            />
          </FormField>
        </div>

        <FormField
          label={t('settings.ai.baseUrl.label')}
          id="field-baseUrl"
          hint={baseUrlHint}
          error={fieldErrors.baseUrl || ''}
        >
          <Input
            id="field-baseUrl"
            bind:value={baseUrl}
            placeholder={baseUrlPlaceholder}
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
            placeholder={modelPlaceholder}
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

        <FormField
          label={t('settings.ai.composePrompt.label')}
          id="field-composePrompt"
          hint={t('settings.ai.composePrompt.hint')}
          error={fieldErrors.composePrompt || ''}
        >
          <Textarea
            id="field-composePrompt"
            rows={6}
            bind:value={composePrompt}
            invalid={Boolean(fieldErrors.composePrompt)}
            spellcheck="false"
            className="font-mono text-xs"
            aria-label={t('settings.ai.composePrompt.label')}
          />
        </FormField>

        <FormField
          label={t('settings.ai.polishPrompt.label')}
          id="field-polishPrompt"
          hint={t('settings.ai.polishPrompt.hint')}
          error={fieldErrors.polishPrompt || ''}
        >
          <Textarea
            id="field-polishPrompt"
            rows={6}
            bind:value={polishPrompt}
            invalid={Boolean(fieldErrors.polishPrompt)}
            spellcheck="false"
            className="font-mono text-xs"
            aria-label={t('settings.ai.polishPrompt.label')}
          />
        </FormField>

      </form>
      {#snippet footer()}
        <Button variant="primary" type="submit" form="ai-provider-form" loading={saving} disabled={!dirty || saving}>
          {saving ? t('common.saving') : t('common.save')}
        </Button>
      {/snippet}
    </SettingsCard>
  </div>
{/if}
