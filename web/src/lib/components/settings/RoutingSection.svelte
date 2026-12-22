<script lang="ts">
  import { ApiError, api, type Destination, type MailboxView, type Rule, type RuleInput, type RulePreview, type RuleTarget } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode, hasKey, enumLabel } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { cn, formatMailboxLabel } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Switch from '$lib/components/ui/Switch.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Dialog from '$lib/components/ui/Dialog.svelte';
  import AlertDialog from '$lib/components/ui/AlertDialog.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import { Plus, Pencil, Trash2, ArrowUp, ArrowDown, Play, Bell, BellOff, X, CheckCircle2, LoaderCircle, TriangleAlert, ListOrdered, ShieldAlert, SlidersHorizontal } from '@lucide/svelte';

  type ListField = 'matchFromAddresses' | 'matchFromDomains' | 'matchListIds' | 'matchSubjectContains';
  type TargetForm = {
    destinationId: string;
    priority: string;
    privacyMax: string;
    titleOverride: boolean;
    titleFormat: string;
    disableLink: boolean;
    suppress: boolean;
  };

  let {
    mailboxes = [],
    onOpenInbox
  }: {
    mailboxes?: MailboxView[];
    onOpenInbox?: () => void;
  } = $props();

  let rules = $state<Rule[]>([]);
  let destinations = $state<Destination[]>([]);
  let loading = $state(true);
  let loadError = $state('');
  let busyId = $state('');
  let orderBusy = $state(false);

  let dialogOpen = $state(false);
  let editingId = $state('');
  let saving = $state(false);
  let formError = $state('');
  let fieldErrors = $state<Record<string, string>>({});
  let form = $state({
    enabled: true,
    mailboxId: '',
    action: 'notify' as 'notify' | 'mute' | 'adjust',
    matchFromAddresses: [] as string[],
    matchFromDomains: [] as string[],
    matchListIds: [] as string[],
    matchSubjectContains: [] as string[],
    targets: [] as TargetForm[]
  });
  let chipDrafts = $state<Record<ListField, string>>({ matchFromAddresses: '', matchFromDomains: '', matchListIds: '', matchSubjectContains: '' });

  let deleteTarget = $state<Rule | null>(null);
  let deleteOpen = $state(false);
  let deleting = $state(false);

  let previewOpen = $state(false);
  let previewing = $state(false);
  let previewError = $state('');
  let preview = $state<RulePreview | null>(null);
  let previewEvent = $state({
    mailboxId: '',
    from: '',
    listId: '',
    subject: '',
    unread: true
  });

  const mailboxOptions = $derived([
    { value: '', label: t('settings.routing.mailboxAny') },
    ...mailboxes.map((m) => ({ value: m.id, label: formatMailboxLabel(m.name, m.email) }))
  ]);
  const previewMailboxOptions = $derived(mailboxes.map((m) => ({ value: m.id, label: formatMailboxLabel(m.name, m.email) })));
  const actionOptions = $derived([
    { value: 'notify', label: t('settings.routing.actionNotify') },
    { value: 'adjust', label: t('settings.routing.actionAdjust') },
    { value: 'mute', label: t('settings.routing.actionMute') }
  ]);
  const privacyLevelOptions = $derived([
    { value: 'generic', label: t('option.generic') },
    { value: 'mailbox', label: t('option.mailbox') },
    { value: 'sender', label: t('option.sender') },
    { value: 'subject', label: t('option.subject') },
    { value: 'full', label: t('option.full') }
  ]);
  const priorityLevelOptions = [1, 2, 3, 4, 5].map((n) => ({ value: String(n), label: String(n) }));

  $effect(() => {
    void loadAll();
  });

  async function loadAll() {
    loading = true;
    loadError = '';
    try {
      const [r, d] = await Promise.all([api.notifications.rules(), api.notifications.destinations()]);
      rules = [...(r.rules || [])].sort((a, b) => (a.position || 0) - (b.position || 0));
      destinations = d.destinations || [];
    } catch (err) {
      loadError = localizeError(err);
    } finally {
      loading = false;
    }
  }

  async function reloadRules() {
    try {
      const r = await api.notifications.rules();
      rules = [...(r.rules || [])].sort((a, b) => (a.position || 0) - (b.position || 0));
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    }
  }

  function blankForm() {
    form = {
      enabled: true,
      mailboxId: '',
      action: 'notify',
      matchFromAddresses: [],
      matchFromDomains: [],
      matchListIds: [],
      matchSubjectContains: [],
      targets: []
    };
    chipDrafts = { matchFromAddresses: '', matchFromDomains: '', matchListIds: '', matchSubjectContains: '' };
    formError = '';
    fieldErrors = {};
  }

  function kindLabel(kind: string): string {
    if (kind === 'ntfy') return t('settings.notifications.kindNtfy');
    if (kind === 'webhook') return t('settings.notifications.kindWebhook');
    if (kind === 'webpush') return t('settings.notifications.kindWebPush');
    return kind;
  }

  function openCreate() {
    editingId = '';
    blankForm();
    dialogOpen = true;
  }

  function openEdit(r: Rule) {
    editingId = r.id;
    form = {
      enabled: r.enabled,
      mailboxId: r.mailboxId || '',
      action: r.action === 'mute' ? 'mute' : r.action === 'adjust' ? 'adjust' : 'notify',
      matchFromAddresses: [...(r.matchFromAddresses || [])],
      matchFromDomains: [...(r.matchFromDomains || [])],
      matchListIds: [...(r.matchListIds || [])],
      matchSubjectContains: [...(r.matchSubjectContains || [])],
      targets: ruleTargets(r).map(targetFormFrom)
    };
    chipDrafts = { matchFromAddresses: '', matchFromDomains: '', matchListIds: '', matchSubjectContains: '' };
    formError = '';
    fieldErrors = {};
    preview = null;
    dialogOpen = true;
  }

  function ruleTargets(r: Rule): RuleTarget[] {
    if (r.targets?.length) return r.targets;
    return (r.destinationIds || []).map((destinationId) => ({ destinationId }));
  }

  function targetFormFrom(target: RuleTarget): TargetForm {
    return {
      destinationId: target.destinationId,
      priority: target.priority === undefined ? '' : String(target.priority),
      privacyMax: target.privacyMax || '',
      titleOverride: target.titleFormat !== undefined,
      titleFormat: target.titleFormat || '',
      disableLink: Boolean(target.disableLink),
      suppress: Boolean(target.suppress)
    };
  }

  function targetPriorityOptions(adjust: boolean) {
    return [
      { value: '', label: adjust ? t('settings.routing.noChange') : t('settings.routing.inherit') },
      ...priorityLevelOptions
    ];
  }

  function targetPrivacyOptions(adjust: boolean) {
    return [
      { value: '', label: adjust ? t('settings.routing.noChange') : t('settings.routing.inherit') },
      ...privacyLevelOptions
    ];
  }

  function targetOverrideCount(target: TargetForm): number {
    let n = 0;
    if (target.priority !== '') n++;
    if (target.privacyMax !== '') n++;
    if (target.titleOverride) n++;
    if (target.disableLink) n++;
    if (form.action === 'adjust' && target.suppress) n++;
    return n;
  }

  function addChip(field: ListField, raw?: string) {
    const value = (raw !== undefined ? raw : chipDrafts[field]).trim();
    chipDrafts = { ...chipDrafts, [field]: '' };
    if (!value) return;
    if (value.includes('\n') || value.includes(',')) {
      for (const part of value.split(/[\n,]+/)) {
        const v = part.trim();
        if (v && !form[field].includes(v)) form[field] = [...form[field], v];
      }
    } else if (!form[field].includes(value)) {
      form[field] = [...form[field], value];
    }
  }

  function removeChip(field: ListField, index: number) {
    form[field] = form[field].filter((_, i) => i !== index);
  }

  function onChipKeydown(e: KeyboardEvent, field: ListField) {
    if (e.key === 'Enter' || e.key === ',' || e.key === ';') {
      e.preventDefault();
      addChip(field);
    } else if (e.key === 'Backspace' && chipDrafts[field] === '' && form[field].length > 0) {
      form[field] = form[field].slice(0, -1);
    }
  }

  function onChipInput(e: Event & { currentTarget: HTMLInputElement }, field: ListField) {
    const v = e.currentTarget.value;
    if (/[,;]/.test(v)) {
      const parts = v.split(/[,;]/);
      const tail = parts.pop() ?? '';
      for (const part of parts) addChip(field, part);
      chipDrafts = { ...chipDrafts, [field]: tail };
    } else {
      chipDrafts = { ...chipDrafts, [field]: v };
    }
  }

  function toggleDestination(id: string, checked: boolean) {
    if (checked) {
      if (!form.targets.some((target) => target.destinationId === id)) {
        form.targets = [...form.targets, targetFormFrom({ destinationId: id })];
      }
    } else {
      form.targets = form.targets.filter((target) => target.destinationId !== id);
    }
  }

  function buildRuleTargets(): RuleTarget[] {
    return form.targets.map((target) => {
      const out: RuleTarget = { destinationId: target.destinationId };
      if (target.priority !== '') out.priority = Number(target.priority);
      if (target.privacyMax !== '') out.privacyMax = target.privacyMax;
      if (target.titleOverride) out.titleFormat = target.titleFormat;
      if (target.disableLink) out.disableLink = true;
      if (form.action === 'adjust' && target.suppress) out.suppress = true;
      return out;
    });
  }

  function buildRuleInput(): RuleInput {
    return {
      enabled: form.enabled,
      mailboxId: form.mailboxId || undefined,
      matchFromAddresses: form.matchFromAddresses.length ? [...form.matchFromAddresses] : undefined,
      matchFromDomains: form.matchFromDomains.length ? [...form.matchFromDomains] : undefined,
      matchListIds: form.matchListIds.length ? [...form.matchListIds] : undefined,
      matchSubjectContains: form.matchSubjectContains.length ? [...form.matchSubjectContains] : undefined,
      action: form.action,
      targets: form.action === 'mute' ? undefined : buildRuleTargets()
    };
  }

  function validateRule(): boolean {
    const errs: Record<string, string> = {};
    if (form.action !== 'mute' && form.targets.length === 0) {
      errs.targets = t('settings.routing.targetsRequired');
    } else if (form.action === 'adjust' && form.targets.some((target) => targetOverrideCount(target) === 0)) {
      errs.targets = t('settings.routing.adjustNeedsOverride');
    }
    fieldErrors = errs;
    return Object.keys(errs).length === 0;
  }

  async function saveRule() {
    if (saving) return;
    formError = '';
    if (!validateRule()) return;
    const hasMatcher = form.matchFromAddresses.length + form.matchFromDomains.length + form.matchListIds.length + form.matchSubjectContains.length > 0;
    if (!form.mailboxId && !hasMatcher && !window.confirm(t('settings.routing.globalMatchConfirm'))) return;
    saving = true;
    try {
      const input = buildRuleInput();
      if (editingId) await api.notifications.updateRule(editingId, input);
      else await api.notifications.createRule(input);
      dialogOpen = false;
      await reloadRules();
      app.toast({ title: t('settings.routing.saved'), variant: 'success' });
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        fieldErrors = err.fieldErrors();
        formError = localizeApiErrorWithCode(err);
      } else {
        formError = localizeError(err);
      }
    } finally {
      saving = false;
    }
  }

  async function toggleEnabled(r: Rule, enabled: boolean) {
    if (busyId) return;
    const hasMatcher = (r.matchFromAddresses?.length || 0) + (r.matchFromDomains?.length || 0) +
      (r.matchListIds?.length || 0) + (r.matchSubjectContains?.length || 0) > 0;
    if (enabled && !r.mailboxId && !hasMatcher && !window.confirm(t('settings.routing.globalMatchConfirm'))) return;
    busyId = r.id;
    try {
      const updated = await api.notifications.updateRule(r.id, {
        enabled,
        mailboxId: r.mailboxId || undefined,
        matchFromAddresses: r.matchFromAddresses || undefined,
        matchFromDomains: r.matchFromDomains || undefined,
        matchListIds: r.matchListIds || undefined,
        matchSubjectContains: r.matchSubjectContains || undefined,
        action: r.action,
        targets: r.action === 'mute' ? undefined : ruleTargets(r)
      });
      rules = rules.map((x) => (x.id === r.id ? { ...x, ...updated, enabled } : x));
      app.toast({ title: enabled ? t('settings.routing.enabled') : t('settings.routing.disabled'), variant: 'success', duration: 1600 });
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      busyId = '';
    }
  }

  async function moveRule(index: number, dir: -1 | 1) {
    if (orderBusy) return;
    const next = index + dir;
    if (next < 0 || next >= rules.length) return;
    const reordered = [...rules];
    const [item] = reordered.splice(index, 1);
    reordered.splice(next, 0, item);
    orderBusy = true;
    try {
      const res = await api.notifications.orderRules(reordered.map((r) => r.id));
      if (res.rules?.length) rules = [...res.rules].sort((a, b) => (a.position || 0) - (b.position || 0));
      else rules = reordered.map((r, i) => ({ ...r, position: i + 1 }));
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      orderBusy = false;
    }
  }

  async function deleteRule() {
    const r = deleteTarget;
    if (!r || deleting) return;
    deleting = true;
    try {
      await api.notifications.deleteRule(r.id);
      deleteOpen = false;
      deleteTarget = null;
      await reloadRules();
      app.toast({ title: t('settings.routing.deleted'), variant: 'success' });
    } catch (err) {
      app.toast({ title: localizeError(err), variant: 'destructive' });
    } finally {
      deleting = false;
    }
  }

  function openPreview() {
    if (!validateRule()) return;
    previewError = '';
    preview = null;
    previewEvent = {
      mailboxId: form.mailboxId || mailboxes[0]?.id || '',
      from: form.matchFromAddresses[0] || (form.matchFromDomains[0] ? `user@${form.matchFromDomains[0]}` : ''),
      listId: form.matchListIds[0] || '',
      subject: form.matchSubjectContains[0] || '',
      unread: true
    };
    previewOpen = true;
  }

  async function runPreview() {
    if (previewing) return;
    previewError = '';
    if (!previewEvent.mailboxId) {
      previewError = t('settings.routing.previewRequiredHint');
      return;
    }
    previewing = true;
    try {
      const input = buildRuleInput();
      preview = await api.notifications.previewRule({
        rule: input,
        ruleId: editingId || undefined,
        event: {
          mailboxId: previewEvent.mailboxId,
          from: previewEvent.from.trim() || undefined,
          listId: previewEvent.listId.trim() || undefined,
          subject: previewEvent.subject.trim() || undefined,
          unread: previewEvent.unread
        }
      });
    } catch (err) {
      previewError = t('settings.routing.previewFailed', { reason: localizeError(err) });
    } finally {
      previewing = false;
    }
  }

  function decisionLabel(d: string, hasDecidingRule = false): string {
    if (d === 'notify') return t('settings.routing.decisionNotify');
    if (d === 'mute') return t('settings.routing.decisionMute');
    if (d === 'none' && hasDecidingRule) return t('settings.routing.decisionNoTarget');
    return t('settings.routing.decisionNone');
  }

  function skipReasonLabel(reason: string): string {
    if (reason === 'disabled') return t('settings.routing.skipDisabled');
    if (reason === 'missing') return t('settings.routing.skipMissing');
    if (reason === 'suppressed') return t('settings.routing.skipSuppressed');
    return reason;
  }

  function actionLabel(a: string): string {
    if (a === 'notify') return t('settings.routing.actionNotify');
    if (a === 'adjust') return t('settings.routing.actionAdjust');
    if (a === 'mute') return t('settings.routing.actionMute');
    return a;
  }

  function privacyLabel(level: string): string {
    const k = `option.${level}`;
    return hasKey(k) ? t(k) : level;
  }

  function targetSummary(targets: RuleTarget[]): string {
    if (targets.length === 0) return '—';
    return targets.map((target) => {
      const name = destinations.find((d) => d.id === target.destinationId)?.name || target.destinationId;
      const parts: string[] = [];
      if (target.priority !== undefined) parts.push(`${t('settings.notifications.priority')} ${target.priority}`);
      if (target.privacyMax) parts.push(privacyLabel(target.privacyMax));
      if (target.titleFormat !== undefined) parts.push(t('settings.routing.customTitle'));
      if (target.disableLink) parts.push(t('settings.routing.linkDisabled'));
      if (target.suppress) parts.push(t('settings.routing.suppressed'));
      return parts.length ? `${name} (${parts.join(', ')})` : name;
    }).join(' · ');
  }

  function ruleDescription(r: Rule | { id?: string; position?: number; action?: string } | null | undefined): string {
    if (!r) return '';
    if ('matchFromAddresses' in (r as Rule)) {
      const full = r as Rule;
      const parts: string[] = [];
      if (full.matchFromAddresses?.length) parts.push(t('settings.routing.conditionFrom', { values: full.matchFromAddresses.join(', ') }));
      if (full.matchFromDomains?.length) parts.push(t('settings.routing.conditionDomain', { values: full.matchFromDomains.join(', ') }));
      if (full.matchListIds?.length) parts.push(t('settings.routing.conditionList', { values: full.matchListIds.join(', ') }));
      if (full.matchSubjectContains?.length) parts.push(t('settings.routing.conditionSubject', { values: full.matchSubjectContains.join(', ') }));
      return parts.join(' · ') || t('settings.routing.anyMatch');
    }
    const p = (r as { position?: number }).position;
    return `${p !== undefined ? `#${p}` : ''} ${actionLabel((r as { action?: string }).action || '')}`.trim();
  }

  function ruleBadges(r: Rule): string[] {
    const out: string[] = [];
    if (r.matchFromAddresses?.length) out.push(t('settings.routing.conditionFrom', { values: r.matchFromAddresses.join(', ') }));
    if (r.matchFromDomains?.length) out.push(t('settings.routing.conditionDomain', { values: r.matchFromDomains.join(', ') }));
    if (r.matchListIds?.length) out.push(t('settings.routing.conditionList', { values: r.matchListIds.join(', ') }));
    if (r.matchSubjectContains?.length) out.push(t('settings.routing.conditionSubject', { values: r.matchSubjectContains.join(', ') }));
    return out;
  }

  function mailboxName(id: string | undefined): string {
    if (!id) return t('settings.routing.mailboxAny');
    return mailboxes.find((m) => m.id === id)?.name || id;
  }

  function featureKey(key: string): string {
    const k = `settings.routing.${key}`;
    return hasKey(k) ? t(k) : key;
  }

  function fieldSummaryErrors(): { key: string; message: string }[] {
    return Object.entries(fieldErrors).map(([key, message]) => ({ key, message: String(message) }));
  }
