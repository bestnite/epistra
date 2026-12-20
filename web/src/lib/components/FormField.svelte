<script lang="ts">
  import type { Snippet } from 'svelte';
  import { cn } from '$lib/utils';

  let {
    label,
    id,
    error = '',
    hint = '',
    required = false,
    className = '',
    children
  }: {
    label: string;
    id?: string;
    error?: string;
    hint?: string;
    required?: boolean;
    className?: string;
    children?: Snippet;
  } = $props();
</script>

<div class={cn('flex flex-col gap-1', className)}>
  <label for={id} class="label-text">
    {label}
    {#if required}<span class="text-destructive" aria-hidden="true">*</span>{/if}
  </label>
  {@render children?.()}
  {#if hint}<p class="hint-text">{hint}</p>{/if}
  {#if error}<p class="field-error" role="alert">{error}</p>{/if}
</div>
