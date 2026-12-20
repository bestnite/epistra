<script lang="ts">
  import type { MailboxView } from '$lib/api/types';
  import { t } from '$lib/i18n/index.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import {
    defaultOp,
    draftsToConditions,
    fieldLabel,
    fieldOptions,
    fieldSpec,
    newConditionDraft,
    opLabel,
    opOptions,
    type ConditionDraft,
    type SearchFormState,
    type SearchScope
  } from '$lib/search-conditions';
  import { Plus, Search, Trash2, X } from '@lucide/svelte';

  let {
    open = $bindable(false),
    mailboxes = [],
    initial,
    onSearch
  }: {
    open?: boolean;
    mailboxes?: MailboxView[];
    initial: SearchFormState;
    onSearch: (state: SearchFormState) => void;
  } = $props();

  let tab = $state<SearchScope>('local');
  let q = $state('');
  let matchAny = $state(false);
  let drafts = $state<ConditionDraft[]>([newConditionDraft()]);
  let localMailboxId = $state('');
  let localFolderId = $state('');
  let selectedMailboxes = $state<string[]>([]);
  let formError = $state('');
  let invalidIds = $state<Set<string>>(new Set());
  let loadedForOpen = false;

  const localFolders = $derived.by(() => mailboxes.find((m) => m.id === localMailboxId)?.folders || []);
  const localFolderOptions = $derived([{ value: '', label: t('search.allFolders') }, ...localFolders.map((f) => ({ value: f.id, label: f.name }))]);
  const localMailboxOptions = $derived([{ value: '', label: t('search.allMailboxes') }, ...mailboxes.map((m) => ({ value: m.id, label: m.name }))]);
  const matchOptions = $derived([
    { value: 'all', label: t('search.advanced.matchAll') },
    { value: 'any', label: t('search.advanced.matchAny') }
  ]);
  const allSelected = $derived(mailboxes.length > 0 && selectedMailboxes.length === mailboxes.length);
  const someSelected = $derived(selectedMailboxes.length > 0 && selectedMailboxes.length < mailboxes.length);

  $effect(() => {
    if (!open) {
      loadedForOpen = false;
      return;
    }
    if (loadedForOpen) return;
    loadedForOpen = true;
    tab = initial.tab;
    q = initial.q;
    matchAny = initial.matchAny;
    drafts = initial.conditions.length ? initial.conditions.map((d) => ({ ...d })) : [newConditionDraft()];
    localMailboxId = initial.localMailboxId || '';
    localFolderId = initial.localFolderId || '';
    selectedMailboxes = initial.selectedMailboxes.length
      ? [...initial.selectedMailboxes]
      : mailboxes.map((m) => m.id);
    formError = '';
    invalidIds = new Set();
  });

  function clearError() {
    formError = '';
    if (invalidIds.size) invalidIds = new Set();
  }

  function switchScope(next: SearchScope) {
    if (tab === next) return;
    tab = next;
    clearError();
    if (next === 'providers' && selectedMailboxes.length === 0) {
      selectedMailboxes = mailboxes.map((m) => m.id);
    }
  }

  function addCondition() {
    drafts = [...drafts, newConditionDraft()];
    clearError();
  }

  function removeCondition(id: string) {
    if (drafts.length === 1) drafts = [newConditionDraft()];
    else drafts = drafts.filter((d) => d.id !== id);
    clearError();
  }

  function updateField(draft: ConditionDraft, value: string) {
    const next = value as ConditionDraft['field'];
    if (draft.field === next) return;
    const oldKind = fieldSpec(draft.field).input;
    const nextKind = fieldSpec(next).input;
    draft.field = next;
    draft.op = defaultOp(next);
    if (oldKind !== nextKind || nextKind === 'none') draft.value = '';
    clearError();
  }

  function updateMailbox(value: string) {
    if (localMailboxId === value) return;
    localMailboxId = value;
    localFolderId = '';
    clearError();
  }

  function toggleMailbox(id: string, checked: boolean) {
    selectedMailboxes = checked
      ? [...new Set([...selectedMailboxes, id])]
      : selectedMailboxes.filter((item) => item !== id);
    clearError();
  }

  function toggleAllMailboxes(checked: boolean) {
    selectedMailboxes = checked ? mailboxes.map((m) => m.id) : [];
    clearError();
  }

  function resetForm() {
    q = '';
    matchAny = false;
    drafts = [newConditionDraft()];
    clearError();
  }

  function submit() {
    const { conditions, invalid } = draftsToConditions(drafts);
    if (invalid.length) {
      invalidIds = new Set(invalid);
      formError = t('search.error.size');
      return;
    }
    if (tab === 'local' && conditions.some((c) => c.field === 'body')) {
      formError = t('search.error.localBody');
      return;
    }
    if (tab === 'providers' && selectedMailboxes.length === 0) {
      formError = t('search.noMailboxSelected');
      return;
    }
    onSearch({
      tab,
      q: q.trim(),
      matchAny,
      conditions: drafts.map((d) => ({ ...d })),
      localMailboxId,
      localFolderId,
      selectedMailboxes: [...selectedMailboxes]
    });
    open = false;
  }
