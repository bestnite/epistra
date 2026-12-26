<script lang="ts">
  import { ApiError, api, type ResolvedSetting, type SettingDefinition, type SettingsResponse } from '$lib/api';
  import {
    t, localizeApiErrorWithCode, localizeError, hasKey, settingLabel, settingDescription, enumLabel,
    settingUnit
  } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { resources } from '$lib/resources.svelte';
  import { cn, formatMailboxLabel, jsonEqual } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import NumberInput from '$lib/components/ui/NumberInput.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import SearchSelect from '$lib/components/ui/SearchSelect.svelte';
  import Switch from '$lib/components/ui/Switch.svelte';
  import ErrorSummary, { type SummaryError } from '$lib/components/ui/ErrorSummary.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import SettingsCard from '$lib/components/settings/SettingsCard.svelte';
  import { browserTimeZone, timeZoneNames } from '$lib/time-zones';
  import { Save, ChevronDown, ChevronRight, TriangleAlert } from '@lucide/svelte';

  let {
    keys,
    response,
    mailboxId = '',
    dirty = $bindable(false),
    onSaved,
    mailboxes = [],
    title = '',
    help = '',
    id = ''
  }: {
    keys: string[];
    response: SettingsResponse;
    mailboxId?: string;
    dirty?: boolean;
    onSaved: (resp: SettingsResponse) => void | Promise<void>;
    mailboxes?: { id: string; name: string; email: string }[];
    title?: string;
    help?: string;
    id?: string;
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

  function mailboxOverridden(item: ResolvedSetting | undefined): boolean {
    return item?.mailbox !== undefined && item?.mailbox !== null;
  }

  function globalResettable(def: SettingDefinition, item: ResolvedSetting | undefined): boolean {
    if (item?.global === undefined || item?.global === null) return false;
    const defValue = item.default !== undefined ? item.default : def.default;
    return !jsonEqual(item.global, defValue);
  }

  const defs = $derived.by(() => {
    const byKey = new Map(response.definitions.map((d) => [d.key, d]));
    return keys.map((k) => byKey.get(k)).filter((d): d is SettingDefinition => Boolean(d));
  });
  const visibleDefs = $derived(defs.filter((d) => showAdvanced || !d.advanced));
  const hasAdvanced = $derived(defs.some((d) => d.advanced));
  const anyOverrides = $derived(defs.some((d) => {
    const item = response.snapshot?.items?.[d.key];
    return isMailboxScope ? mailboxOverridden(item) : globalResettable(d, item);
  }));
  const resetAllLabel = $derived(isMailboxScope ? t('settings.resetAll') : t('settings.resetDefaultAll'));
  const resetConfirmTitle = $derived(isMailboxScope ? t('settings.resetConfirmTitle') : t('settings.resetDefaultConfirmTitle'));
  const resetConfirmBody = $derived(isMailboxScope ? t('settings.resetConfirmBody') : t('settings.resetDefaultConfirmBody'));
  const pendingCount = $derived(Object.keys(edits).filter((k) => changed(k)).length);
  const localTimeZone = browserTimeZone();
  const baseTimeZones = timeZoneNames();
  const timeZoneOptions = $derived.by(() => {
    const current = String(displayValue('appearance.timeZone') ?? '').trim();
    const zones = current && !baseTimeZones.includes(current)
      ? [...baseTimeZones, current].sort((a, b) => a.localeCompare(b, 'en'))
      : baseTimeZones;
    return [
      { value: '', label: t('settings.appearance.timeZoneLocal', { zone: localTimeZone }) },
      ...zones.map((zone) => ({ value: zone, label: zone }))
    ];
  });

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
      return [{ value: '', label: t('settings.composition.defaultMailboxNone') }, ...mailboxes.map((m) => ({ value: m.id, label: formatMailboxLabel(m.name, m.email) }))];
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
      await onSaved(resp);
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
      const resp = await resources.getSettings(isMailboxScope ? mailboxId : undefined, true);
      edits = {};
      serverFieldErrors = {};
      clientErrors = {};
      stale = false;
      saveError = '';
      await onSaved(resp);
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
      await onSaved(resp);
      app.toast({ title: t(isMailboxScope ? 'settings.resetDone' : 'settings.resetDefaultDone'), variant: 'success', duration: 1600 });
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
        return isMailboxScope ? mailboxOverridden(item) : globalResettable(d, item);
      }).map((d) => d.key);
      const resp = await api.settings.reset({ scope: isMailboxScope ? 'mailbox' : 'global', ownerId: isMailboxScope ? mailboxId : 'global', keys: keysToReset });
      edits = {};
      clientErrors = {};
      serverFieldErrors = {};
      resetAllOpen = false;
      await onSaved(resp);
      app.toast({ title: t(isMailboxScope ? 'settings.resetDone' : 'settings.resetDefaultDone'), variant: 'success' });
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
    <Banner variant="destructive">
      {#snippet icon()}<TriangleAlert class="size-4" aria-hidden="true" />{/snippet}
      {#snippet actions()}{#if stale}<Button variant="outline" size="sm" onclick={reloadSettings}>{t('settings.staleReload')}</Button>{/if}{/snippet}
      <span class="min-w-0 flex-1">{saveError}</span>
    </Banner>
  {/if}

  <SettingsCard {id} {title} {help} bodyClass="p-0">
    {#each visibleDefs as def (def.key)}
      {@const item = itemFor(def.key)}
      {@const ro = readOnlyDefinition(def)}
      {@const value = displayValue(def.key)}
      {@const overridden = isMailboxScope ? mailboxOverridden(item) : globalResettable(def, item)}
      {@const error = clientErrors[def.key] || serverFieldErrors[def.key] || ''}
      <div class="setting-row" id={`setting-${def.key}`} data-setting-key={def.key}>
        <div class="setting-copy">
          <div class="flex flex-wrap items-center gap-1.5">
            <label for={`field-${def.key}`}>{settingLabel(def.key, def.labelKey)}</label>
            {#if settingDescription(def.key, def.descriptionKey)}
              <HintTip
                text={settingDescription(def.key, def.descriptionKey)}
                ariaLabel={t('common.helpLabel', { label: settingLabel(def.key, def.labelKey) })}
              />
            {/if}
            {#if def.activation === 'reload'}<span class="badge badge-warning">{t('settings.requiresReload')}</span>{/if}
            {#if overridden && !ro}
              <button
                type="button"
                class="text-xs text-muted-foreground underline underline-offset-2 hover:text-foreground disabled:opacity-50"
                disabled={resetting}
                onclick={() => resetOne(def.key)}
              >{isMailboxScope ? t('settings.resetOverride') : t('settings.resetDefault')}</button>
            {/if}
          </div>
          {#if error}<p class="field-error mt-1" role="alert">{error}</p>{/if}
        </div>
        <div class="setting-control">
          {#if ro}
            <span class="text-xs text-muted-foreground">{t('settings.globalOnly')}</span>
          {:else if def.kind === 'bool'}
            <Switch
              id={`field-${def.key}`}
              checked={Boolean(value)}
              ariaLabel={settingLabel(def.key, def.labelKey)}
              onCheckedChange={(v) => setEdit(def.key, v)}
            />
          {:else if def.kind === 'int'}
            <div class="unit-row">
              <NumberInput
                id={`field-${def.key}`}
                name={def.key}
                className="w-full"
                fieldClassName="text-right"
                value={value === undefined || value === null ? '' : String(value)}
                min={def.min}
                max={def.max}
                step={1}
                invalid={Boolean(error)}
                ariaLabel={settingLabel(def.key, def.labelKey)}
                oninput={(e) => {
                  const raw = e.currentTarget.value;
                  setEdit(def.key, raw === '' ? '' : Number(raw));
                }}
              />
              {#if def.unit}<span class="unit">{settingUnit(def.unit)}</span>{/if}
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
          {:else if def.key === 'appearance.timeZone'}
            <SearchSelect
              id={`field-${def.key}`}
              className="w-full"
              value={value === undefined || value === null ? '' : String(value)}
              options={timeZoneOptions}
              searchPlaceholder={t('settings.appearance.timeZoneSearch')}
              emptyLabel={t('settings.appearance.timeZoneNoResults')}
              ariaLabel={settingLabel(def.key, def.labelKey)}
              onValueChange={(v) => setEdit(def.key, v)}
            />
          {:else}
            <Input
              id={`field-${def.key}`}
              name={def.key}
              className="w-full"
              value={value === undefined || value === null ? '' : String(value)}
              invalid={Boolean(error)}
              aria-label={settingLabel(def.key, def.labelKey)}
              oninput={(e) => setEdit(def.key, e.currentTarget.value)}
            />
          {/if}
        </div>
      </div>
    {/each}

    {#if hasAdvanced}
      <div class="border-t border-border px-5 py-3">
        <Button variant="ghost" size="sm" aria-expanded={showAdvanced} onclick={() => { showAdvanced = !showAdvanced; }}>
          {#if showAdvanced}<ChevronDown class="size-4" aria-hidden="true" />{:else}<ChevronRight class="size-4" aria-hidden="true" />{/if}
          {showAdvanced ? t('common.hideAdvanced') : t('common.showAdvanced')}
        </Button>
      </div>
    {/if}

    {#snippet footer()}
      {#if pendingCount > 0}
        <span class="unsaved-note">{t('settings.unsavedNotice', { count: pendingCount })}</span>
      {/if}
      {#if anyOverrides}
        <Button variant="ghost" size="sm" onclick={() => { resetAllOpen = true; }}>{resetAllLabel}</Button>
      {/if}
      {#if pendingCount > 0}
        <Button variant="ghost" size="sm" disabled={saving} onclick={() => { edits = {}; clientErrors = {}; serverFieldErrors = {}; saveError = ''; }}>{t('settings.discardChanges')}</Button>
      {/if}
      <Button variant="primary" loading={saving} disabled={pendingCount === 0} onclick={save}>
        {#if !saving}<Save class="size-4" aria-hidden="true" />{/if}
        {saving ? t('settings.savingSection') : t('settings.saveSection')}
      </Button>
    {/snippet}
  </SettingsCard>
</div>

<AlertDialog
  bind:open={resetAllOpen}
  title={resetConfirmTitle}
  description={resetConfirmBody}
  confirmLabel={resetAllLabel}
  pending={resettingAll}
  destructive
  onConfirm={resetAllOverrides}
/>
