<script lang="ts">
  import { tick } from 'svelte';
  import { ApiError, api, type Folder, type MailboxView } from '$lib/api';
  import { t, localizeError, localizeApiErrorWithCode, folderRoleLabel, providerName } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { resources } from '$lib/resources.svelte';
  import { router } from '$lib/router.svelte';
  import { cn } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import Input from '$lib/components/ui/Input.svelte';
  import Select from '$lib/components/ui/Select.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';
  import Banner from '$lib/components/ui/Banner.svelte';
  import { Save, RefreshCw, CircleAlert, FolderTree, LoaderCircle } from '@lucide/svelte';

  const MAPPABLE_ROLES = ['inbox', 'sent', 'drafts', 'trash', 'junk', 'archive'] as const;

  let {
    mailboxes = [],
    mailboxId = '',
    onChanged,
    dirty = $bindable(false)
  }: {
    mailboxes: MailboxView[];
    mailboxId?: string;
    onChanged: () => void | Promise<void>;
    dirty?: boolean;
  } = $props();

  let name = $state('');
  let displayName = $state('');
  let sortOrder = $state(0);
  let sentPolicy = $state('provider');
  let sentFolderId = $state('');
  let folderMapping = $state<Record<string, string>>({});
  let folders = $state<Folder[]>([]);
  let foldersLoading = $state(false);
  let foldersError = $state('');
  let saving = $state(false);
  let saveError = $state('');
  let fieldErrors = $state<Record<string, string>>({});
  let baseline = $state('');
  let loadedFor = $state('');
  let lastMailboxKey = '';
  let lastFocusKey = '';

  const mailbox = $derived(mailboxes.find((m) => m.id === mailboxId) || null);
  const isImap = $derived(mailbox?.provider === 'imap');
  const snapshot = $derived(JSON.stringify({ name, displayName, sortOrder, sentPolicy, sentFolderId, folderMapping }));
  const focusParam = $derived(router.route.query.get('focus') || '');

  $effect(() => {
    dirty = Boolean(mailboxId) && loadedFor === mailboxId && snapshot !== baseline;
  });

  $effect(() => {
    const mb = mailbox;
    const mid = mailboxId;
    if (!mid) {
      loadedFor = '';
      lastMailboxKey = '';
      return;
    }
    if (!mb) return;
    const key = `${mb.id}|${mb.updatedAt || ''}`;
    if (loadedFor === mid && lastMailboxKey === key) return;
    initFromMailbox(mb);
    lastMailboxKey = key;
    loadedFor = mid;
    void loadFolders(mb, false);
  });

  $effect(() => {
    const focus = focusParam;
    if (!focus) {
      lastFocusKey = '';
      return;
    }
    const mid = mailboxId;
    const ready = Boolean(mailbox) && loadedFor === mid;
    if (!mid || !ready) return;
    const key = `${mid}:${focus}`;
    if (lastFocusKey === key) return;
    lastFocusKey = key;
    void tick().then(() => {
      if (`${mailboxId}:${focusParam}` !== key) return;
      if (focus === 'identity') {
        const section = document.getElementById('identity-profile');
        section?.scrollIntoView?.({ block: 'start' });
        const input = document.getElementById('identity-name') as HTMLInputElement | null;
        input?.focus({ preventScroll: true });
      } else if (focus === 'folders') {
        const section = document.getElementById('identity-folders');
        section?.scrollIntoView?.({ block: 'start' });
        section?.focus({ preventScroll: true });
      }
    });
  });

  function normalizeMapping(raw: Record<string, string> | undefined): Record<string, string> {
    const out: Record<string, string> = {};
    if (raw) {
      for (const role of MAPPABLE_ROLES) {
        if (raw[role]) out[role] = raw[role];
      }
    }
    return out;
  }

  function deriveMappingFromFolders(list: Folder[]): Record<string, string> {
    const out: Record<string, string> = {};
    for (const f of list) {
      if (f.role && MAPPABLE_ROLES.includes(f.role as (typeof MAPPABLE_ROLES)[number]) && !out[f.role]) {
        out[f.role] = f.providerId || f.id;
      }
    }
    return out;
  }

  function initFromMailbox(mb: MailboxView) {
    name = mb.name || '';
    displayName = mb.displayName || '';
    sortOrder = typeof mb.sortOrder === 'number' ? mb.sortOrder : 0;
    const cfg = (mb.config || {}) as {
      sentPolicy?: string;
      sentFolderId?: string;
      folderMapping?: Record<string, string>;
      imap?: { sentPolicy?: string; sentFolderId?: string };
    };
    const policy = mb.provider !== 'imap' ? 'provider' : cfg.sentPolicy || cfg.imap?.sentPolicy || 'server';
    sentPolicy = policy;
    sentFolderId = cfg.sentFolderId || cfg.imap?.sentFolderId || '';
    folderMapping = normalizeMapping(cfg.folderMapping);
    folders = mb.folders || [];
    saveError = '';
    fieldErrors = {};
    baseline = JSON.stringify({ name, displayName, sortOrder, sentPolicy, sentFolderId, folderMapping });
  }

  async function loadFolders(mb: MailboxView, toast: boolean) {
    foldersLoading = true;
    foldersError = '';
    try {
      const nextFolders = await resources.getFolders(mb.id, toast);
      if (mb.id !== mailboxId) return;
      folders = nextFolders;
      if (Object.keys(folderMapping).length === 0) {
        const derived = deriveMappingFromFolders(folders);
        if (Object.keys(derived).length) {
          folderMapping = derived;
          baseline = JSON.stringify({ name, displayName, sortOrder, sentPolicy, sentFolderId, folderMapping });
        }
      } else {
        // Keep only mappings that still exist in the refreshed folder list.
        const ids = new Set(folders.map((f) => f.providerId || f.id));
        const next: Record<string, string> = {};
        for (const [role, target] of Object.entries(folderMapping)) {
          if (!target || ids.has(target)) next[role] = target;
        }
        folderMapping = next;
      }
      if (toast) app.toast({ title: t('settings.identity.foldersRefresh'), variant: 'success', duration: 1800 });
    } catch (err) {
      if (mb.id === mailboxId) foldersError = localizeError(err);
    } finally {
      if (mb.id === mailboxId) foldersLoading = false;
    }
  }

  function folderOptions(role: string) {
    const opts = [{ value: '', label: t('settings.identity.folderNone') }];
    for (const f of folders) {
      const id = f.providerId || f.id;
      opts.push({ value: id, label: f.name || f.providerId || f.id });
    }
    return opts;
  }

  const sentFolderOptions = $derived.by(() => {
    const opts = [{ value: '', label: t('settings.identity.folderNone') }];
    for (const f of folders) {
      const id = f.providerId || f.id;
      const name = f.name || id;
      const roleLabel = f.role && f.role !== 'other' ? folderRoleLabel(f.role) : '';
      opts.push({ value: id, label: roleLabel && roleLabel !== name ? `${name} · ${roleLabel}` : name });
    }
    return opts;
  });

  async function save() {
    if (!mailbox || saving) return;
    saveError = '';
    fieldErrors = {};
    const errs: Record<string, string> = {};
    if (!name.trim()) errs.name = t('common.required');
    if (!Number.isInteger(Number(sortOrder))) errs.sortOrder = t('settings.invalidNumber', { min: 0, max: 9999 });
    if (Object.keys(errs).length) {
      fieldErrors = errs;
      return;
    }
    saving = true;
    try {
      const cleanMapping: Record<string, string> = {};
      for (const [role, target] of Object.entries(folderMapping)) if (target) cleanMapping[role] = target;
      const payload: Record<string, unknown> = {
        name: name.trim(),
        displayName: displayName.trim(),
        sortOrder: Number(sortOrder),
        folderMapping: cleanMapping
      };
      if (isImap) {
        payload.sentPolicy = sentPolicy;
        payload.sentFolderId = sentPolicy === 'append' ? sentFolderId || undefined : undefined;
      }
      const updated = await api.mailboxes.patch(mailbox.id, payload);
      if (updated && updated.id) {
        folders = updated.folders || folders;
      }
      await onChanged();
      // Parent reload replaces the mailbox object; force init on next run.
      lastMailboxKey = '';
      loadedFor = '';
      app.toast({ title: t('settings.identity.saved'), variant: 'success' });
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        fieldErrors = err.fieldErrors();
        saveError = localizeApiErrorWithCode(err);
      } else {
        saveError = localizeError(err);
      }
    } finally {
      saving = false;
    }
  }

  function resetChanges() {
    if (mailbox) {
      initFromMailbox(mailbox);
      baseline = JSON.stringify({ name, displayName, sortOrder, sentPolicy, sentFolderId, folderMapping });
    }
  }

  function mappingCount(mapping: Record<string, string>): number {
    return Object.values(mapping).filter(Boolean).length;
  }
