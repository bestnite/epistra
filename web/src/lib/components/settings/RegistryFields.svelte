<script lang="ts">
  import { ApiError, api, type SettingDefinition, type SettingsResponse } from '$lib/api';
  import {
    t, localizeApiErrorWithCode, localizeError, hasKey, settingLabel, settingDescription, enumLabel,
    settingUnit, sourceLabel
  } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { cn } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Switch from '$lib/components/ui/Switch.svelte';
  import ErrorSummary, { type SummaryError } from '$lib/components/ui/ErrorSummary.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import { RotateCcw, Save, ChevronDown, ChevronRight, Globe, TriangleAlert } from '@lucide/svelte';

  let {
    keys,
    response,
    mailboxId = '',
    dirty = $bindable(false),
    onSaved,
    mailboxes = []
  }: {
    keys: string[];
    response: SettingsResponse;
    mailboxId?: string;
    dirty?: boolean;
    onSaved: (resp: SettingsResponse) => void;
    mailboxes?: { id: string; name: string; email: string }[];
  } = $props();

  let edits = $state<Record<string, unknown>>({});
  let clientErrors = $state<Record<string, string>>({});
  let serverFieldErrors = $state<Record<string, string>>({});
  let saveError = $state('');
  let saving = $state(false);
  let stale = $state(false);
  let resetting = $state(false);
  let showAdvanced = $state(false);
  let resetAllOpen = $state(false);
  let resettingAll = $state(false);

  const isMailboxScope = $derived(Boolean(mailboxId));

  const defs = $derived.by(() => {
    const byKey = new Map(response.definitions.map((d) => [d.key, d]));
    return keys.map((k) => byKey.get(k)).filter((d): d is SettingDefinition => Boolean(d));
  });
  const visibleDefs = $derived(defs.filter((d) => showAdvanced || !d.advanced));
  const hasAdvanced = $derived(defs.some((d) => d.advanced));
  const anyOverrides = $derived(defs.some((d) => {
    const item = response.snapshot?.items?.[d.key];
    return isMailboxScope ? item?.mailbox !== undefined && item?.mailbox !== null : item?.global !== undefined && item?.global !== null;
  }));
  const pendingCount = $derived(Object.keys(edits).filter((k) => changed(k)).length);

  $effect(() => {
    dirty = pendingCount > 0;
  });

  function readOnlyDefinition(def: SettingDefinition): boolean {
    if (isMailboxScope) return !(def.scopes || []).includes('mailbox');
    return !(def.scopes || []).includes('global');
  }

  function effectiveValue(key: string): unknown {
    const item = response.snapshot?.items?.[key];
    if (item) {
      if (isMailboxScope && item.mailbox !== undefined && item.mailbox !== null) return item.mailbox;
      if (!isMailboxScope && item.global !== undefined && item.global !== null) return item.global;
      if (item.value !== undefined) return item.value;
    }
    const def = response.definitions.find((d) => d.key === key);
    return def?.default;
  }

  function displayValue(key: string): unknown {
    return Object.prototype.hasOwnProperty.call(edits, key) ? edits[key] : effectiveValue(key);
  }

  function changed(key: string): boolean {
    if (!Object.prototype.hasOwnProperty.call(edits, key)) return false;
    return edits[key] !== effectiveValue(key);
  }

  function setEdit(key: string, value: unknown) {
    edits = { ...edits, [key]: value };
    if (clientErrors[key]) {
      const next = { ...clientErrors };
      delete next[key];
      clientErrors = next;
    }
    saveError = '';
    stale = false;
  }

  function clearEdit(key: string) {
    const next = { ...edits };
    delete next[key];
    edits = next;
    const errs = { ...clientErrors };
    delete errs[key];
    clientErrors = errs;
  }

  function optionLabel(key: string, value: string): string {
    const mapped = enumLabel(key, value);
    if (mapped !== value) return mapped;
    const k = `option.${value}`;
    return hasKey(k) ? t(k) : value;
  }

  function selectOptions(def: SettingDefinition): { value: string; label: string }[] {
    const values = def.enum && def.enum.length ? def.enum : [];
    if (def.key === 'compose.defaultMailboxId') {
      return [{ value: '', label: t('settings.composition.defaultMailboxNone') }, ...mailboxes.map((m) => ({ value: m.id, label: `${m.name} · ${m.email}` }))];
    }
    return values.map((v) => ({ value: v, label: optionLabel(def.key, v) }));
  }

  function validate(): Record<string, string> {
    const errs: Record<string, string> = {};
    for (const def of defs) {
      if (!changed(def.key)) continue;
      const v = edits[def.key];
      if (def.kind === 'int') {
        const n = typeof v === 'number' ? v : Number(v);
        if (v === '' || v === null || v === undefined || !Number.isInteger(n)) {
          errs[def.key] = t('settings.invalidNumber', { min: def.min ?? 0, max: def.max ?? 999999 });
        } else if ((def.min !== undefined && n < def.min) || (def.max !== undefined && n > def.max)) {
          errs[def.key] = t('settings.range', { min: def.min, max: def.max, unit: def.unit || '' });
        }
      } else if (def.kind === 'bool') {
        if (typeof v !== 'boolean') errs[def.key] = t('settings.invalidValue');
      } else if (def.kind === 'string') {
        if (typeof v !== 'string') errs[def.key] = t('settings.invalidValue');
        else if (def.enum?.length && !def.enum.includes(v)) errs[def.key] = t('settings.invalidValue');
      }
    }
    return errs;
  }

  const summaryErrors = $derived.by<SummaryError[]>(() => {
    const map: Record<string, string> = { ...clientErrors, ...serverFieldErrors };
    return Object.entries(map).map(([key, message]) => ({
      field: `setting-${key}`,
      label: settingLabel(key, response.definitions.find((d) => d.key === key)?.labelKey),
      message
    }));
  });

  async function save() {
    if (saving) return;
    saveError = '';
    stale = false;
    const errs = validate();
    clientErrors = errs;
    if (Object.keys(errs).length > 0) return;
    serverFieldErrors = {};
    const values: Record<string, unknown> = {};
    for (const def of defs) {
      if (!changed(def.key)) continue;
      if (readOnlyDefinition(def)) continue;
      const v = edits[def.key];
      values[def.key] = def.kind === 'int' ? Number(v) : v;
    }
    if (Object.keys(values).length === 0) return;
    saving = true;
    try {
      const mailScope = isMailboxScope;
      const resp = await api.settings.put({
        scope: mailScope ? 'mailbox' : 'global',
        ownerId: mailScope ? mailboxId : 'global',
        mailboxId: mailScope ? mailboxId : undefined,
        values
      });
      edits = {};
      serverFieldErrors = {};
      clientErrors = {};
      onSaved(resp);
      app.toast({ title: t('settings.savedSection'), variant: 'success' });
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        const fields = err.fieldErrors();
        serverFieldErrors = fields;
        saveError = localizeApiErrorWithCode(err);
      } else if (err instanceof ApiError && err.status === 409) {
        stale = true;
        saveError = t('settings.staleReload');
      } else {
        saveError = localizeError(err);
      }
    } finally {
      saving = false;
    }
  }

  async function reloadSettings() {
    try {
      const resp = await api.settings.get(isMailboxScope ? mailboxId : undefined);
      edits = {};
      serverFieldErrors = {};
      clientErrors = {};
      stale = false;
      saveError = '';
      onSaved(resp);
    } catch (err) {
      saveError = localizeError(err);
    }
  }

  async function resetOne(key: string) {
    if (resetting) return;
    resetting = true;
    saveError = '';
    try {
      const resp = await api.settings.deleteOverride(isMailboxScope ? 'mailbox' : 'global', isMailboxScope ? mailboxId : 'global', key);
      clearEdit(key);
      onSaved(resp);
      app.toast({ title: t('common.done'), variant: 'success', duration: 1600 });
    } catch (err) {
      saveError = localizeError(err);
    } finally {
      resetting = false;
    }
  }

  async function resetAllOverrides() {
    if (resettingAll) return;
    resettingAll = true;
    saveError = '';
    try {
      const keysToReset = defs.filter((d) => {
        const item = response.snapshot?.items?.[d.key];
        return isMailboxScope ? item?.mailbox !== undefined && item?.mailbox !== null : item?.global !== undefined && item?.global !== null;
      }).map((d) => d.key);
      const resp = await api.settings.reset({ scope: isMailboxScope ? 'mailbox' : 'global', ownerId: isMailboxScope ? mailboxId : 'global', keys: keysToReset });
      edits = {};
      clientErrors = {};
      serverFieldErrors = {};
      resetAllOpen = false;
      onSaved(resp);
      app.toast({ title: t('settings.resetDone'), variant: 'success' });
    } catch (err) {
      resetAllOpen = false;
      saveError = localizeError(err);
    } finally {
      resettingAll = false;
    }
  }

  function itemFor(key: string) {
    return response.snapshot?.items?.[key];
  }
