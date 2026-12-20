<script lang="ts">
  import type { Component } from 'svelte';
  import type { Folder, MailboxView, StatusResponse } from '$lib/api';
  import { t, errorCategory, folderRoleLabel, mailboxStateLabel } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { cn, formatDate } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Badge from '$lib/components/ui/Badge.svelte';
  import {
    Inbox, Send, FileText, Trash2, ShieldAlert, Archive, Folder as FolderIcon, Mail, Search, Pencil, Settings,
    LogOut, Sun, Moon, RefreshCw, PanelLeftClose, X, CircleCheck, CircleAlert,
    Pause, TriangleAlert, Clock, Star, LoaderCircle
  } from '@lucide/svelte';

  let {
    mailboxes = [],
    status = null,
    mailboxId = '',
    folderId = '',
    folderRole = 'inbox',
    filter = 'all',
    dateFormat = 'yyyy-MM-dd HH:mm',
    timeZone = '',
    mobile = false,
    onclose,
    oncollapse,
    onunified,
    onmailbox,
    onfolder,
    oncompose,
    onsearch,
    onsettings,
    onlogout,
    onresumeWorkers,
    onrefresh
  }: {
    mailboxes: MailboxView[];
    status: StatusResponse | null;
    mailboxId: string;
    folderId: string;
    folderRole: string;
    filter: string;
    dateFormat: string;
    timeZone: string;
    mobile?: boolean;
    onclose?: () => void;
    oncollapse?: () => void;
    onunified: () => void;
    onmailbox: (m: MailboxView, filter?: string) => void;
    onfolder: (m: MailboxView, f: Folder) => void;
    oncompose: () => void;
    onsearch: () => void;
    onsettings: () => void;
    onlogout: () => void;
    onresumeWorkers: () => void;
    onrefresh?: () => void;
  } = $props();

  let resuming = $state(false);

  const unifiedSelected = $derived(!mailboxId && !folderId);
  const selectedMailbox = $derived(mailboxes.find((m) => m.id === mailboxId) || null);
  const unifiedUnread = $derived.by(() => {
    let total = 0;
    for (const m of mailboxes) {
      const inbox = (m.folders || []).find((f) => f.role === 'inbox');
      if (inbox) total += inbox.unreadCount || 0;
    }
    return total;
  });
  const workersPaused = $derived(Boolean(status?.workersPaused));
  const pending = $derived(status?.pendingListener || null);

  function folderIcon(role: string): Component {
    switch (role) {
      case 'inbox': return Inbox;
      case 'sent': return Send;
      case 'drafts': return FileText;
      case 'trash': return Trash2;
      case 'junk': return ShieldAlert;
      case 'archive': return Archive;
      default: return FolderIcon;
    }
  }

  function stateIcon(state: string): Component {
    switch (state) {
      case 'active': return CircleCheck;
      case 'paused': return Pause;
      case 'needs_reauth': return TriangleAlert;
      case 'error': return CircleAlert;
      default: return Mail;
    }
  }

  function stateClass(state: string): string {
    switch (state) {
      case 'active': return 'text-success-fg';
      case 'paused': return 'text-muted-foreground';
      case 'needs_reauth': return 'text-warning-fg';
      case 'error': return 'text-destructive';
      default: return 'text-muted-foreground';
    }
  }

  function folderCountText(f: Folder): string {
    if (!f.countsKnown) return t('sidebar.recentCounts', { count: f.unreadCount || f.totalCount || 0 });
    return String(f.unreadCount > 0 ? f.unreadCount : f.totalCount || 0);
  }

  function folderName(f: Folder): string {
    if (f.role && f.role !== 'other' && ['inbox', 'sent', 'drafts', 'trash', 'junk', 'archive'].includes(f.role)) {
      return folderRoleLabel(f.role);
    }
    return f.name;
  }

  function sortedFolders(m: MailboxView): Folder[] {
    return [...(m.folders || [])].sort((a, b) => (a.sortOrder || 0) - (b.sortOrder || 0) || a.name.localeCompare(b.name));
  }

  function folderSelected(m: MailboxView, f: Folder): boolean {
    return mailboxId === m.id && (folderId === f.id || (!folderId && folderRole === f.role && f.role === 'inbox' && false));
  }

  async function resumeWorkers() {
    if (resuming) return;
    resuming = true;
    try {
      onresumeWorkers();
    } finally {
      resuming = false;
    }
  }
