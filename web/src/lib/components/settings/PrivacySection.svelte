<script lang="ts">
  import { ApiError, api, type MailboxView, type PrivacyExceptionView, type PrivacyExceptionsResponse, type SettingsResponse } from '$lib/api';
  import {
    t, localizeError, localizeApiErrorWithCode, errorCategory
  } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { cn } from '$lib/utils';
  import RegistryFields from '$lib/components/settings/RegistryFields.svelte';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import {
    ShieldAlert, Plus, Pencil, Trash2, X, CheckCircle2, CircleAlert, LoaderCircle, Filter,
    Globe, Mail, Link2, Info, TriangleAlert
  } from '@lucide/svelte';

  interface Entry extends PrivacyExceptionView {
    key: string;
    entryScope: 'global' | 'mailbox';
  }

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

  let exceptions = $state<PrivacyExceptionsResponse | null>(null);
  let loading = $state(true);
  let loadError = $state('');
  let saving = $state(false);
  let formError = $state('');
  let fieldErrors = $state<Record<string, string>>({});
  let editing = $state<Entry | null>(null);
  let showForm = $state(false);
  let removeOpen = $state(false);

  let form = $state({
    scope: 'global' as 'global' | 'mailbox',
    type: 'sender_domain' as 'sender' | 'sender_domain' | 'resource_origin',
    value: '',
    decision: 'allow' as 'allow' | 'block',
    confirmBroad: false
  });

  let filterType = $state('all');
  let filterScope = $state('all');
  let filterValue = $state('');
  let removeTarget = $state<Entry | null>(null);
  let clearOpen = $state(false);
  let clearing = $state(false);
  let removing = $state(false);

  $effect(() => {
    const mid = mailboxId;
    void mid;
    void loadExceptions();
  });

  $effect(() => {
    if (!mailboxId && form.scope === 'mailbox') form.scope = 'global';
  });

  async function loadExceptions() {
    loading = true;
    loadError = '';
    try {
      exceptions = await api.privacy.exceptions(mailboxId || undefined);
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
    }
  }

  const entries = $derived.by<Entry[]>(() => {
    if (!exceptions) return [];
    const globalList = (exceptions.global || []).map((e) => ({ ...e, entryScope: 'global' as const }));
    const mailboxList = (exceptions.mailbox || []).map((e) => ({ ...e, entryScope: 'mailbox' as const }));
    const raw = exceptions.exceptions && exceptions.exceptions.length > 0 ? exceptions.exceptions : [...globalList, ...mailboxList];
    const seen = new Set<string>();
    const out: Entry[] = [];
    for (const e of raw) {
      const sc: 'global' | 'mailbox' = (e.scope as 'global' | 'mailbox') === 'mailbox' ? 'mailbox' : 'global';
      const key = `${sc}|${e.type}|${e.value}`;
      if (seen.has(key)) continue;
      seen.add(key);
      out.push({ ...e, entryScope: sc, key });
    }
    return out;
  });

  const filtered = $derived.by(() => {
    const q = filterValue.trim().toLowerCase();
    return entries.filter((e) => {
      if (filterType !== 'all' && e.type !== filterType) return false;
      if (filterScope !== 'all' && e.entryScope !== filterScope) return false;
      if (q && !e.value.toLowerCase().includes(q)) return false;
      return true;
    });
  });

  const canHaveMailboxScope = $derived(Boolean(mailboxId));
  const scopeOptions = $derived([
    { value: 'global', label: t('settings.privacy.exceptionsGlobalScope') },
    ...(canHaveMailboxScope ? [{ value: 'mailbox', label: t('settings.privacy.exceptionsMailboxScope', { mailbox: mailboxes.find((m) => m.id === mailboxId)?.name || mailboxId }) }] : [])
  ]);
  const typeOptions = $derived([
    { value: 'sender', label: t('option.sender_type') },
    { value: 'sender_domain', label: t('option.sender_domain') },
    { value: 'resource_origin', label: t('option.resource_origin') }
  ]);
  const decisionOptions = $derived([
    { value: 'allow', label: t('option.allow') },
    { value: 'block', label: t('option.block') }
  ]);
  const typeFilterOptions = $derived([{ value: 'all', label: t('settings.privacy.exceptionsFilterAll') }, ...typeOptions]);
  const scopeFilterOptions = $derived([{ value: 'all', label: t('settings.privacy.exceptionsFilterScopeAll') }, ...scopeOptions]);

  function placeholderFor(type: string): string {
    if (type === 'sender') return t('settings.privacy.exceptionsValuePlaceholderSender');
    if (type === 'resource_origin') return t('settings.privacy.exceptionsValuePlaceholderOrigin');
    return t('settings.privacy.exceptionsValuePlaceholderDomain');
  }

  function startCreate() {
    editing = null;
    showForm = true;
    form = {
      scope: mailboxId ? 'mailbox' : 'global',
      type: 'sender_domain',
      value: '',
      decision: 'allow',
      confirmBroad: false
    };
    formError = '';
    fieldErrors = {};
  }

  function startEdit(e: Entry) {
    editing = e;
    showForm = true;
    form = {
      scope: e.entryScope,
      type: (['sender', 'sender_domain', 'resource_origin'].includes(e.type) ? e.type : 'sender_domain') as 'sender' | 'sender_domain' | 'resource_origin',
      value: e.value,
      decision: (e.decision === 'block' ? 'block' : 'allow') as 'allow' | 'block',
      confirmBroad: false
    };
    formError = '';
    fieldErrors = {};
  }

  function cancelForm() {
    editing = null;
    showForm = false;
    formError = '';
    fieldErrors = {};
    form.value = '';
    form.confirmBroad = false;
  }

  function fieldMessage(err: ApiError): string {
    const fields = err.fieldErrors();
    const messages: string[] = [];
    for (const [field, msg] of Object.entries(fields)) {
      const raw = String(msg).toLowerCase();
      if (raw.includes('public suffix')) messages.push(t('settings.privacy.publicSuffixError'));
      else if (raw.includes('domain')) messages.push(t('settings.privacy.domainError'));
      else if (raw.includes('sender') || raw.includes('address') || raw.includes('email')) messages.push(t('settings.privacy.senderError'));
      else if (raw.includes('origin') || raw.includes('url') || raw.includes('host')) messages.push(t('settings.privacy.originError'));
      else messages.push(`${field}: ${msg}`);
    }
    return messages.join(' · ');
  }

  function normalizePreview(value: string, type: string): string {
    const v = value.trim();
    if (type === 'sender') return v.toLowerCase();
    if (type === 'sender_domain') return v.toLowerCase().replace(/^@/, '');
    return v;
  }

  async function saveException() {
    if (saving) return;
    formError = '';
    fieldErrors = {};
    const value = form.value.trim();
    if (!value) {
      formError = t('settings.privacy.exceptionsValueRequired');
      return;
    }
    if (form.type === 'sender_domain' && !form.confirmBroad) {
      formError = t('settings.privacy.exceptionsBroadRequired');
      return;
    }
    if (form.scope === 'mailbox' && !mailboxId) {
      formError = t('settings.privacy.exceptionsBroadRequired');
      return;
    }
    saving = true;
    try {
      if (editing && (editing.entryScope !== form.scope || editing.type !== form.type || editing.value !== value)) {
        await api.privacy.deleteException({ scope: editing.entryScope, mailboxId: editing.entryScope === 'mailbox' ? mailboxId : undefined, type: editing.type, value: editing.value });
      }
      const res = await api.privacy.putException({
        scope: form.scope,
        mailboxId: form.scope === 'mailbox' ? mailboxId : undefined,
        type: form.type,
        value,
        decision: form.decision,
        confirmBroadDomain: form.type === 'sender_domain' ? form.confirmBroad : undefined
      });
      exceptions = res;
      app.toast({ title: t('settings.privacy.exceptionsSaved'), variant: 'success' });
      editing = null;
      showForm = false;
      form.value = '';
      form.confirmBroad = false;
      await loadExceptions();
    } catch (err) {
      if (err instanceof ApiError) {
        fieldErrors = err.fieldErrors();
        const detail = fieldMessage(err);
        formError = detail || localizeApiErrorWithCode(err);
      } else {
        formError = localizeError(err);
      }
    } finally {
      saving = false;
    }
  }

  async function removeEntry() {
    const e = removeTarget;
    if (!e || removing) return;
    removing = true;
    try {
      exceptions = await api.privacy.deleteException({ scope: e.entryScope, mailboxId: e.entryScope === 'mailbox' ? mailboxId : undefined, type: e.type, value: e.value });
      app.toast({ title: t('settings.privacy.exceptionsRemoved'), variant: 'success' });
      removeTarget = null;
      removeOpen = false;
      await loadExceptions();
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      removing = false;
    }
  }

  async function clearMatching() {
    if (clearing) return;
    clearing = true;
    try {
      const scopes: ('global' | 'mailbox')[] = filterScope === 'all' ? (canHaveMailboxScope ? ['global', 'mailbox'] : ['global']) : [filterScope as 'global' | 'mailbox'];
      let count = 0;
      for (const scope of scopes) {
        const res = await api.privacy.clearExceptions({
          scope,
          mailboxId: scope === 'mailbox' ? mailboxId : undefined,
          type: filterType !== 'all' ? filterType : undefined
        });
        count += (res.exceptions || []).length;
      }
      exceptions = await api.privacy.exceptions(mailboxId || undefined);
      app.toast({ title: t('settings.privacy.exceptionsCleared', { count }), variant: 'success' });
      clearOpen = false;
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      clearing = false;
    }
  }

  function typeLabel(type: string): string {
    if (type === 'sender') return t('option.sender_type');
    if (type === 'sender_domain') return t('option.sender_domain');
    if (type === 'resource_origin') return t('option.resource_origin');
    return type;
  }

  function decisionLabel(decision: string): string {
    return decision === 'block' ? t('option.block') : t('option.allow');
  }

  const hasActiveFilters = $derived(filterType !== 'all' || filterScope !== 'all' || filterValue.trim() !== '');
