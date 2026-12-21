<script lang="ts">
  import { untrack } from 'svelte';
  import type { Component } from 'svelte';
  import type { Folder, MailboxView, PendingListener } from '$lib/api';
  import { t, errorCategory, folderRoleLabel, mailboxStateLabel } from '$lib/i18n/index.svelte';
  import { app } from '$lib/state.svelte';
  import { cn, formatDate, copyText } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import MessageContextMenu, { type ContextMenuItem } from '$lib/components/MessageContextMenu.svelte';
  import {
    Inbox, Send, FileText, Trash2, ShieldAlert, Archive, Folder as FolderIcon, Mail, Pencil, Settings,
    LogOut, Sun, Moon, PanelLeftClose, PanelLeftOpen, Plus, X, Pause, TriangleAlert, Clock, LoaderCircle,
    ChevronDown, MoreHorizontal, AtSign, FolderCog, RefreshCw, Plug, Copy, Mailbox, BellRing, Activity
  } from '@lucide/svelte';

  type ShortcutSection = 'connections' | 'notifications' | 'maintenance';

  let {
    mailboxes = [],
    status = null,
    mailboxId = '',
    folderId = '',
    folderRole = 'inbox',
    filter = 'all',
    dateFormat = 'yyyy-MM-dd HH:mm',
    timeZone = '',
    draftCount = 0,
    loading = false,
    failed = false,
    onretry,
    mobile = false,
    collapsed = false,
    draftsSelected = false,
    onclose,
    oncollapse,
    onunified,
    ondrafts,
    onmailbox,
    onfolder,
    oncompose,
    onsearch,
    onconnect,
    onshortcut,
    onsettings,
    onlogout,
    onresumeWorkers,
    oneditidentity,
    oneditfolders,
    onrefreshmailbox,
    onmailboxconnection
  }: {
    mailboxes: MailboxView[];
    status: { workersPaused?: boolean; pendingListener?: PendingListener | null } | null;
    mailboxId: string;
    folderId: string;
    folderRole: string;
    filter: string;
    dateFormat: string;
    timeZone: string;
    draftCount?: number;
    loading?: boolean;
    failed?: boolean;
    onretry: () => void;
    mobile?: boolean;
    collapsed?: boolean;
    draftsSelected?: boolean;
    onclose?: () => void;
    oncollapse?: () => void;
    onunified: () => void;
    ondrafts: () => void;
    onmailbox: (m: MailboxView, filter?: string) => void;
    onfolder: (m: MailboxView, f: Folder) => void;
    oncompose: () => void;
    onsearch?: () => void;
    onconnect: () => void;
    onshortcut: (section: ShortcutSection) => void;
    onsettings: () => void;
    onlogout: () => void;
    onresumeWorkers: () => void;
    oneditidentity?: (m: MailboxView) => void;
    oneditfolders?: (m: MailboxView) => void;
    onrefreshmailbox?: (m: MailboxView) => void;
    onmailboxconnection?: (m: MailboxView) => void;
  } = $props();

  const EXPANDED_STORAGE_KEY = 'mail.expandedMailboxes.v1';

  function readStoredExpanded(): string[] | null {
    try {
      const raw = sessionStorage.getItem(EXPANDED_STORAGE_KEY);
      if (raw === null) return null;
      const parsed = JSON.parse(raw);
      if (Array.isArray(parsed)) return parsed.filter((v): v is string => typeof v === 'string');
    } catch {
      // Storage unavailable or malformed — treat as no stored state.
    }
    return null;
  }

  const initialExpanded = untrack(() => {
    const stored = readStoredExpanded();
    if (stored !== null) return { ids: stored, seeded: true };
    return { ids: mailboxId ? [mailboxId] : [], seeded: Boolean(mailboxId) };
  });

  let resuming = $state(false);
  let expandedIds = $state<string[]>(initialExpanded.ids);
  let expansionSeeded = initialExpanded.seeded;
  let menuOpen = $state(false);
  let menuMailboxId = $state('');
  let menuX = $state(0);
  let menuY = $state(0);
  let menuTrigger = $state<HTMLElement | null>(null);

  $effect(() => {
    if (!expansionSeeded && mailboxId) {
      expansionSeeded = true;
      if (!expandedIds.includes(mailboxId)) expandedIds = [...expandedIds, mailboxId];
    }
  });

  $effect(() => {
    if (!expansionSeeded && expandedIds.length === 0) return;
    try {
      sessionStorage.setItem(EXPANDED_STORAGE_KEY, JSON.stringify(expandedIds));
    } catch {
      // Storage unavailable — expansion still works in memory.
    }
  });

  const unifiedSelected = $derived(!draftsSelected && !mailboxId && !folderId);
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
    if (draftsSelected) return false;
    if (mailboxId !== m.id) return false;
    if (folderId) return folderId === f.id;
    return folderRole === 'inbox' && f.role === 'inbox';
  }

  function mailboxName(m: MailboxView): string {
    return (m.name || '').trim() || m.email;
  }

  function showMailboxEmail(m: MailboxView): boolean {
    const email = (m.email || '').trim();
    return Boolean(email) && email.toLowerCase() !== mailboxName(m).toLowerCase();
  }

  function isExpanded(id: string): boolean {
    return expandedIds.includes(id);
  }

  function toggleExpanded(id: string) {
    expansionSeeded = true;
    expandedIds = isExpanded(id) ? expandedIds.filter((v) => v !== id) : [...expandedIds, id];
  }

  const menuMailbox = $derived(mailboxes.find((m) => m.id === menuMailboxId) || null);

  const menuItems = $derived.by<ContextMenuItem[]>(() => {
    const m = menuMailbox;
    if (!m) return [];
    const items: ContextMenuItem[] = [];
    if (oneditidentity) {
      items.push({
        id: 'edit-identity',
        label: t('mailbox.menuEditIdentity'),
        icon: AtSign,
        onSelect: () => oneditidentity?.(m)
      });
    }
    if (oneditfolders) {
      items.push({
        id: 'edit-folders',
        label: t('mailbox.menuEditFolders'),
        icon: FolderCog,
        onSelect: () => oneditfolders?.(m)
      });
    }
    if (onrefreshmailbox) {
      items.push({
        id: 'refresh',
        label: t('mailbox.menuRefresh'),
        icon: RefreshCw,
        separatorBefore: items.length > 0,
        onSelect: () => onrefreshmailbox?.(m)
      });
    }
    if (onmailboxconnection) {
      items.push({
        id: 'connection',
        label: t('mailbox.menuConnection'),
        icon: Plug,
        onSelect: () => onmailboxconnection?.(m)
      });
    }
    items.push({
      id: 'copy-email',
      label: t('mailbox.menuCopyEmail'),
      icon: Copy,
      separatorBefore: items.length > 0,
      onSelect: () => { void copyEmail(m); }
    });
    return items;
  });

  async function copyEmail(m: MailboxView) {
    const ok = await copyText(m.email);
    if (ok) app.toast({ title: t('mailbox.emailCopied'), variant: 'success' });
    else app.toast({ title: t('common.copyFailed'), variant: 'destructive' });
  }

  function openMenuAt(m: MailboxView, x: number, y: number, trigger: HTMLElement | null) {
    menuMailboxId = m.id;
    menuX = x;
    menuY = y;
    menuTrigger = trigger;
    menuOpen = true;
  }

  function openMenuFromButton(m: MailboxView, event: MouseEvent) {
    event.preventDefault();
    event.stopPropagation();
    if (menuOpen && menuMailboxId === m.id) {
      closeMenu();
      return;
    }
    const el = event.currentTarget instanceof HTMLElement ? event.currentTarget : null;
    const rect = el?.getBoundingClientRect();
    openMenuAt(m, rect ? rect.left : event.clientX, rect ? rect.bottom + 4 : event.clientY, el);
  }

  function openMenuFromContext(m: MailboxView, event: MouseEvent) {
    event.preventDefault();
    openMenuAt(m, event.clientX, event.clientY, null);
  }

  function closeMenu() {
    menuOpen = false;
    menuMailboxId = '';
    menuTrigger = null;
  }

  function onMenuClose() {
    menuMailboxId = '';
    menuTrigger = null;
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
        <IconButton label={t('sidebar.drafts')} active={draftsSelected} onclick={ondrafts} className="rail-btn">
          <FileText class="size-4" aria-hidden="true" />
          {#if draftCount > 0}<span class="rail-badge">{badgeCount(draftCount)}</span>{/if}
        </IconButton>
        <IconButton label={t('sidebar.compose')} onclick={oncompose} className="rail-btn">
          <Pencil class="size-4" aria-hidden="true" />
        </IconButton>
      </nav>
      {#if mailboxes.length === 0}
        <div class="rail-divider" aria-hidden="true"></div>
        {#if loading}
          <span class="rail-loading" role="status" aria-label={t('common.loading')}>
            <LoaderCircle class="size-4 animate-spin" aria-hidden="true" />
          </span>
        {:else if failed}
          <IconButton label={t('common.retry')} onclick={onretry} className="rail-btn">
            <RefreshCw class="size-4" aria-hidden="true" />
          </IconButton>
        {:else}
          <IconButton label={t('sidebar.connectMailbox')} onclick={onconnect} className="rail-btn">
            <Plus class="size-4" aria-hidden="true" />
          </IconButton>
        {/if}
      {:else}
        <div class="rail-divider" aria-hidden="true"></div>
        {#each mailboxes as m (m.id)}
          {@const unread = mailboxUnread(m)}
          <IconButton
            label={t('sidebar.selectMailbox', { name: mailboxName(m) })}
            active={mailboxId === m.id}
            onclick={() => onmailbox(m)}
            oncontextmenu={(event: MouseEvent) => openMenuFromContext(m, event)}
            className="rail-btn"
          >
            <span class="avatar avatar-sm" aria-hidden="true">{mailboxName(m).slice(0, 1).toUpperCase()}</span>
            {#if unread > 0}<span class="rail-badge">{badgeCount(unread)}</span>{/if}
            {#if m.state !== 'active'}
              <span class={cn('rail-state-dot', m.state === 'error' && 'error')} aria-hidden="true"></span>
            {/if}
          </IconButton>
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
      <IconButton label={t('sidebar.manageMailboxes')} size="sm" onclick={() => onshortcut('connections')}>
        <Mailbox class="size-4" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('sidebar.notificationSettings')} size="sm" onclick={() => onshortcut('notifications')}>
        <BellRing class="size-4" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('sidebar.maintenance')} size="sm" onclick={() => onshortcut('maintenance')}>
        <Activity class="size-4" aria-hidden="true" />
      </IconButton>
      <div class="rail-divider" aria-hidden="true"></div>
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
      <button
        type="button"
        class={cn('nav-item', draftsSelected && 'active')}
        aria-current={draftsSelected ? 'page' : undefined}
        onclick={ondrafts}
      >
        <FileText class="size-4 shrink-0" aria-hidden="true" />
        <span class="min-w-0 flex-1 truncate">{t('sidebar.drafts')}</span>
        {#if draftCount > 0}<span class="count">{badgeCount(draftCount)}</span>{/if}
      </button>
    </nav>

    {#if mailboxes.length === 0 && loading}
      <div class="mx-2 mt-1 flex items-center justify-center gap-2 rounded-[var(--radius)] px-3 py-4 text-xs text-muted-foreground" role="status">
        <LoaderCircle class="size-3.5 animate-spin" aria-hidden="true" />
        <span>{t('common.loading')}</span>
      </div>
    {:else if mailboxes.length === 0 && failed}
      <div class="mx-2 px-3 py-4 text-center text-sm" role="alert">
        <p>{t('list.errorTitle')}</p>
        <Button variant="outline" size="sm" className="mt-3" onclick={onretry}>{t('common.retry')}</Button>
      </div>
    {:else if mailboxes.length === 0}
      <div class="mx-2 mt-1 rounded-[var(--radius)] px-3 py-4 text-center">
        <p class="text-[0.875rem] font-medium">{t('sidebar.noMailboxes')}</p>
        <p class="mt-1 text-xs leading-relaxed text-muted-foreground">{t('sidebar.noMailboxesHint')}</p>
        <Button variant="outline" size="sm" className="mt-3" onclick={onconnect}>{t('sidebar.connectMailbox')}</Button>
      </div>
    {:else}
      <span class="sidebar-section-label">{t('sidebar.mailboxes')}</span>
      {#each mailboxes as m (m.id)}
        {@const unread = mailboxUnread(m)}
        {@const expanded = isExpanded(m.id)}
        {@const name = mailboxName(m)}
        {@const showEmail = showMailboxEmail(m)}
        <section class="sidebar-mailbox">
          <div
            class={cn('account-btn group mailbox-row', !draftsSelected && mailboxId === m.id && 'active')}
          >
            <button
              type="button"
              class="mailbox-main"
              onclick={() => onmailbox(m)}
              oncontextmenu={(event) => openMenuFromContext(m, event)}
              aria-label={t('sidebar.selectMailbox', { name })}
              title={showEmail ? `${name} · ${m.email}` : name}
              aria-current={!draftsSelected && mailboxId === m.id && !folderId ? 'page' : undefined}
            >
              <span class="account-text">
                <span class="account-name" title={name}>{name}</span>
                {#if showEmail}
                  <span class="account-sub" title={m.email}>{m.email}</span>
                {/if}
              </span>
              {#if unread > 0}<span class="count">{unread}</span>{/if}
              {#if m.possibleGap}
                <span class="shrink-0 text-warning-fg" title={t('sidebar.possibleGap', { note: m.gapNote || '' })} aria-label={t('sidebar.possibleGap', { note: m.gapNote || '' })} role="img">
                  <TriangleAlert class="size-3.5" aria-hidden="true" />
                </span>
              {/if}
            </button>
            <button
              type="button"
              class="mailbox-action mailbox-more"
              aria-label={`${t('mailbox.menuLabel')} · ${name}`}
              title={t('mailbox.menuLabel')}
              aria-haspopup="menu"
              aria-expanded={menuOpen && menuMailboxId === m.id}
              onclick={(event) => openMenuFromButton(m, event)}
              oncontextmenu={(event) => openMenuFromContext(m, event)}
            >
              <MoreHorizontal class="size-4" aria-hidden="true" />
            </button>
            <button
              type="button"
              class="mailbox-action mailbox-chevron"
              aria-label={expanded ? t('mailbox.collapseFolders', { mailbox: name }) : t('mailbox.expandFolders', { mailbox: name })}
              title={expanded ? t('mailbox.collapseFolders', { mailbox: name }) : t('mailbox.expandFolders', { mailbox: name })}
              aria-expanded={expanded}
              aria-controls={`mailbox-folders-${m.id}`}
              onclick={() => toggleExpanded(m.id)}
              oncontextmenu={(event) => openMenuFromContext(m, event)}
            >
              <ChevronDown class={cn('size-4 transition-transform', !expanded && '-rotate-90')} aria-hidden="true" />
            </button>
          </div>
          {#if m.state !== 'active'}
            <p class="mailbox-note error">
              {mailboxStateLabel(m.state)}{#if m.lastError} · {errorCategory(m.lastError)}{/if}
            </p>
          {/if}
          {#if expanded}
            <div class="folder-list" id={`mailbox-folders-${m.id}`}>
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

  <div class="sidebar-foot">
    <div class="foot-group">
      <IconButton label={t('sidebar.manageMailboxes')} size="sm" onclick={() => onshortcut('connections')}>
        <Mailbox class="size-4" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('sidebar.notificationSettings')} size="sm" onclick={() => onshortcut('notifications')}>
        <BellRing class="size-4" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('sidebar.maintenance')} size="sm" onclick={() => onshortcut('maintenance')}>
        <Activity class="size-4" aria-hidden="true" />
      </IconButton>
      <IconButton label={t('sidebar.settings')} size="sm" onclick={onsettings}>
        <Settings class="size-4" aria-hidden="true" />
      </IconButton>
    </div>
    <div class="foot-group foot-actions">
      <IconButton label={t('app.themeToggle')} size="sm" onclick={() => app.toggleTheme()}>
        {#if app.isDark}<Sun class="size-3.5" aria-hidden="true" />{:else}<Moon class="size-3.5" aria-hidden="true" />{/if}
      </IconButton>
      <IconButton label={t('app.logout')} size="sm" onclick={onlogout}>
        <LogOut class="size-3.5" aria-hidden="true" />
      </IconButton>
    </div>
  </div>
  {/if}

</aside>

<MessageContextMenu
  bind:open={menuOpen}
  x={menuX}
  y={menuY}
  label={t('mailbox.menuLabel')}
  items={menuItems}
  trigger={menuTrigger}
  onclose={onMenuClose}
/>

<style>
    .mailbox-row {
      position: relative;
      gap: 0.25rem;
      padding-right: 0.375rem;
      cursor: default;
    }
    .mailbox-row:focus-within {
      border-color: var(--ring);
    }
    .mailbox-main {
      display: flex;
      align-items: center;
      gap: 0.25rem;
      flex: 1 1 auto;
      min-width: 0;
      min-height: 30px;
      padding: 0.125rem 1.5rem 0.125rem 0.125rem;
      border: 0;
      border-radius: var(--radius-sm);
      background: transparent;
      color: inherit;
      text-align: left;
      cursor: pointer;
      transition: background-color var(--dur) var(--ease);
    }
    .mailbox-main:hover {
      background: color-mix(in oklab, var(--foreground) 6%, transparent);
    }
    .mailbox-main:focus-visible {
      outline: 2px solid var(--ring);
      outline-offset: 2px;
    }
    .mailbox-action {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      flex: 0 0 auto;
      width: 28px;
      height: 28px;
      border: 0;
      border-radius: var(--radius-sm);
      background: transparent;
      color: var(--muted-foreground);
      cursor: pointer;
      transition: background-color var(--dur) var(--ease), color var(--dur) var(--ease), opacity var(--dur) var(--ease);
    }
    .mailbox-action:hover {
      background: color-mix(in oklab, var(--foreground) 10%, transparent);
      color: var(--foreground);
    }
    .mailbox-action:focus-visible {
      outline: 2px solid var(--ring);
      outline-offset: 1px;
      color: var(--foreground);
    }
    .mailbox-more {
      position: absolute;
      right: 2.375rem;
      top: 50%;
      width: 24px;
      height: 28px;
      transform: translateY(-50%);
    }
    .rail-loading {
      display: flex;
      align-items: center;
      justify-content: center;
      width: 36px;
      height: 36px;
      margin: 0 auto;
      color: var(--muted-foreground);
    }
    @media (max-width: 639px) {
      .mailbox-action {
        width: 32px;
        height: 32px;
      }
      .mailbox-more {
        width: 26px;
        height: 30px;
        right: 2.625rem;
      }
    }
</style>