</script>

<aside class="flex h-full min-h-0 w-full flex-col border-r border-sidebar-border bg-sidebar text-sidebar-foreground" aria-label={t('sidebar.mailboxes')}>
  <div class="flex items-center gap-2 px-3 pt-3 pb-2">
    <div class="flex size-7 items-center justify-center rounded-md bg-sidebar-primary text-sidebar-primary-foreground">
      <Mail class="size-4" aria-hidden="true" />
    </div>
    <span class="text-sm font-semibold tracking-tight">{t('common.appName')}</span>
    <div class="ml-auto flex items-center gap-0.5">
      {#if mobile}
        <IconButton label={t('app.closeMenu')} size="sm" onclick={() => onclose?.()}>
          <X class="size-4" aria-hidden="true" />
        </IconButton>
      {:else if oncollapse}
        <IconButton label={t('app.collapseSidebar')} size="sm" onclick={() => oncollapse?.()}>
          <PanelLeftClose class="size-4" aria-hidden="true" />
        </IconButton>
      {/if}
    </div>
  </div>

  <div class="flex flex-col gap-1.5 px-3 pb-2">
    <Button variant="primary" className="w-full justify-center" onclick={oncompose}>
      <Pencil class="size-4" aria-hidden="true" /> {t('sidebar.compose')}
    </Button>
    <div class="flex gap-1.5">
      <Button variant="outline" size="sm" className="flex-1 justify-center" onclick={onsearch}>
        <Search class="size-3.5" aria-hidden="true" /> {t('sidebar.search')}
      </Button>
      <Button variant="outline" size="sm" className="flex-1 justify-center" onclick={onsettings}>
        <Settings class="size-3.5" aria-hidden="true" /> {t('sidebar.settings')}
      </Button>
    </div>
  </div>

  <div class="scroll-area min-h-0 flex-1 px-2 pb-2">
    <!-- Unified Inbox -->
    <button
      type="button"
      class={cn(
        'flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-[13px] transition-colors hover:bg-sidebar-accent',
        unifiedSelected && 'bg-sidebar-accent font-semibold text-sidebar-accent-foreground'
      )}
      aria-current={unifiedSelected ? 'page' : undefined}
      onclick={onunified}
    >
      <Inbox class="size-4 shrink-0" aria-hidden="true" />
      <span class="min-w-0 flex-1 truncate">{t('sidebar.unifiedInbox')}</span>
      {#if unifiedUnread > 0}
        <span class="rounded-full bg-sidebar-primary px-1.5 py-0.5 text-[10px] font-semibold tabular-nums text-sidebar-primary-foreground">{unifiedUnread}</span>
      {/if}
    </button>

    {#if mailboxes.length === 0}
      <div class="mt-3 rounded-md border border-dashed border-sidebar-border px-3 py-3 text-center">
        <p class="text-xs font-medium">{t('sidebar.noMailboxes')}</p>
        <p class="mt-1 text-[11px] leading-relaxed text-muted-foreground">{t('sidebar.noMailboxesHint')}</p>
        <Button variant="outline" size="sm" className="mt-2" onclick={onsettings}>{t('sidebar.connectMailbox')}</Button>
      </div>
    {:else}
      <div class="mt-3 flex items-center justify-between px-2 pb-1">
        <span class="text-[10.5px] font-semibold uppercase tracking-wide text-muted-foreground">{t('sidebar.mailboxes')}</span>
        {#if onrefresh}
          <IconButton label={t('sidebar.refresh')} size="sm" onclick={onrefresh}>
            <RefreshCw class="size-3.5" aria-hidden="true" />
          </IconButton>
        {/if}
      </div>
      {#each mailboxes as m (m.id)}
        {@const StateIcon = stateIcon(m.state)}
        {@const inboxSelected = mailboxId === m.id && !folderId && folderRole === 'inbox'}
        <section class="mb-2">
          <div class={cn('flex items-center gap-1 rounded-md px-1.5 py-1 hover:bg-sidebar-accent/70', inboxSelected && filter === 'all' && 'bg-sidebar-accent/70')}>
            <button type="button" class="flex min-w-0 flex-1 items-center gap-1.5 text-left" onclick={() => onmailbox(m)} aria-label={t('sidebar.selectMailbox', { name: m.name })} aria-current={inboxSelected && filter === 'all' ? 'page' : undefined}>
              <StateIcon class={cn('size-3.5 shrink-0', stateClass(m.state))} aria-hidden="true" />
              <span class="min-w-0 flex-1">
                <span class="block truncate text-xs font-semibold">{m.name}</span>
                <span class="block truncate text-[10.5px] text-muted-foreground">{m.email}</span>
              </span>
            </button>
            <IconButton
              label={t('sidebar.filterUnread')}
              size="sm"
              active={mailboxId === m.id && !folderId && filter === 'unread'}
              onclick={() => onmailbox(m, 'unread')}
            >
              <Mail class="size-3.5" aria-hidden="true" />
            </IconButton>
            <IconButton
              label={t('sidebar.filterFlagged')}
              size="sm"
              active={mailboxId === m.id && !folderId && filter === 'flagged'}
              onclick={() => onmailbox(m, 'flagged')}
            >
              <Star class="size-3.5" aria-hidden="true" />
            </IconButton>
          </div>
          {#if m.state !== 'active'}
            <p class="ml-5 mt-0.5 text-[10.5px] text-muted-foreground">
              {mailboxStateLabel(m.state)}{#if m.lastError} · {errorCategory(m.lastError)}{/if}
            </p>
          {/if}
          {#if m.possibleGap}
            <p class="ml-5 mt-0.5 flex items-start gap-1 text-[10.5px] text-warning-fg"><TriangleAlert class="mt-0.5 size-3 shrink-0" aria-hidden="true" /><span>{t('sidebar.possibleGap', { note: m.gapNote || '' })}</span></p>
          {/if}
          <div class="mt-0.5 flex flex-col">
            {#each sortedFolders(m) as f (f.id)}
              {@const FIcon = folderIcon(f.role)}
              <button
                type="button"
                class={cn(
                  'flex items-center gap-1.5 rounded-md py-1 pl-4 pr-2 text-left text-xs transition-colors hover:bg-sidebar-accent',
                  folderSelected(m, f) && 'bg-sidebar-accent font-semibold text-sidebar-accent-foreground'
                )}
                aria-current={folderSelected(m, f) ? 'page' : undefined}
                onclick={() => onfolder(m, f)}
              >
                <FIcon class="size-3.5 shrink-0 opacity-80" aria-hidden="true" />
                <span class="min-w-0 flex-1 truncate">{folderName(f)}</span>
                <span class={cn('shrink-0 text-[10.5px] tabular-nums', f.countsKnown ? 'text-muted-foreground' : 'text-muted-foreground/80')}>{folderCountText(f)}</span>
              </button>
            {/each}
          </div>
        </section>
      {/each}
      <p class="px-2 pt-1 text-[10px] leading-snug text-muted-foreground/80">{t('sidebar.recentListNote')}</p>
    {/if}
  </div>

  <!-- Status footer -->
  <div class="shrink-0 border-t border-sidebar-border bg-sidebar/95 p-2.5">
    {#if pending}
      <a
        href="/settings/server"
        class="mb-2 block rounded-md border border-warning-border bg-warning-bg p-2 text-[11px] text-warning-fg hover:opacity-90"
        onclick={(e) => { e.preventDefault(); onsettings(); }}
      >
        <span class="flex items-center gap-1 font-semibold"><Clock class="size-3.5" aria-hidden="true" /> {t('sidebar.pendingListener')}</span>
        <span class="mt-0.5 block leading-snug">{t('sidebar.pendingListenerNote', { time: formatDate(pending.deadline || '', dateFormat, timeZone) })}</span>
      </a>
    {/if}
    {#if workersPaused}
      <div class="mb-2 rounded-md border border-warning-border bg-warning-bg p-2 text-[11px] text-warning-fg">
        <p class="flex items-center gap-1 font-semibold"><Pause class="size-3.5" aria-hidden="true" /> {t('sidebar.workersPaused')}</p>
        <p class="mt-0.5 leading-snug">{t('sidebar.workersPausedNote')}</p>
        <Button variant="outline" size="sm" className="mt-1.5" loading={resuming} onclick={resumeWorkers}>{t('sidebar.resume')}</Button>
      </div>
    {/if}

    {#if selectedMailbox}
      <div class="rounded-md border border-sidebar-border bg-background/60 p-2 text-[10.5px] leading-relaxed">
        <div class="flex items-center justify-between gap-2">
          <span class="font-semibold">{t('sidebar.syncStatus')}</span>
          <span class={cn('inline-flex items-center gap-1 font-medium', stateClass(selectedMailbox.state))}>
            {mailboxStateLabel(selectedMailbox.state)}
          </span>
        </div>
        <p class="mt-0.5 text-muted-foreground">{t('sidebar.lastSuccess', { time: selectedMailbox.lastSuccessAt ? formatDate(selectedMailbox.lastSuccessAt, dateFormat, timeZone) : t('settings.maintenance.never') })}</p>
        <p class="text-muted-foreground">{t('sidebar.nextCheck', { time: selectedMailbox.nextRunAt ? formatDate(selectedMailbox.nextRunAt, dateFormat, timeZone) : t('settings.maintenance.never') })}</p>
        {#if selectedMailbox.lastError}<p class="mt-0.5 text-destructive">{t('sidebar.error', { category: errorCategory(selectedMailbox.lastError) })}</p>{/if}
        {#if selectedMailbox.possibleGap}<p class="mt-0.5 text-warning-fg">{t('sidebar.possibleGap', { note: selectedMailbox.gapNote || '' })}</p>{/if}
        {#if selectedMailbox.state === 'paused'}<p class="mt-0.5 text-muted-foreground">{t('sidebar.paused')}</p>{/if}
      </div>
    {:else if mailboxes.length > 0}
      <div class="rounded-md border border-sidebar-border bg-background/60 p-2 text-[10.5px] leading-relaxed">
        <p class="mb-1 font-semibold">{t('sidebar.syncStatus')}</p>
        {#each mailboxes as m (m.id)}
          <div class="flex items-center justify-between gap-2">
            <span class="truncate text-muted-foreground">{m.name}</span>
            <span class={cn('inline-flex shrink-0 items-center gap-1', stateClass(m.state))}>
              <span class="size-1.5 rounded-full bg-current" aria-hidden="true"></span>{mailboxStateLabel(m.state)}
            </span>
          </div>
          {#if m.possibleGap}<p class="text-warning-fg">{t('sidebar.possibleGap', { note: m.gapNote || '' })}</p>{/if}
        {/each}
      </div>
    {/if}

    <div class="mt-2 flex items-center justify-between gap-1">
      <span class="truncate text-[10.5px] text-muted-foreground">{t('app.signedInAs')}</span>
      <div class="flex items-center gap-0.5">
        <IconButton label={t('app.themeToggle')} size="sm" onclick={() => app.toggleTheme()}>
          {#if app.isDark}<Sun class="size-3.5" aria-hidden="true" />{:else}<Moon class="size-3.5" aria-hidden="true" />{/if}
        </IconButton>
        <IconButton label={t('app.logout')} size="sm" onclick={onlogout}>
          <LogOut class="size-3.5" aria-hidden="true" />
        </IconButton>
      </div>
    </div>
  </div>
</aside>