</script>

<div class="flex flex-col gap-4">
  <div class="flex flex-wrap items-center justify-between gap-2">
    <h2 class="flex items-center gap-1.5 text-sm font-semibold">
      {t('settings.routing.title')}
      <HintTip
        text={`${t('settings.routing.intro')} ${t('settings.routing.fromReaderNote')}`}
        ariaLabel={t('common.helpLabel', { label: t('settings.routing.title') })}
      />
    </h2>
    <div class="flex flex-wrap gap-1.5">
      <Button variant="ghost" size="sm" loading={loading} onclick={loadAll}>{t('common.refresh')}</Button>
      <Button variant="primary" size="sm" onclick={openCreate}><Plus class="size-3.5" aria-hidden="true" /> {t('settings.routing.addRule')}</Button>
    </div>
  </div>

  {#if loadError}
    <Banner variant="destructive">
      {#snippet actions()}<Button variant="outline" size="sm" onclick={loadAll}>{t('common.retry')}</Button>{/snippet}
      <span class="flex-1">{loadError}</span>
    </Banner>
  {:else if loading && rules.length === 0}
    <div class="panel flex items-center gap-2 text-xs text-muted-foreground"><LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" /> {t('common.loading')}</div>
  {:else if rules.length === 0}
    <div class="panel flex flex-col items-center gap-2 py-10 text-center">
      <ListOrdered class="size-6 text-muted-foreground" aria-hidden="true" />
      <p class="text-sm font-semibold">{t('settings.routing.noRules')}</p>
      <Button variant="outline" size="sm" onclick={openCreate}><Plus class="size-3.5" aria-hidden="true" /> {t('settings.routing.addRule')}</Button>
    </div>
  {:else}
    <ol class="flex flex-col gap-2">
      {#each rules as r, i (r.id)}
        {@const matchers = ruleBadges(r)}
        <li class={cn('panel flex flex-col gap-2 p-3', !r.enabled && 'opacity-70')}>
          <div class="flex flex-wrap items-start gap-2">
            <div class="flex flex-col items-center gap-0.5">
              <span class="flex size-6 items-center justify-center rounded-full bg-muted text-xs font-semibold tabular-nums" aria-label={t('settings.routing.position', { position: i + 1 })}>{i + 1}</span>
            </div>
            <div class="min-w-0 flex-1">
              <div class="flex flex-wrap items-center gap-1.5">
                <Badge variant={r.action === 'mute' ? 'secondary' : r.action === 'adjust' ? 'outline' : 'primary'}>
                  {#if r.action === 'mute'}<BellOff class="size-3" aria-hidden="true" />{:else if r.action === 'adjust'}<SlidersHorizontal class="size-3" aria-hidden="true" />{:else}<Bell class="size-3" aria-hidden="true" />{/if}
                  {actionLabel(r.action)}
                </Badge>
                <Badge variant="outline">{t('settings.routing.mailbox')}: {mailboxName(r.mailboxId)}</Badge>
                {#if !r.enabled}<Badge variant="outline">{t('settings.routing.disabled')}</Badge>{/if}
              </div>
              {#if matchers.length === 0}
                <p class="mt-1 text-xs text-muted-foreground">{t('settings.routing.anyMatch')}</p>
              {:else}
                <div class="mt-1.5 flex flex-wrap gap-1">
                  {#each matchers as m, mi (mi)}
                    <span class="max-w-full truncate rounded-full border border-border bg-muted/40 px-2 py-0.5 text-xs">{m}</span>
                  {/each}
                </div>
              {/if}
              {#if r.action === 'notify' || r.action === 'adjust'}
                <p class="mt-1.5 text-xs text-muted-foreground">{t('settings.routing.targets')}: <span class="text-foreground">{targetSummary(ruleTargets(r))}</span></p>
              {/if}
            </div>
            <div class="flex flex-wrap items-center gap-1">
              <div class="flex items-center gap-1.5">
                <Switch checked={r.enabled} disabled={busyId === r.id} ariaLabel={t('settings.routing.enabled')} onCheckedChange={(v) => toggleEnabled(r, v)} />
              </div>
              <IconButton label={t('settings.routing.moveUp')} size="sm" disabled={i === 0 || orderBusy} onclick={() => moveRule(i, -1)}><ArrowUp class="size-3.5" aria-hidden="true" /></IconButton>
              <IconButton label={t('settings.routing.moveDown')} size="sm" disabled={i === rules.length - 1 || orderBusy} onclick={() => moveRule(i, 1)}><ArrowDown class="size-3.5" aria-hidden="true" /></IconButton>
              <Button variant="ghost" size="sm" onclick={() => openEdit(r)}><Pencil class="size-3.5" aria-hidden="true" /> {t('settings.routing.editRule')}</Button>
              <Button variant="ghost" size="sm" onclick={() => { deleteTarget = r; deleteOpen = true; }} aria-label={t('settings.routing.deleteTitle')}><Trash2 class="size-3.5" aria-hidden="true" /></Button>
            </div>
          </div>
        </li>
      {/each}
    </ol>
    <p class="flex items-center gap-1 text-xs text-muted-foreground">
      {t('settings.routing.summaryNotify', { count: rules.filter((r) => r.action === 'notify').length })} · {t('settings.routing.summaryAdjust', { count: rules.filter((r) => r.action === 'adjust').length })} · {t('settings.routing.summaryMute', { count: rules.filter((r) => r.action === 'mute').length })}
      <HintTip text={t('settings.routing.enableRequiresPreview')} ariaLabel={t('common.helpLabel', { label: t('settings.routing.title') })} />
    </p>
  {/if}
</div>

<!-- Rule editor dialog -->
<Dialog
  bind:open={dialogOpen}
  title={editingId ? t('settings.routing.editRule') : t('settings.routing.addRule')}
  size="xl"
  closeOnOutsideClick={false}
>
  <form class="flex flex-col gap-3" onsubmit={(e) => { e.preventDefault(); void saveRule(); }}>
    {#if formError}
      <Banner variant="destructive">{formError}</Banner>
    {/if}
    {#if fieldSummaryErrors().length}
      <Banner variant="destructive">
        <ul class="flex flex-col gap-0.5 text-xs">
          {#each fieldSummaryErrors() as fe (fe.key)}
            <li>{featureKey(fe.key)}: {fe.message}</li>
          {/each}
        </ul>
      </Banner>
    {/if}

    <div class="grid gap-3 sm:grid-cols-3">
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.routing.action')}</span>
        <Select value={form.action} options={actionOptions} ariaLabel={t('settings.routing.action')} onValueChange={(v) => { form.action = v === 'mute' ? 'mute' : v === 'adjust' ? 'adjust' : 'notify'; }} />
      </label>
      <label class="flex flex-col gap-1">
        <span class="label-text">{t('settings.routing.mailbox')}</span>
        <Select value={form.mailboxId} options={mailboxOptions} ariaLabel={t('settings.routing.mailbox')} onValueChange={(v) => { form.mailboxId = v; }} />
      </label>
      <div class="flex flex-col gap-1">
        <span class="label-text">{t('settings.routing.enabled')}</span>
        <div class="flex h-[var(--control-h)] items-center gap-2">
          <Switch checked={form.enabled} ariaLabel={t('settings.routing.enabled')} onCheckedChange={(v) => { form.enabled = v; }} />
        </div>
      </div>
    </div>

    <div class="rounded-lg border border-border p-3">
      <h3 class="flex items-center gap-1 text-xs font-semibold">
        {t('settings.routing.conditions')}
        <HintTip text={t('settings.routing.conditionsHint')} ariaLabel={t('common.helpLabel', { label: t('settings.routing.conditions') })} />
      </h3>

      {#snippet chipEditor(field: ListField, label: string, hint: string, placeholder: string)}
        <div class="flex flex-col gap-1">
          <div class="flex items-center gap-1">
            <label class="label-text" for={`rule-${field}`}>{label}</label>
            <HintTip text={hint} ariaLabel={t('common.helpLabel', { label })} />
          </div>
          <div class="flex min-h-[var(--control-h)] w-full flex-wrap items-center gap-1 rounded-[calc(var(--radius)-2px)] border border-input bg-background px-1.5 py-1 focus-within:outline-1.5 focus-within:outline-offset-[-1px] focus-within:outline-ring">
            {#each form[field] as value, idx (value + idx)}
              <span class="inline-flex max-w-full items-center gap-1 rounded-md border border-border bg-muted py-0.5 pl-2 pr-0.5 text-xs">
                <span class="truncate font-mono">{value}</span>
                <button type="button" class="inline-flex size-5 items-center justify-center rounded hover:bg-accent" aria-label={`${t('common.remove')} ${value}`} onclick={() => removeChip(field, idx)}><X class="size-3" aria-hidden="true" /></button>
              </span>
            {/each}
            <input
              id={`rule-${field}`}
              class="min-w-[8rem] flex-1 bg-transparent px-1 py-0.5 text-sm outline-none placeholder:text-muted-foreground"
              value={chipDrafts[field]}
              {placeholder}
              aria-label={label}
              oninput={(e) => onChipInput(e, field)}
              onkeydown={(e) => onChipKeydown(e, field)}
              onblur={() => addChip(field)}
            />
          </div>
        </div>
      {/snippet}

      <div class="mt-3 grid gap-3 sm:grid-cols-2">
        {@render chipEditor('matchFromAddresses', t('settings.routing.matchFromAddresses'), t('settings.routing.matchFromAddressesHint'), t('settings.routing.matchPlaceholderEmail'))}
        {@render chipEditor('matchFromDomains', t('settings.routing.matchFromDomains'), t('settings.routing.matchFromDomainsHint'), t('settings.routing.matchPlaceholderDomain'))}
        {@render chipEditor('matchListIds', t('settings.routing.matchListIds'), t('settings.routing.matchListIdsHint'), t('settings.routing.matchPlaceholderList'))}
        {@render chipEditor('matchSubjectContains', t('settings.routing.matchSubject'), t('settings.routing.matchSubjectHint'), t('settings.routing.matchPlaceholderSubject'))}
      </div>
    </div>

    {#if form.action === 'notify' || form.action === 'adjust'}
      <div class="rounded-lg border border-border p-3">
        <h3 class="flex items-center gap-1 text-xs font-semibold">
          {t('settings.routing.targets')}
          <HintTip
            text={form.action === 'adjust' ? t('settings.routing.adjustTargetHint') : t('settings.routing.destinationsHint')}
            ariaLabel={t('common.helpLabel', { label: t('settings.routing.targets') })}
          />
        </h3>
        {#if destinations.length === 0}
          <p class="mt-2 rounded-md border border-dashed border-border p-3 text-center text-xs text-muted-foreground">{t('settings.notifications.noDestinations')}</p>
        {:else}
          <div class="mt-2 flex flex-wrap gap-2">
            {#each destinations as d (d.id)}
              <label class={cn('flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-xs', form.targets.some((target) => target.destinationId === d.id) ? 'border-primary/50 bg-accent' : 'border-border')}>
                <Checkbox checked={form.targets.some((target) => target.destinationId === d.id)} ariaLabel={d.name} onCheckedChange={(v) => toggleDestination(d.id, v)} />
                <span class="font-medium">{d.name}</span>
                <span class="text-xs text-muted-foreground">{kindLabel(d.kind)}</span>
              </label>
            {/each}
          </div>
          {#if form.targets.length > 0}
            <div class="mt-3 flex flex-col gap-2">
              {#each form.targets as target (target.destinationId)}
                {@const dest = destinations.find((d) => d.id === target.destinationId)}
                {#if dest}
                  <div class="rounded-md border border-border bg-muted/20 p-2.5">
                    <div class="flex items-center justify-between gap-2">
                      <p class="text-xs font-semibold">{dest.name} <span class="font-normal text-muted-foreground">· {kindLabel(dest.kind)}</span></p>
                      <button type="button" class="inline-flex size-5 items-center justify-center rounded hover:bg-accent" aria-label={`${t('common.remove')} ${dest.name}`} onclick={() => toggleDestination(dest.id, false)}><X class="size-3" aria-hidden="true" /></button>
                    </div>
                    <div class="mt-2 grid gap-2 sm:grid-cols-2">
                      {#if dest.kind === 'ntfy'}
                        <label class="flex flex-col gap-1">
                          <span class="label-text">{t('settings.notifications.priority')}</span>
                          <Select value={target.priority} options={targetPriorityOptions(form.action === 'adjust')} ariaLabel={`${dest.name} ${t('settings.notifications.priority')}`} onValueChange={(v) => { target.priority = v; }} />
                        </label>
                      {/if}
                      <label class="flex flex-col gap-1">
                        <span class="label-text">{t('settings.notifications.privacyMax')}</span>
                        <Select value={target.privacyMax} options={targetPrivacyOptions(form.action === 'adjust')} ariaLabel={`${dest.name} ${t('settings.notifications.privacyMax')}`} onValueChange={(v) => { target.privacyMax = v; }} />
                      </label>
                      {#if dest.kind === 'ntfy' || dest.kind === 'webpush'}
                        <div class="flex flex-col gap-1">
                          <label class="flex items-center gap-2 self-start py-1 text-xs">
                            <Checkbox checked={target.titleOverride} ariaLabel={`${dest.name} ${t('settings.routing.overrideTitleFormat')}`} onCheckedChange={(v) => { target.titleOverride = v; }} />
                            <span>{t('settings.routing.overrideTitleFormat')}</span>
                          </label>
                          {#if target.titleOverride}
                            <Input value={target.titleFormat} placeholder={"{mailbox_label} · {from} · {subject}"} aria-label={`${dest.name} ${t('settings.notifications.titleFormat')}`} oninput={(e) => { target.titleFormat = e.currentTarget.value; }} />
                          {/if}
                        </div>
                      {/if}
                      <label class="flex items-center gap-2 self-center text-xs">
                        <Checkbox checked={target.disableLink} ariaLabel={`${dest.name} ${t('settings.routing.overrideDisableLink')}`} onCheckedChange={(v) => { target.disableLink = v; }} />
                        <span>{t('settings.routing.overrideDisableLink')}</span>
                      </label>
                      {#if form.action === 'adjust'}
                        <label class="flex items-center gap-2 self-center text-xs">
                          <Checkbox checked={target.suppress} ariaLabel={`${dest.name} ${t('settings.routing.overrideSuppress')}`} onCheckedChange={(v) => { target.suppress = v; }} />
                          <span>{t('settings.routing.overrideSuppress')}</span>
                        </label>
                      {/if}
                    </div>
                  </div>
                {/if}
              {/each}
            </div>
          {/if}
        {/if}
      </div>
    {/if}

    <div class="flex flex-wrap justify-between gap-2 border-t border-border pt-3">
      <Button variant="outline" type="button" onclick={openPreview}><Play class="size-3.5" aria-hidden="true" /> {t('settings.routing.preview')}</Button>
      <div class="flex flex-wrap gap-2">
        <Button variant="ghost" type="button" disabled={saving} onclick={() => { dialogOpen = false; }}>{t('common.cancel')}</Button>
        <Button variant="primary" type="submit" loading={saving}>{editingId ? t('settings.routing.saveRule') : t('settings.routing.addRule')}</Button>
      </div>
    </div>
  </form>
</Dialog>

<!-- Dry-run preview dialog -->
<Dialog bind:open={previewOpen} title={t('settings.routing.previewTitle')} description={t('settings.routing.previewIntro')} size="lg" closeOnOutsideClick={false}>
  <div class="flex flex-col gap-3">
    {#if previewError}<Banner variant="destructive">{previewError}</Banner>{/if}
    <div class="rounded-lg border border-border p-3">
      <h3 class="text-xs font-semibold">{t('settings.routing.previewEventTitle')}</h3>
      <div class="mt-2 grid gap-2 sm:grid-cols-2">
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.routing.mailbox')}</span>
          <Select value={previewEvent.mailboxId} options={previewMailboxOptions} placeholder={t('settings.identity.selectMailbox')} ariaLabel={t('settings.routing.mailbox')} onValueChange={(v) => { previewEvent.mailboxId = v; }} />
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.routing.previewFrom')}</span>
          <Input value={previewEvent.from} placeholder="sender@example.com" aria-label={t('settings.routing.previewFrom')} oninput={(e) => { previewEvent.from = e.currentTarget.value; }} />
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.routing.previewListId')}</span>
          <Input value={previewEvent.listId} placeholder="list.example.com" aria-label={t('settings.routing.previewListId')} oninput={(e) => { previewEvent.listId = e.currentTarget.value; }} />
        </label>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.routing.previewSubject')}</span>
          <Input value={previewEvent.subject} aria-label={t('settings.routing.previewSubject')} oninput={(e) => { previewEvent.subject = e.currentTarget.value; }} />
        </label>
        <label class="flex items-center gap-2 text-xs sm:col-span-2">
          <Checkbox checked={previewEvent.unread} onCheckedChange={(v) => { previewEvent.unread = v; }} ariaLabel={t('settings.routing.previewUnread')} />
          <span>{t('settings.routing.previewUnread')}</span>
        </label>
      </div>
      {#if !previewEvent.mailboxId}<p class="field-error mt-2">{t('settings.routing.previewRequiredHint')}</p>{/if}
      <div class="mt-3 flex justify-end">
        <Button variant="primary" size="sm" loading={previewing} onclick={runPreview}><Play class="size-3.5" aria-hidden="true" /> {previewing ? t('settings.routing.previewing') : t('settings.routing.previewRun')}</Button>
      </div>
    </div>

    {#if preview}
      {@const decision = preview.decision}
      <div class={cn('rounded-lg border p-3', decision === 'notify' ? 'border-primary/40 bg-accent/50' : 'border-border bg-muted/25')}>
        <div class="flex flex-wrap items-center gap-2">
          <span class="text-xs font-semibold">{t('settings.routing.previewDecision')}:</span>
          <Badge variant={decision === 'notify' ? 'primary' : decision === 'mute' ? 'secondary' : 'outline'}>
            {#if decision === 'notify'}<Bell class="size-3" aria-hidden="true" />{:else if decision === 'mute'}<BellOff class="size-3" aria-hidden="true" />{/if}
            {decisionLabel(decision, Boolean(preview.decidingRule))}
          </Badge>
        </div>
        <p class="mt-1.5 text-xs text-muted-foreground">{t('settings.routing.decidingRule')}: <span class="text-foreground">{preview.decidingRule ? ruleDescription(preview.decidingRule) : t('settings.routing.decidingRuleNone')}</span></p>
        {#if preview.wouldBeOverriddenBy}
          <div class="mt-2 flex items-start gap-1.5 rounded-md border border-warning-border bg-warning-bg p-2 text-xs text-warning-fg" role="status">
            <TriangleAlert class="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
            <span>{t('settings.routing.higherPriority')}: <strong>{ruleDescription(preview.wouldBeOverriddenBy)}</strong></span>
          </div>
        {:else}
          <p class="mt-1 text-xs text-muted-foreground">{t('settings.routing.higherPriorityNone')}</p>
        {/if}
      </div>

      <div class="grid gap-3 sm:grid-cols-2">
        <section class="rounded-lg border border-border p-3">
          <h3 class="flex items-center gap-1.5 text-xs font-semibold"><CheckCircle2 class="size-3.5 text-success-fg" aria-hidden="true" /> {t('settings.routing.selectedDestinations')}</h3>
          {#if preview.selectedDestinations.length === 0}
            <p class="mt-2 text-xs text-muted-foreground">{t('settings.routing.noSelected')}</p>
          {:else}
            <ul class="mt-2 flex flex-col gap-2">
              {#each preview.selectedDestinations as dest (dest.id)}
                <li class="rounded-md border border-border bg-muted/20 p-2 text-xs">
                  <p class="font-semibold">{dest.name} <span class="font-normal text-muted-foreground">· {dest.privacyMax ? enumLabel('notifications.privacyMax', dest.privacyMax) : ''}</span></p>
                  <div class="mt-0.5 flex flex-wrap gap-x-2 gap-y-0.5 text-muted-foreground">
                    {#if dest.kind === 'ntfy' && typeof dest.priority === 'number' && dest.priority > 0}
                      <span>{t('settings.notifications.priority')}: {dest.priority}</span>
                    {/if}
                    {#if dest.titleFormat}
                      <span>{t('settings.routing.customTitle')}: {dest.titleFormat}</span>
                    {/if}
                    <span>{t('settings.notifications.clickLink')}: {dest.clickLink ? t('common.yes') : t('common.no')}</span>
                  </div>
                  {#if dest.allowedFields?.length}<p class="mt-0.5 text-muted-foreground">{t('settings.routing.payloadFields')}: {dest.allowedFields.join(', ')}</p>{/if}
                  {#if dest.title}<p class="mt-1 font-medium">{t('settings.routing.payloadTitle')}: {dest.title}</p>{/if}
                  {#if dest.body}<p class="mt-0.5 whitespace-pre-wrap text-muted-foreground">{t('settings.routing.payloadBody')}: {dest.body}</p>{/if}
                </li>
              {/each}
            </ul>
          {/if}
        </section>
        <section class="rounded-lg border border-border p-3">
          <h3 class="flex items-center gap-1.5 text-xs font-semibold"><ShieldAlert class="size-3.5 text-muted-foreground" aria-hidden="true" /> {t('settings.routing.skippedTargets')}</h3>
          {#if preview.skippedTargets.length === 0}
            <p class="mt-2 text-xs text-muted-foreground">{t('settings.routing.noSkipped')}</p>
          {:else}
            <ul class="mt-2 flex flex-col gap-1.5">
              {#each preview.skippedTargets as sk (sk.id + sk.reason)}
                <li class="flex items-start justify-between gap-2 rounded-md border border-border p-2 text-xs">
                  <span class="font-medium">{sk.name}</span>
                  <span class="text-right text-muted-foreground">{skipReasonLabel(sk.reason)}</span>
                </li>
              {/each}
            </ul>
          {/if}
        </section>
      </div>

      {#if preview.payloadPreview}
        <section class="rounded-lg border border-border p-3">
          <h3 class="text-xs font-semibold">{t('settings.routing.payloadPreview')}</h3>
          <p class="mt-0.5 text-xs text-muted-foreground">{t('settings.routing.payloadRedacted')}</p>
          {#if preview.payloadPreview.fields?.length}<p class="mt-1.5 text-xs text-muted-foreground">{t('settings.routing.payloadFields')}: {preview.payloadPreview.fields.join(', ')}</p>{/if}
          <pre class="scroll-area mt-2 max-h-48 overflow-auto whitespace-pre-wrap break-all rounded-md border border-border bg-muted/30 p-2 font-mono text-xs">{JSON.stringify(preview.payloadPreview.payload ?? preview.payloadPreview, null, 2)}</pre>
        </section>
      {/if}
    {:else if !previewing}
      <p class="text-center text-xs text-muted-foreground">{t('settings.routing.previewIntro')}</p>
    {/if}
  </div>
</Dialog>

<AlertDialog
  bind:open={deleteOpen}
  title={t('settings.routing.deleteTitle')}
  description={t('settings.routing.deleteBody', { rule: deleteTarget ? ruleDescription(deleteTarget) : '' })}
  confirmLabel={t('common.delete')}
  destructive
  pending={deleting}
  onConfirm={deleteRule}
  onCancel={() => { deleteTarget = null; }}
/>
