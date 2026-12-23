<script lang="ts">
  import { summaryStore, summaryErrorText } from '$lib/summary.svelte';
  import { t } from '$lib/i18n/index.svelte';
  import { cn } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import IconButton from '$lib/components/ui/IconButton.svelte';
  import Skeleton from '$lib/components/ui/Skeleton.svelte';
  import {
    Sparkles, ChevronDown, ChevronUp, RefreshCw, LoaderCircle, CircleAlert
  } from '@lucide/svelte';

  let { messageId }: { messageId: string } = $props();

  let collapsed = $state(false);
  let lastMessageId = '';

  $effect(() => {
    if (messageId !== lastMessageId) {
      lastMessageId = messageId;
      collapsed = false;
    }
  });

  type Block = { kind: 'list'; items: string[] } | { kind: 'p'; text: string };

  function parseSummary(text: string): Block[] {
    const blocks: Block[] = [];
    let items: string[] = [];
    const flushList = () => {
      if (items.length) {
        blocks.push({ kind: 'list', items });
        items = [];
      }
    };
    for (const raw of text.replace(/\r\n?/g, '\n').split('\n')) {
      const trimmedStart = raw.trimStart();
      if (trimmedStart.startsWith('- ') || trimmedStart.startsWith('* ') || trimmedStart.startsWith('• ')) {
        items.push(trimmedStart.slice(2).trimEnd());
        continue;
      }
      if (!raw.trim()) {
        flushList();
        continue;
      }
      flushList();
      blocks.push({ kind: 'p', text: raw });
    }
    flushList();
    return blocks;
  }

  const entry = $derived(summaryStore.entries[messageId]);
  const generating = $derived(Boolean(entry && (entry.starting || entry.state === 'running')));
  const errorText = $derived(summaryErrorText(entry));
  const visible = $derived(Boolean(
    entry && entry.loaded && entry.available && (
      generating || entry.summary || entry.error || entry.requestError
    )
  ));
  const blocks = $derived(entry?.summary?.text ? parseSummary(entry.summary.text) : []);

  function regenerate() {
    void summaryStore.start(messageId, true);
  }
</script>

{#if visible && entry}
  <section class="rounded-lg border border-border bg-muted/20" aria-label={t('summary.title')}>
    <header class="flex items-center gap-2 px-3 py-2">
      <Sparkles class="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
      <h3 class="min-w-0 flex-1 text-xs font-semibold">{t('summary.title')}</h3>
      <div class="flex shrink-0 items-center gap-0.5">
        <IconButton
          label={collapsed ? t('summary.expand') : t('summary.collapse')}
          size="sm"
          onclick={() => { collapsed = !collapsed; }}
        >
          {#if collapsed}
            <ChevronDown class="size-3.5" aria-hidden="true" />
          {:else}
            <ChevronUp class="size-3.5" aria-hidden="true" />
          {/if}
        </IconButton>
        <IconButton
          label={t('summary.regenerate')}
          size="sm"
          disabled={generating}
          onclick={regenerate}
        >
          <RefreshCw class={cn('size-3.5', generating && 'animate-spin')} aria-hidden="true" />
        </IconButton>
      </div>
    </header>

    {#if !collapsed}
      <div class="border-t border-border px-3 py-2.5">
        {#if generating && !entry.summary}
          <div class="flex items-center gap-2 text-xs text-muted-foreground" role="status">
            <LoaderCircle class="size-3.5 shrink-0 animate-spin" aria-hidden="true" />
            <span>{t('summary.loading')}</span>
          </div>
          <div class="mt-2 flex flex-col gap-1.5">
            <Skeleton className="h-3 w-11/12" />
            <Skeleton className="h-3 w-4/5" />
          </div>
        {:else if entry.summary}
          <div class={cn('flex flex-col gap-1.5', generating && 'opacity-60')}>
            {#each blocks as block, i (i)}
              {#if block.kind === 'list'}
                <ul class="flex list-disc flex-col gap-0.5 pl-5 text-sm leading-relaxed">
                  {#each block.items as item, j (j)}
                    <li class="whitespace-pre-wrap break-words">{item}</li>
                  {/each}
                </ul>
              {:else}
                <p class="whitespace-pre-wrap break-words text-sm leading-relaxed">{block.text}</p>
              {/if}
            {/each}
          </div>
          {#if generating}
            <div class="mt-2 flex items-center gap-1.5 text-xs text-muted-foreground" role="status">
              <LoaderCircle class="size-3.5 shrink-0 animate-spin" aria-hidden="true" />
              <span>{t('summary.loading')}</span>
            </div>
          {/if}
          {#if errorText && !generating}
            <div class="mt-2 flex flex-wrap items-center gap-2 border-t border-border pt-2 text-xs text-destructive" role="alert">
              <CircleAlert class="size-3.5 shrink-0" aria-hidden="true" />
              <span class="min-w-0 flex-1">{errorText}</span>
              <Button variant="ghost" size="sm" onclick={regenerate}>{t('common.retry')}</Button>
            </div>
          {/if}
        {:else if errorText}
          <div class="flex flex-wrap items-center gap-2 text-xs text-destructive" role="alert">
            <CircleAlert class="size-3.5 shrink-0" aria-hidden="true" />
            <span class="min-w-0 flex-1">{errorText}</span>
            <Button variant="ghost" size="sm" disabled={generating} onclick={regenerate}>{t('common.retry')}</Button>
          </div>
        {/if}
      </div>
    {/if}
  </section>
{/if}