</script>

<div class="flex flex-col gap-3">
  <ErrorSummary title={t('settings.errorSummaryTitle')} errors={summaryErrors} />
  {#if saveError}
    <div class="banner banner-destructive" role="alert">
      <TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <span class="min-w-0 flex-1">{saveError}</span>
      {#if stale}<Button variant="outline" size="sm" onclick={reloadSettings}>{t('settings.staleReload')}</Button>{/if}
    </div>
  {/if}
  {#if isMailboxScope}
    <div class="banner">
      <Globe class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <span>{t('settings.scopeInheritHint')} {t('settings.mailboxOverridesHint')}</span>
    </div>
  {/if}

  <div class="panel divide-y divide-border p-0">
    {#each visibleDefs as def (def.key)}
      {@const item = itemFor(def.key)}
      {@const ro = readOnlyDefinition(def)}
      {@const source = item?.source || 'default'}
      {@const value = displayValue(def.key)}
      {@const overridden = isMailboxScope ? item?.mailbox !== undefined && item?.mailbox !== null : item?.global !== undefined && item?.global !== null}
      {@const error = clientErrors[def.key] || serverFieldErrors[def.key] || ''}
      <div class="settings-row" id={`setting-${def.key}`} data-setting-key={def.key}>
        <div class="min-w-0 flex-1">
          <div class="flex flex-wrap items-center gap-1.5">
            <label class="text-[13px] font-medium" for={`field-${def.key}`}>{settingLabel(def.key, def.labelKey)}</label>
            <span class={cn('badge text-[10px]', source === 'mailbox' ? 'badge-primary' : overridden ? 'badge-secondary' : 'badge-outline')}>
              {sourceLabel(source)}
            </span>
            {#if ro}<span class="badge badge-outline text-[10px]">{t('settings.globalOnly')}</span>{/if}
            {#if def.activation === 'reload'}<span class="badge badge-warning text-[10px]">{t('settings.requiresReload')}</span>{/if}
          </div>
          {#if settingDescription(def.key, def.descriptionKey)}
            <p class="mt-0.5 text-xs leading-relaxed text-muted-foreground">{settingDescription(def.key, def.descriptionKey)}</p>
          {/if}
          <p class="mt-0.5 text-[10.5px] text-muted-foreground/90">
            {t('settings.defaultValue')}: <span class="font-mono">{def.kind === 'bool' ? (def.default ? t('settings.valueOn') : t('settings.valueOff')) : String(def.default ?? '—')}</span>
            {#if overridden && !ro}
              · <button type="button" class="underline underline-offset-2 hover:text-foreground" disabled={resetting} onclick={() => resetOne(def.key)}>{isMailboxScope ? t('settings.resetOverride') : t('settings.resetOverride')}</button>
            {/if}
          </p>
          {#if error}<p class="field-error mt-1" role="alert">{error}</p>{/if}
        </div>
        <div class="flex w-full shrink-0 items-center gap-2 sm:w-[16rem] sm:justify-end">
          {#if ro}
            <span class="text-xs text-muted-foreground">{t('settings.globalOnly')} · {sourceLabel(source)}</span>
          {:else}
            {#if def.kind === 'bool'}
              <div class="flex items-center gap-2">
                <span class="text-xs text-muted-foreground">{value ? t('settings.valueOn') : t('settings.valueOff')}</span>
                <Switch
                  id={`field-${def.key}`}
                  checked={Boolean(value)}
                  ariaLabel={settingLabel(def.key, def.labelKey)}
                  onCheckedChange={(v) => setEdit(def.key, v)}
                />
              </div>
            {:else if def.kind === 'int'}
              <div class="flex w-full items-center gap-1.5 sm:max-w-[13rem]">
                <Input
                  id={`field-${def.key}`}
                  name={def.key}
                  type="number"
                  className="w-full text-right tabular-nums"
                  value={value === undefined || value === null ? '' : String(value)}
                  min={def.min}
                  max={def.max}
                  step={1}
                  invalid={Boolean(error)}
                  aria-label={settingLabel(def.key, def.labelKey)}
                  oninput={(e) => {
                    const raw = e.currentTarget.value;
                    setEdit(def.key, raw === '' ? '' : Number(raw));
                  }}
                />
                {#if def.unit}<span class="shrink-0 text-[11px] text-muted-foreground">{settingUnit(def.unit)}</span>{/if}
              </div>
            {:else if def.enum && def.enum.length > 0 || def.key === 'compose.defaultMailboxId'}
              <Select
                id={`field-${def.key}`}
                className="w-full"
                value={value === undefined || value === null ? '' : String(value)}
                options={selectOptions(def)}
                ariaLabel={settingLabel(def.key, def.labelKey)}
                onValueChange={(v) => setEdit(def.key, v)}
              />
            {:else}
              <Input
                id={`field-${def.key}`}
                name={def.key}
                className="w-full"
                value={value === undefined || value === null ? '' : String(value)}
                placeholder={def.key === 'appearance.timeZone' ? t('settings.appearance.timeZonePlaceholder') : ''}
                invalid={Boolean(error)}
                aria-label={settingLabel(def.key, def.labelKey)}
                oninput={(e) => setEdit(def.key, e.currentTarget.value)}
              />
            {/if}
          {/if}
        </div>
      </div>
    {/each}
  </div>

  {#if hasAdvanced}
    <Button variant="ghost" size="sm" className="self-start" aria-expanded={showAdvanced} onclick={() => { showAdvanced = !showAdvanced; }}>
      {#if showAdvanced}<ChevronDown class="size-4" aria-hidden="true" />{:else}<ChevronRight class="size-4" aria-hidden="true" />{/if}
      {showAdvanced ? t('common.hideAdvanced') : t('common.showAdvanced')}
    </Button>
  {/if}

  <div class="flex flex-wrap items-center justify-end gap-2">
    {#if anyOverrides}
      <Button variant="ghost" size="sm" onclick={() => { resetAllOpen = true; }}>{t('settings.resetAll')}</Button>
    {/if}
    {#if pendingCount > 0}
      <Button variant="ghost" size="sm" disabled={saving} onclick={() => { edits = {}; clientErrors = {}; serverFieldErrors = {}; saveError = ''; }}>{t('settings.discardChanges')}</Button>
    {/if}
    <Button variant="primary" loading={saving} disabled={pendingCount === 0} onclick={save}>
      {#if !saving}<Save class="size-4" aria-hidden="true" />{/if}
      {saving ? t('settings.savingSection') : t('settings.saveSection')}
    </Button>
  </div>
  {#if pendingCount > 0}
    <p class="text-right text-[11px] text-warning-fg">{t('settings.unsavedNotice', { count: pendingCount })}</p>
  {/if}
</div>

<AlertDialog
  bind:open={resetAllOpen}
  title={t('settings.resetConfirmTitle')}
  description={t('settings.resetConfirmBody')}
  confirmLabel={t('settings.resetAll')}
  pending={resettingAll}
  destructive
  onConfirm={resetAllOverrides}
/>