</script>

{#if !mailboxId}
  <div class="panel flex flex-col items-center gap-2 py-10 text-center">
    <FolderTree class="size-6 text-muted-foreground" aria-hidden="true" />
    <div class="flex items-center gap-1.5">
      <p class="text-sm font-medium">{t('settings.identity.selectMailbox')}</p>
      <HintTip text={`${t('settings.identity.folderMapping')} · ${t('settings.mailboxOverridesHint')}`} ariaLabel={t('common.helpLabel', { label: t('settings.identity.selectMailbox') })} />
    </div>
  </div>
{:else if !mailbox}
  <Banner variant="warning">
    {#snippet icon()}<CircleAlert class="size-4" aria-hidden="true" />{/snippet}
    <span>{t('settings.identity.noMailboxes')}</span>
  </Banner>
{:else}
  <div class="flex flex-col gap-4">
    <section class="panel" id="identity-profile">
      <div class="flex flex-wrap items-start justify-between gap-2">
        <h2 class="text-sm font-semibold">{t('settings.identity.title')}</h2>
        <div class="flex flex-wrap items-center gap-1.5">
          <Badge variant="outline">{providerName(mailbox.provider)}</Badge>
        </div>
      </div>
      {#if saveError}<Banner variant="destructive" className="mt-3">{saveError}</Banner>{/if}
      <div class="mt-3 grid gap-3 sm:grid-cols-2">
        <div class="flex flex-col gap-1">
          <div class="flex items-center gap-1.5">
            <label class="label-text" for="identity-name">{t('settings.identity.name')}</label>
            <HintTip text={t('settings.identity.mailboxNameHint')} ariaLabel={t('common.helpLabel', { label: t('settings.identity.name') })} />
          </div>
          <Input id="identity-name" bind:value={name} invalid={Boolean(fieldErrors.name)} aria-label={t('settings.identity.name')} />
          {#if fieldErrors.name}<p class="field-error">{fieldErrors.name}</p>{/if}
        </div>
        <label class="flex flex-col gap-1">
          <span class="label-text">{t('settings.identity.email')}</span>
          <Input value={mailbox.email} disabled aria-label={t('settings.identity.email')} />
        </label>
        <div class="flex flex-col gap-1">
          <div class="flex items-center gap-1.5">
            <label class="label-text" for="identity-display-name">{t('settings.identity.displayName')}</label>
            <HintTip text={t('settings.identity.displayNameHint')} ariaLabel={t('common.helpLabel', { label: t('settings.identity.displayName') })} />
          </div>
          <Input id="identity-display-name" bind:value={displayName} aria-label={t('settings.identity.displayName')} />
        </div>
        <div class="flex flex-col gap-1">
          <div class="flex items-center gap-1.5">
            <label class="label-text" for="identity-sort-order">{t('settings.identity.sortOrder')}</label>
            <HintTip text={t('settings.identity.sortHint')} ariaLabel={t('common.helpLabel', { label: t('settings.identity.sortOrder') })} />
          </div>
          <Input id="identity-sort-order" type="number" step={1} bind:value={sortOrder} invalid={Boolean(fieldErrors.sortOrder)} aria-label={t('settings.identity.sortOrder')} />
          {#if fieldErrors.sortOrder}<p class="field-error">{fieldErrors.sortOrder}</p>{/if}
        </div>
      </div>
    </section>

    <section class="panel outline-none" id="identity-folders" tabindex="-1">
      <div class="flex flex-wrap items-start justify-between gap-2">
        <h2 class="flex items-center gap-1.5 text-sm font-semibold">
          {t('settings.identity.folderMapping')}
          <HintTip text={t('settings.connections.folderMappingHint')} ariaLabel={t('common.helpLabel', { label: t('settings.identity.folderMapping') })} />
        </h2>
        <div class="flex flex-wrap items-center gap-1.5">
          <Badge variant="outline">{t('settings.identity.folderMappedCount', { count: mappingCount(folderMapping) })}</Badge>
          <Button variant="outline" size="sm" loading={foldersLoading} onclick={() => loadFolders(mailbox, true)}>
            {#if !foldersLoading}<RefreshCw class="size-3.5" aria-hidden="true" />{/if}
            {t('settings.identity.foldersRefresh')}
          </Button>
        </div>
      </div>
      {#if !isImap}
        <Banner className="mt-3">{t('settings.identity.providerManaged')}</Banner>
      {/if}
      {#if foldersError}<Banner variant="destructive" className="mt-3">{foldersError}</Banner>{/if}
      {#if foldersLoading && folders.length === 0}
        <div class="mt-3 flex flex-col gap-2"><Skeleton className="h-9 w-full" /><Skeleton className="h-9 w-full" /><Skeleton className="h-9 w-full" /></div>
      {:else if folders.length === 0}
        <div class="mt-3 rounded-md border border-dashed border-border p-4 text-center text-xs text-muted-foreground">{t('settings.identity.folderEmpty')}</div>
      {:else}
        <div class="mt-3 overflow-hidden rounded-lg border border-border">
          <div class="grid grid-cols-[1fr_1fr] gap-2 border-b border-border bg-muted/35 px-3 py-1.5 text-xs font-semibold uppercase tracking-wide text-muted-foreground">
            <span>{t('settings.identity.folderRole')}</span>
            <span>{t('settings.identity.folderTarget')}</span>
          </div>
          {#each MAPPABLE_ROLES as role (role)}
            {@const current = folderMapping[role] || ''}
            {@const valid = folders.some((f) => (f.providerId || f.id) === current)}
            <div class="grid grid-cols-[1fr_1fr] items-center gap-2 border-b border-border px-3 py-2 last:border-b-0">
              <div>
                <p class="text-xs font-medium">{folderRoleLabel(role)}</p>
                <p class="text-xs text-muted-foreground">{current && valid ? t('settings.identity.mappedBadge') : t('settings.identity.folderUnmapped')}</p>
              </div>
              <div>
                <Select
                  className="w-full"
                  value={valid ? current : ''}
                  options={folderOptions(role)}
                  ariaLabel={`${folderRoleLabel(role)} · ${t('settings.identity.folderTarget')}`}
                  onValueChange={(v) => { folderMapping = { ...folderMapping, [role]: v }; }}
                />
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </section>

    {#if isImap}
      <section class="panel">
        <h2 class="text-sm font-semibold">{t('settings.identity.sentTitle')}</h2>
        <div class="mt-3 grid gap-3 sm:grid-cols-2">
          <div class="flex flex-col gap-1">
            <div class="flex items-center gap-1.5">
              <span class="label-text">{t('settings.identity.sentPolicy')}</span>
              <HintTip text={`${t('settings.identity.sentPolicyProvider')} / ${t('settings.identity.sentFolderAppendHint')}`} ariaLabel={t('common.helpLabel', { label: t('settings.identity.sentPolicy') })} />
            </div>
            <Select
              value={sentPolicy}
              options={[
                { value: 'server', label: t('option.server') },
                { value: 'append', label: t('option.append') }
              ]}
              ariaLabel={t('settings.identity.sentPolicy')}
              onValueChange={(v) => { sentPolicy = v; }}
            />
          </div>
          <label class="flex flex-col gap-1">
            <span class="label-text">{t('settings.identity.sentFolderId')}</span>
            <Select
              value={sentFolderId}
              options={sentFolderOptions}
              disabled={sentPolicy !== 'append'}
              ariaLabel={t('settings.identity.sentFolderId')}
              onValueChange={(v) => { sentFolderId = v; }}
            />
          </label>
        </div>
      </section>
    {/if}

    <div class="flex flex-wrap items-center justify-end gap-2">
      {#if snapshot !== baseline}
        <Button variant="ghost" size="sm" disabled={saving} onclick={resetChanges}>{t('settings.discardChanges')}</Button>
      {/if}
      <Button variant="primary" loading={saving} disabled={snapshot === baseline} onclick={save}>
        {#if !saving}<Save class="size-4" aria-hidden="true" />{/if}
        {saving ? t('settings.savingSection') : t('settings.identity.save')}
      </Button>
    </div>
  </div>
{/if}