</script>

<Dialog
  bind:open
  title={t('search.advanced.title')}
  description={t('search.advanced.description')}
  size="xl"
  className="advanced-search-dialog"
  onOpenChange={(next) => {
    if (!next) clearError();
  }}
>
  <form class="flex flex-col gap-4" onsubmit={(e) => { e.preventDefault(); submit(); }}>
    <div class="flex flex-col gap-2">
      <span class="label-text">{t('search.advanced.scope')}</span>
      <div class="inline-flex w-fit items-center rounded-lg bg-muted p-0.5" role="tablist" aria-label={t('search.advanced.scope')}>
        <button
          type="button"
          role="tab"
          aria-selected={tab === 'local'}
          class={tab === 'local' ? 'inline-flex h-7 items-center gap-1.5 rounded-md bg-background px-2.5 text-xs font-medium text-foreground shadow-xs' : 'inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-xs font-medium text-muted-foreground hover:text-foreground'}
          onclick={() => switchScope('local')}
        >
          {t('search.scope.local')}
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={tab === 'providers'}
          class={tab === 'providers' ? 'inline-flex h-7 items-center gap-1.5 rounded-md bg-background px-2.5 text-xs font-medium text-foreground shadow-xs' : 'inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-xs font-medium text-muted-foreground hover:text-foreground'}
          onclick={() => switchScope('providers')}
        >
          {t('search.scope.providers')}
        </button>
      </div>
      {#if tab === 'local'}
        <div class="grid gap-3 sm:grid-cols-2">
          <label class="flex flex-col gap-1">
            <span class="label-text">{t('search.mailbox')}</span>
            <Select value={localMailboxId} onValueChange={updateMailbox} options={localMailboxOptions} ariaLabel={t('search.mailbox')} />
          </label>
          <label class="flex flex-col gap-1">
            <span class="label-text">{t('search.folder')}</span>
            <Select value={localFolderId} onValueChange={(v) => { localFolderId = v; clearError(); }} options={localFolderOptions} disabled={!localMailboxId} ariaLabel={t('search.folder')} />
          </label>
        </div>
        <p class="text-xs text-muted-foreground">{t('search.localContentNote')}</p>
      {:else}
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span class="label-text">{t('search.selectMailboxes')}</span>
          <label class="flex items-center gap-2 text-xs">
            <Checkbox
              checked={allSelected}
              indeterminate={someSelected}
              ariaLabel={t('search.selectAllMailboxes')}
              onCheckedChange={toggleAllMailboxes}
            />
            <span>{t('search.selectAllMailboxes')}</span>
          </label>
        </div>
        <div class="flex max-h-28 flex-wrap gap-2 overflow-y-auto rounded-md border border-border p-2">
          {#each mailboxes as m (m.id)}
            <label class="flex items-center gap-2 rounded-md border border-border px-2.5 py-1.5 text-xs">
              <Checkbox checked={selectedMailboxes.includes(m.id)} ariaLabel={m.name} onCheckedChange={(v) => toggleMailbox(m.id, v)} />
              <span class="font-medium">{m.name}</span>
              <span class="text-muted-foreground">{m.email}</span>
            </label>
          {/each}
          {#if mailboxes.length === 0}<span class="text-xs text-muted-foreground">{t('sidebar.noMailboxes')}</span>{/if}
        </div>
      {/if}
    </div>

    <label class="flex flex-col gap-1">
      <span class="label-text">{t('search.query')}</span>
      <div class="relative">
        <Search class="pointer-events-none absolute left-3 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
        <Input
          type="search"
          className="pl-8"
          value={q}
          oninput={(e) => { q = e.currentTarget.value; clearError(); }}
          placeholder={t('search.queryPlaceholder')}
          aria-label={t('search.query')}
        />
      </div>
    </label>

    <div class="flex flex-col gap-2">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <span class="label-text">{t('search.advanced.conditions')}</span>
        <div class="flex items-center gap-2">
          <span class="text-xs text-muted-foreground">{t('search.matchMode')}</span>
          <Select
            className="h-8 w-44 text-xs"
            value={matchAny ? 'any' : 'all'}
            onValueChange={(v) => { matchAny = v === 'any'; clearError(); }}
            options={matchOptions}
            ariaLabel={t('search.matchMode')}
          />
        </div>
      </div>

      <div class="flex flex-col gap-2">
        {#each drafts as d (d.id)}
          {@const spec = fieldSpec(d.field)}
          <div class="grid grid-cols-1 gap-2 rounded-lg border border-border bg-muted/25 p-2 sm:grid-cols-[9.5rem_9.5rem_minmax(0,1fr)_auto] sm:items-center">
            <Select value={d.field} onValueChange={(v) => updateField(d, v)} options={fieldOptions(tab)} ariaLabel={t('search.advanced.field')} />
            <Select
              value={d.op}
              onValueChange={(v) => { d.op = v as ConditionDraft['op']; clearError(); }}
              options={opOptions(d.field)}
              ariaLabel={t('search.advanced.operator')}
            />
            {#if spec.input === 'text'}
              <Input
                value={d.value}
                oninput={(e) => { d.value = e.currentTarget.value; clearError(); }}
                placeholder={t('search.advanced.value')}
                aria-label={`${fieldLabel(d.field)} ${opLabel(d.op)}`}
              />
            {:else if spec.input === 'date'}
              <Input
                type="date"
                value={d.value}
                oninput={(e) => { d.value = e.currentTarget.value; clearError(); }}
                aria-label={`${fieldLabel(d.field)} ${opLabel(d.op)}`}
              />
            {:else if spec.input === 'size'}
              <div class="relative">
                <Input
                  type="number"
                  min="0.01"
                  step="0.1"
                  className="pr-10"
                  value={d.value}
                  invalid={invalidIds.has(d.id)}
                  oninput={(e) => { d.value = e.currentTarget.value; clearError(); }}
                  placeholder="1.5"
                  aria-label={`${fieldLabel(d.field)} ${opLabel(d.op)}`}
                />
                <span class="pointer-events-none absolute right-3 top-1/2 -translate-y-1/2 text-xs text-muted-foreground">MB</span>
              </div>
            {:else}
              <span class="hidden text-xs text-muted-foreground sm:block">{t('search.advanced.noValue')}</span>
            {/if}
            <IconButton label={t('search.removeCondition')} size="sm" className="justify-self-end" onclick={() => removeCondition(d.id)}>
              <Trash2 class="size-3.5" aria-hidden="true" />
            </IconButton>
          </div>
        {/each}
      </div>
      <div>
        <Button variant="outline" size="sm" onclick={addCondition}>
          <Plus class="size-3.5" aria-hidden="true" /> {t('search.addCondition')}
        </Button>
      </div>
    </div>

    {#if formError}
      <p class="rounded-md border border-destructive/40 bg-destructive/5 px-2.5 py-2 text-xs text-destructive" role="alert">{formError}</p>
    {/if}

    <div class="flex flex-wrap items-center gap-2 border-t border-border pt-3">
      <Button variant="primary" type="submit">
        <Search class="size-4" aria-hidden="true" /> {t('search.run')}
      </Button>
      <Button variant="ghost" onclick={resetForm}>
        <X class="size-3.5" aria-hidden="true" /> {t('search.clear')}
      </Button>
      <Button variant="ghost" className="ml-auto" onclick={() => { open = false; }}>{t('common.cancel')}</Button>
    </div>
  </form>
</Dialog>
