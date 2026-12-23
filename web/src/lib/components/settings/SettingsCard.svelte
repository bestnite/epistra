<script lang="ts">
  import type { Snippet } from 'svelte';
  import { cn } from '$lib/utils';
  import { t } from '$lib/i18n/index.svelte';
  import HintTip from '$lib/components/ui/HintTip.svelte';

  let {
    id = '',
    title = '',
    help = '',
    description = '',
    icon,
    actions,
    head,
    children,
    footer,
    bodyClass = '',
    class: className = ''
  }: {
    id?: string;
    title?: string;
    help?: string;
    description?: string;
    icon?: Snippet;
    actions?: Snippet;
    head?: Snippet;
    children?: Snippet;
    footer?: Snippet;
    bodyClass?: string;
    class?: string;
  } = $props();
</script>

<section {id} class={cn('settings-card', className)}>
  {#if head}
    {@render head()}
  {:else if title}
    <div class="card-head">
      <div class="min-w-0">
        <h2 class="card-title flex items-center gap-1.5">
          {#if icon}{@render icon()}{/if}
          {title}
          {#if help}
            <HintTip text={help} ariaLabel={t('common.helpLabel', { label: title })} />
          {/if}
        </h2>
        {#if description}<p class="card-desc">{description}</p>{/if}
      </div>
      {#if actions}<div class="card-head-actions">{@render actions()}</div>{/if}
    </div>
  {/if}
  {#if children}
    <div class={cn('card-body', bodyClass)}>
      {@render children()}
    </div>
  {/if}
  {#if footer}
    <div class="settings-card-foot">
      {@render footer()}
    </div>
  {/if}
</section>
