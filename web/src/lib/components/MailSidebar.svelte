<script lang="ts">
  import type { Component } from 'svelte';
  import type { Folder, MailboxView, StatusResponse } from '$lib/api';
  import { t, errorCategory, folderRoleLabel, mailboxStateLabel } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { cn, formatDate } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import {
    Inbox, Send, FileText, Trash2, ShieldAlert, Archive, Folder as FolderIcon, Mail, Pencil, Settings,
    LogOut, Sun, Moon, RefreshCw, PanelLeftClose, PanelLeftOpen, Plus, X, Pause, TriangleAlert, Clock, LoaderCircle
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
    collapsed = false,
    syncing = false,
    onclose,
    oncollapse,
    onunified,
    onmailbox,
    onfolder,
    oncompose,
    onsearch,
    onconnect,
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
    collapsed?: boolean;
    syncing?: boolean;
    onclose?: () => void;
    oncollapse?: () => void;
    onunified: () => void;
    onmailbox: (m: MailboxView, filter?: string) => void;
    onfolder: (m: MailboxView, f: Folder) => void;
    oncompose: () => void;
    onsearch?: () => void;
    onconnect: () => void;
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
  const problemMailboxes = $derived(mailboxes.filter((m) => m.state !== 'active'));
  const gapMailboxes = $derived(mailboxes.filter((m) => m.possibleGap));
  const railSync = $derived.by(() => {
    if (selectedMailbox) {
      return {
        dot: stateDotClass(selectedMailbox.state),
        label: mailboxStateLabel(selectedMailbox.state),
        title: syncTitle(selectedMailbox)
      };
    }
    const problems = problemMailboxes.map((m) => `${m.name}: ${mailboxStateLabel(m.state)}`);
    const gaps = gapMailboxes.map((m) => `${m.name}: ${t('sidebar.possibleGap', { note: m.gapNote || '' })}`);
    const warn = problems.length > 0 || gaps.length > 0;
    return {
      dot: warn ? 'warn' : '',
      label: warn ? t('sidebar.syncStatus') : mailboxStateLabel('active'),
      title: [...problems, ...gaps].join('\n') || undefined
    };
  });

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

  function stateDotClass(state: string): string {
    switch (state) {
      case 'needs_reauth': return 'warn';
      case 'error': return 'error';
      default: return '';
    }
  }

  function folderCountText(f: Folder): string {
    if ((f.unreadCount || 0) > 0) return String(f.unreadCount);
    return '';
  }

  function badgeCount(n: number): string {
    return n > 99 ? '99+' : String(n);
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

  function mailboxUnread(m: MailboxView): number {
    return (m.folders || []).find((f) => f.role === 'inbox')?.unreadCount || 0;
  }

  function folderSelected(m: MailboxView, f: Folder): boolean {
    if (mailboxId !== m.id) return false;
    if (folderId) return folderId === f.id;
    return folderRole === 'inbox' && f.role === 'inbox';
  }

  function lastSuccessText(m: MailboxView): string {
    return m.lastSuccessAt ? formatDate(m.lastSuccessAt, dateFormat, timeZone) : t('settings.maintenance.never');
  }

  function syncTitle(m: MailboxView): string {
    return [
      t('sidebar.lastSuccess', { time: lastSuccessText(m) }),
      t('sidebar.nextCheck', { time: m.nextRunAt ? formatDate(m.nextRunAt, dateFormat, timeZone) : t('settings.maintenance.never') })
    ].join('\n');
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

<aside class={cn('sidebar', collapsed && 'collapsed')} data-filter={filter} aria-label={t('sidebar.mailboxes')}>
  {#if collapsed}
    <div class="rail-head">
      {#if oncollapse}
        <IconButton label={t('app.expandSidebar')} size="sm" onclick={() => oncollapse?.()}>
          <PanelLeftOpen class="size-4" aria-hidden="true" />
        </IconButton>
      {/if}
    </div>
    <div class="rail-body scroll-area">
      <nav class="rail-group" aria-label={t('sidebar.folders')}>
        <IconButton label={t('sidebar.unifiedInbox')} active={unifiedSelected} onclick={onunified} className="rail-btn">
          <Inbox class="size-4" aria-hidden="true" />
          {#if unifiedUnread > 0}<span class="rail-badge">{badgeCount(unifiedUnread)}</span>{/if}
        </IconButton>
        <IconButton label={t('sidebar.compose')} onclick={oncompose} className="rail-btn">
          <Pencil class="size-4" aria-hidden="true" />
        </IconButton>
      </nav>
      {#if mailboxes.length === 0}
        <div class="rail-divider" aria-hidden="true"></div>
        <IconButton label={t('sidebar.connectMailbox')} onclick={onconnect} className="rail-btn">
          <Plus class="size-4" aria-hidden="true" />
        </IconButton>
      {:else}
        <div class="rail-divider" aria-hidden="true"></div>
        {#each mailboxes as m (m.id)}
          {@const unread = mailboxUnread(m)}
          <IconButton
            label={t('sidebar.selectMailbox', { name: m.name })}
            active={mailboxId === m.id && !folderId}
            onclick={() => onmailbox(m)}
            className="rail-btn"
          >
            <span class="avatar avatar-sm" aria-hidden="true">{m.name.slice(0, 1).toUpperCase()}</span>
            {#if unread > 0}<span class="rail-badge">{badgeCount(unread)}</span>{/if}
            {#if m.state !== 'active'}
              <span class={cn('rail-state-dot', m.state === 'error' && 'error')} aria-hidden="true"></span>
            {/if}
          </IconButton>
          {#if mailboxId === m.id}
            {#each sortedFolders(m) as f (f.id)}
              {@const FIcon = folderIcon(f.role)}
              {@const countText = folderCountText(f)}
              <IconButton label={folderName(f)} active={folderSelected(m, f)} onclick={() => onfolder(m, f)} className="rail-btn">
                <FIcon class="size-4" aria-hidden="true" />
                {#if countText}<span class="rail-badge">{badgeCount(Number(countText))}</span>{/if}
              </IconButton>
            {/each}
          {/if}
        {/each}
      {/if}
      {#if pending || workersPaused}
        <div class="rail-divider" aria-hidden="true"></div>
      {/if}
      {#if pending}
        <IconButton label={t('sidebar.pendingListener')} onclick={onsettings} className="rail-btn rail-warn">
          <Clock class="size-4" aria-hidden="true" />
        </IconButton>
      {/if}
      {#if workersPaused}
        <IconButton
          label={`${t('sidebar.workersPaused')} · ${t('sidebar.resume')}`}
          disabled={resuming}
          onclick={resumeWorkers}
          className="rail-btn rail-warn"
        >
          {#if resuming}<LoaderCircle class="size-4 animate-spin" aria-hidden="true" />{:else}<Pause class="size-4" aria-hidden="true" />{/if}
        </IconButton>
      {/if}
    </div>
    <div class="rail-foot">
      <div class="rail-status">
        {#if onrefresh}
          <IconButton label={syncing ? t('sidebar.refreshing') : t('sidebar.refresh')} size="sm" disabled={syncing} onclick={onrefresh} className="rail-btn">
            {#if syncing}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<RefreshCw class="size-3.5" aria-hidden="true" />{/if}
          </IconButton>
        {/if}
        <span class={cn('status-dot', railSync.dot)} role="img" aria-label={railSync.label} title={railSync.title}></span>
      </div>
      <IconButton label={t('sidebar.settings')} size="sm" onclick={onsettings}>
        <Settings class="size-4" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('app.themeToggle')} size="sm" onclick={() => app.toggleTheme()}>
        {#if app.isDark}<Sun class="size-3.5" aria-hidden="true" />{:else}<Moon class="size-3.5" aria-hidden="true" />{/if}
      </IconButton>
      <IconButton label={t('app.logout')} size="sm" onclick={onlogout}>
        <LogOut class="size-3.5" aria-hidden="true" />
      </IconButton>
    </div>
  {:else}
  <div class="sidebar-head">
    <span class="brand">
      <span class="brand-mark"><Mail class="size-4" aria-hidden="true" /></span>
      <span>{t('common.appName')}</span>
    </span>
    <span class="spacer"></span>
    {#if mobile}
      <IconButton label={t('app.closeMenu')} size="sm" onclick={() => onclose?.()}>
        <X class="size-4" aria-hidden="true" />
      </IconButton>
    {:else if oncollapse}
      <IconButton label={t('app.collapseSidebar')} size="sm" onclick={() => oncollapse?.()}>
        <PanelLeftClose class="size-4" aria-hidden="true" />
      </IconButton>
    {/if}
    <IconButton label={t('sidebar.compose')} size="sm" onclick={oncompose}>
      <Pencil class="size-4" aria-hidden="true" />
    </IconButton>
  </div>

  <div class="sidebar-body scroll-area">
    <nav class="nav" aria-label={t('sidebar.folders')}>
      <button
        type="button"
        class={cn('nav-item', unifiedSelected && 'active')}
        aria-current={unifiedSelected ? 'page' : undefined}
        onclick={onunified}
      >
        <Inbox class="size-4 shrink-0" aria-hidden="true" />
        <span class="min-w-0 flex-1 truncate">{t('sidebar.unifiedInbox')}</span>
        {#if unifiedUnread > 0}<span class="count">{unifiedUnread}</span>{/if}
      </button>
    </nav>

    {#if mailboxes.length === 0}
      <div class="mx-2 mt-1 rounded-[var(--radius)] px-3 py-4 text-center">
        <p class="text-[0.875rem] font-medium">{t('sidebar.noMailboxes')}</p>
        <p class="mt-1 text-xs leading-relaxed text-muted-foreground">{t('sidebar.noMailboxesHint')}</p>
        <Button variant="outline" size="sm" className="mt-3" onclick={onconnect}>{t('sidebar.connectMailbox')}</Button>
      </div>
    {:else}
      <span class="sidebar-section-label">{t('sidebar.mailboxes')}</span>
      {#each mailboxes as m (m.id)}
        {@const unread = mailboxUnread(m)}
        <section class="sidebar-mailbox">
          <button
            type="button"
            class={cn('account-btn', mailboxId === m.id && 'active')}
            onclick={() => onmailbox(m)}
            aria-label={t('sidebar.selectMailbox', { name: m.name })}
            aria-current={mailboxId === m.id && !folderId ? 'page' : undefined}
          >
            <span class="avatar avatar-sm" aria-hidden="true">{m.name.slice(0, 1).toUpperCase()}</span>
            <span class="account-text">
              <span class="account-name">{m.name}</span>
              <span class="account-sub">{m.email}</span>
            </span>
            {#if unread > 0}<span class="count">{unread}</span>{/if}
            {#if m.possibleGap}
              <span class="shrink-0 text-warning-fg" title={t('sidebar.possibleGap', { note: m.gapNote || '' })} aria-label={t('sidebar.possibleGap', { note: m.gapNote || '' })} role="img">
                <TriangleAlert class="size-3.5" aria-hidden="true" />
              </span>
            {/if}
          </button>
          {#if m.state !== 'active'}
            <p class="mailbox-note error">
              {mailboxStateLabel(m.state)}{#if m.lastError} · {errorCategory(m.lastError)}{/if}
            </p>
          {/if}
          {#if mailboxId === m.id}
            <div class="folder-list">
              {#each sortedFolders(m) as f (f.id)}
                {@const FIcon = folderIcon(f.role)}
                {@const countText = folderCountText(f)}
                <button
                  type="button"
                  class={cn('nav-item', folderSelected(m, f) && 'active')}
                  aria-current={folderSelected(m, f) ? 'page' : undefined}
                  onclick={() => onfolder(m, f)}
                >
                  <FIcon class="size-4 shrink-0 opacity-80" aria-hidden="true" />
                  <span class="min-w-0 flex-1 truncate">{folderName(f)}</span>
                  {#if countText}<span class="count">{countText}</span>{/if}
                </button>
              {/each}
            </div>
          {/if}
        </section>
      {/each}
    {/if}
  </div>

  {#if pending}
    <a
      href="/settings/server"
      class="sidebar-warning block"
      onclick={(e) => { e.preventDefault(); onsettings(); }}
    >
      <span class="flex items-center gap-1 font-medium"><Clock class="size-3.5" aria-hidden="true" /> {t('sidebar.pendingListener')}</span>
      <span class="mt-0.5 block">{t('sidebar.pendingListenerNote', { time: formatDate(pending.deadline || '', dateFormat, timeZone) })}</span>
    </a>
  {/if}
  {#if workersPaused}
    <div class="sidebar-warning">
      <p class="flex items-center gap-1 font-medium"><Pause class="size-3.5" aria-hidden="true" /> {t('sidebar.workersPaused')}</p>
      <p class="mt-0.5">{t('sidebar.workersPausedNote')}</p>
      <Button variant="outline" size="sm" className="mt-2" loading={resuming} onclick={resumeWorkers}>{t('sidebar.resume')}</Button>
    </div>
  {/if}

  {#if mailboxes.length > 0}
    {#if selectedMailbox}
      <div class="sync-card" title={syncTitle(selectedMailbox)}>
        <span class={cn('status-dot', stateDotClass(selectedMailbox.state))} aria-hidden="true"></span>
        <span class="sync-label">{syncing ? t('sidebar.refreshing') : mailboxStateLabel(selectedMailbox.state)}</span>
        <span class="sync-time truncate">{lastSuccessText(selectedMailbox)}</span>
        {#if onrefresh}
          <IconButton label={syncing ? t('sidebar.refreshing') : t('sidebar.refresh')} size="sm" disabled={syncing} onclick={onrefresh}>
            {#if syncing}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<RefreshCw class="size-3.5" aria-hidden="true" />{/if}
          </IconButton>
        {/if}
      </div>
    {:else}
      <div class="sync-card" title={gapMailboxes.map((m) => `${m.name}: ${t('sidebar.possibleGap', { note: m.gapNote || '' })}`).join('\n') || undefined}>
        <span class={cn('status-dot', problemMailboxes.length > 0 || gapMailboxes.length > 0 ? 'warn' : '')} aria-hidden="true"></span>
        <span class="sync-label">{syncing ? t('sidebar.refreshing') : (problemMailboxes.length === 0 && gapMailboxes.length === 0 ? mailboxStateLabel('active') : t('sidebar.syncStatus'))}</span>
        {#if onrefresh}
          <span class="spacer"></span>
          <IconButton label={syncing ? t('sidebar.refreshing') : t('sidebar.refresh')} size="sm" disabled={syncing} onclick={onrefresh}>
            {#if syncing}<LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />{:else}<RefreshCw class="size-3.5" aria-hidden="true" />{/if}
          </IconButton>
        {/if}
      </div>
      {#if problemMailboxes.length > 0}
        <div class="sync-card !block !py-2">
          {#each problemMailboxes as m (m.id)}
            <div class="flex items-center justify-between gap-2 text-xs">
              <span class="truncate text-muted-foreground">{m.name}</span>
              <span class={cn('inline-flex shrink-0 items-center gap-1', m.state === 'error' ? 'text-destructive' : 'text-warning-fg')}>
                <span class={cn('status-dot', m.state === 'error' ? 'error' : 'warn')} aria-hidden="true"></span>{mailboxStateLabel(m.state)}
              </span>
            </div>
          {/each}
        </div>
      {/if}
    {/if}
  {/if}

  <div class="sidebar-foot">
    <IconButton label={t('sidebar.settings')} size="sm" onclick={onsettings}>
      <Settings class="size-4" aria-hidden="true" />
    </IconButton>
    <span class="spacer"></span>
    <IconButton label={t('app.themeToggle')} size="sm" onclick={() => app.toggleTheme()}>
      {#if app.isDark}<Sun class="size-3.5" aria-hidden="true" />{:else}<Moon class="size-3.5" aria-hidden="true" />{/if}
    </IconButton>
    <IconButton label={t('app.logout')} size="sm" onclick={onlogout}>
      <LogOut class="size-3.5" aria-hidden="true" />
    </IconButton>
  </div>
  {/if}
</aside>