</script>

<div class="flex flex-col gap-4">
  <div class="banner banner-warning" role="note">
    <TriangleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
    <span>{t('settings.privacy.warningBanner')}</span>
  </div>

  <section>
    <h2 class="mb-2 text-sm font-semibold">{t('settings.privacy.remoteCardTitle')}</h2>
    <RegistryFields
      keys={['privacy.remoteDefault', 'privacy.warnSuspiciousLinks', 'privacy.askBeforeExternalLinks', 'privacy.receiptPolicy']}
      {response}
      {mailboxId}
      {mailboxes}
      bind:dirty
      {onSaved}
    />
  </section>

  <section>
    <div class="mb-2 flex flex-wrap items-center justify-between gap-2">
      <div>
        <h2 class="text-sm font-semibold">{t('settings.privacy.exceptionsManagerTitle')}</h2>
        <p class="mt-0.5 max-w-3xl text-[11px] leading-relaxed text-muted-foreground">{t('settings.privacy.exceptionsIntro')}</p>
      </div>
      <Button variant="outline" size="sm" onclick={startCreate}><Plus class="size-3.5" aria-hidden="true" /> {t('settings.privacy.exceptionsAdd')}</Button>
    </div>

    <div class="banner mb-3">
      <Info class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <div class="flex flex-col gap-0.5 text-[11px]">
        <span>{t('settings.privacy.publicSuffixNote')}</span>
        <span>{t('settings.privacy.exceptionsOverrideNote')} {t('settings.privacy.exceptionsOneTimeNote')}</span>
      </div>
    </div>

    <!-- Add / edit form -->
    {#if showForm}
        <form class="panel mb-3 flex flex-col gap-3 border-primary/40" onsubmit={(e) => { e.preventDefault(); void saveException(); }}>
          <div class="flex items-center justify-between">
            <h3 class="text-xs font-semibold">{editing ? t('settings.privacy.exceptionsEdit') : t('settings.privacy.exceptionsAdd')}</h3>
            <Button variant="ghost" size="sm" type="button" onclick={cancelForm}><X class="size-3.5" aria-hidden="true" /> {t('common.cancel')}</Button>
          </div>
          {#if formError}<div class="banner banner-destructive" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span>{formError}</span></div>{/if}
          <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
            <label class="flex flex-col gap-1">
              <span class="label-text">{t('settings.privacy.exceptionsScope')}</span>
              <Select
                value={form.scope}
                options={scopeOptions}
                disabled={Boolean(editing)}
                ariaLabel={t('settings.privacy.exceptionsScope')}
                onValueChange={(v) => { form.scope = v === 'mailbox' ? 'mailbox' : 'global'; }}
              />
            </label>
            <label class="flex flex-col gap-1">
              <span class="label-text">{t('settings.privacy.exceptionsType')}</span>
              <Select
                value={form.type}
                options={typeOptions}
                ariaLabel={t('settings.privacy.exceptionsType')}
                onValueChange={(v) => { form.type = v as 'sender' | 'sender_domain' | 'resource_origin'; form.confirmBroad = false; formError = ''; }}
              />
            </label>
            <label class="flex flex-col gap-1 sm:col-span-2">
              <span class="label-text">{t('settings.privacy.exceptionsValue')}</span>
              <Input
                value={form.value}
                placeholder={placeholderFor(form.type)}
                invalid={Boolean(fieldErrors.value) || Boolean(formError)}
                aria-label={t('settings.privacy.exceptionsValue')}
                oninput={(e) => { form.value = e.currentTarget.value; formError = ''; }}
              />
            </label>
            <label class="flex flex-col gap-1">
              <span class="label-text">{t('settings.privacy.exceptionsDecision')}</span>
              <Select
                value={form.decision}
                options={decisionOptions}
                ariaLabel={t('settings.privacy.exceptionsDecision')}
                onValueChange={(v) => { form.decision = v === 'block' ? 'block' : 'allow'; }}
              />
            </label>
            <div class="flex items-end pb-1">
              {#if form.value.trim()}
                <p class="text-[11px] text-muted-foreground">{t('settings.normalizedPreview', { value: normalizePreview(form.value, form.type) })}</p>
              {/if}
            </div>
          </div>
          {#if form.type === 'sender_domain'}
            <label class="flex items-start gap-2 rounded-md border border-warning-border bg-warning-bg p-2 text-xs text-warning-fg">
              <Checkbox checked={form.confirmBroad} onCheckedChange={(v) => { form.confirmBroad = v; formError = ''; }} ariaLabel={t('settings.privacy.exceptionsBroadConfirm', { domain: normalizePreview(form.value, form.type) || '…' })} />
              <span>{t('settings.privacy.exceptionsBroadConfirm', { domain: normalizePreview(form.value, form.type) || '…' })}</span>
            </label>
          {/if}
          <div class="flex justify-end gap-2">
            <Button variant="ghost" type="button" disabled={saving} onclick={cancelForm}>{t('common.cancel')}</Button>
            <Button variant="primary" type="submit" loading={saving}>{t('settings.privacy.exceptionsSave')}</Button>
          </div>
        </form>
    {/if}

    <!-- Filters -->
    <div class="mb-2 flex flex-wrap items-end gap-2">
      <label class="flex min-w-[9rem] flex-1 flex-col gap-1 sm:max-w-[11rem]">
        <span class="label-text">{t('settings.privacy.exceptionsFilter')}</span>
        <Select value={filterType} options={typeFilterOptions} ariaLabel={t('settings.privacy.exceptionsFilter')} onValueChange={(v) => { filterType = v; }} />
      </label>
      <label class="flex min-w-[9rem] flex-1 flex-col gap-1 sm:max-w-[11rem]">
        <span class="label-text">{t('settings.privacy.exceptionsScope')}</span>
        <Select value={filterScope} options={scopeFilterOptions} ariaLabel={t('settings.privacy.exceptionsScope')} onValueChange={(v) => { filterScope = v; }} />
      </label>
      <label class="flex min-w-[11rem] flex-1 flex-col gap-1">
        <span class="label-text">{t('settings.privacy.exceptionsValue')}</span>
        <Input value={filterValue} placeholder={t('common.search')} aria-label={t('settings.privacy.exceptionsValue')} oninput={(e) => { filterValue = e.currentTarget.value; }} />
      </label>
      <Button variant="ghost" size="sm" onclick={() => { filterType = 'all'; filterScope = 'all'; filterValue = ''; }}><Filter class="size-3.5" aria-hidden="true" /> {t('common.clear')}</Button>
      <Button variant="outline" size="sm" destructive disabled={filtered.length === 0} onclick={() => { clearOpen = true; }}><Trash2 class="size-3.5" aria-hidden="true" /> {t('settings.privacy.exceptionsClear')}</Button>
    </div>

    {#if loading && !exceptions}
      <div class="panel flex flex-col gap-2">
        <p class="flex items-center gap-1.5 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('settings.privacy.exceptionsLoading')}</p>
        {#each Array(2) as _, i (i)}<Skeleton className="h-10 w-full" />{/each}
      </div>
    {:else if loadError}
      <div class="banner banner-destructive" role="alert"><CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" /><span class="flex-1">{loadError}</span><Button variant="outline" size="sm" onclick={loadExceptions}>{t('common.retry')}</Button></div>
    {:else if entries.length === 0}
      <div class="panel flex flex-col items-center gap-2 py-8 text-center">
        <ShieldAlert class="size-6 text-muted-foreground" aria-hidden="true" />
        <p class="text-sm font-medium">{t('settings.privacy.exceptionsNone')}</p>
        <p class="max-w-md text-xs text-muted-foreground">{t('settings.privacy.exceptionsIntro')}</p>
      </div>
    {:else if filtered.length === 0}
      <div class="panel flex flex-col items-center gap-2 py-8 text-center">
        <Filter class="size-6 text-muted-foreground" aria-hidden="true" />
        <p class="text-sm font-medium">{t('settings.privacy.exceptionsNoMatch')}</p>
      </div>
    {:else}
      <div class="overflow-hidden rounded-lg border border-border bg-card">
        <ul class="divide-y divide-border">
          {#each filtered as e (e.key)}
            <li class="flex flex-wrap items-center gap-2 px-3 py-2.5 text-xs">
              {#if e.type === 'resource_origin'}<Link2 class="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
              {:else if e.type === 'sender'}<Mail class="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
              {:else}<Globe class="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />{/if}
              <div class="min-w-0 flex-1">
                <p class="break-all font-mono text-[12px] font-medium">{e.value}</p>
                <p class="mt-0.5 flex flex-wrap items-center gap-1.5 text-[10.5px] text-muted-foreground">
                  <span>{typeLabel(e.type)}</span>
                  <span>·</span>
                  <span>{e.entryScope === 'mailbox' ? t('settings.privacy.exceptionsMailboxScope', { mailbox: mailboxes.find((m) => m.id === mailboxId)?.name || mailboxId }) : t('settings.privacy.exceptionsGlobalScope')}</span>
                </p>
              </div>
              <Badge variant={e.decision === 'block' ? 'destructive' : 'success'}>{decisionLabel(e.decision)}</Badge>
              <Button variant="ghost" size="sm" onclick={() => startEdit(e)} aria-label={t('settings.privacy.exceptionsEdit')}><Pencil class="size-3.5" aria-hidden="true" /></Button>
              <Button variant="ghost" size="sm" onclick={() => { removeTarget = e; removeOpen = true; }} aria-label={t('settings.privacy.exceptionsRemove')}><Trash2 class="size-3.5" aria-hidden="true" /></Button>
            </li>
          {/each}
        </ul>
      </div>
      <p class="mt-1.5 text-[10.5px] text-muted-foreground">{t('settings.privacy.exceptionsOneTimeNote')}</p>
    {/if}
    {#if canHaveMailboxScope}
      <p class="mt-2 text-[10.5px] text-muted-foreground">{t('settings.privacy.exceptionsManageFromReader')}</p>
    {/if}
  </section>
</div>

<AlertDialog
  bind:open={removeOpen}
  title={t('settings.privacy.exceptionsRemove')}
  description={removeTarget ? `${typeLabel(removeTarget.type)} · ${removeTarget.value}` : ''}
  confirmLabel={t('common.remove')}
  destructive
  pending={removing}
  onConfirm={removeEntry}
  onCancel={() => { removeTarget = null; removeOpen = false; }}
/>

<AlertDialog
  bind:open={clearOpen}
  title={t('settings.privacy.exceptionsClearConfirmTitle')}
  description={t('settings.privacy.exceptionsClearConfirmBody')}
  confirmLabel={t('settings.privacy.exceptionsClear')}
  destructive
  pending={clearing}
  onConfirm={clearMatching}
/>
