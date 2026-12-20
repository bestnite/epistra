<script lang="ts">
  import { t } from '$lib/i18n/index.svelte';
  import { isEmail, parseAddressList, cn } from '$lib/utils';
  import Input from '$lib/components/ui/Input.svelte';
  import { X } from '@lucide/svelte';

  let {
    value = $bindable<string[]>([]),
    placeholder = '',
    ariaLabel = '',
    id,
    invalidCount = $bindable(0),
    onfirstinvalid
  }: {
    value?: string[];
    placeholder?: string;
    ariaLabel?: string;
    id?: string;
    invalidCount?: number;
    onfirstinvalid?: (token: string) => void;
  } = $props();

  let text = $state('');
  let invalid = $state<string[]>([]);

  $effect(() => {
    invalidCount = invalid.length;
  });

  function commit(raw?: string) {
    const source = raw !== undefined ? raw : text;
    if (!source.trim()) {
      text = '';
      return;
    }
    const tokens = parseAddressList(source);
    const bad: string[] = [];
    const next = [...value];
    for (const tok of tokens) {
      if (isEmail(tok)) {
        const clean = tok.trim();
        if (!next.includes(clean)) next.push(clean);
      } else {
        bad.push(tok);
      }
    }
    if (next.length !== value.length) value = next;
    if (bad.length) {
      invalid = [...invalid, ...bad];
      onfirstinvalid?.(bad[0]);
    } else {
      invalid = [];
    }
    text = '';
  }

  function onKeydown(e: KeyboardEvent) {
    if (e.key === 'Enter' || e.key === ',' || e.key === ';') {
      e.preventDefault();
      commit();
    } else if (e.key === 'Backspace' && text === '' && value.length > 0) {
      value = value.slice(0, -1);
    }
  }

  function onInput(e: Event & { currentTarget: HTMLInputElement }) {
    const v = e.currentTarget.value;
    if (/[,;]/.test(v)) {
      const parts = v.split(/[,;]/);
      const tail = parts.pop() ?? '';
      for (const p of parts) commit(p);
      text = tail;
    } else {
      text = v;
    }
  }

  function removeAt(index: number) {
    value = value.filter((_, i) => i !== index);
  }

  function removeInvalid(index: number) {
    invalid = invalid.filter((_, i) => i !== index);
  }
</script>

<div class="flex flex-col gap-1">
  <div
    class={cn(
      'flex min-h-[var(--control-h)] w-full flex-wrap items-center gap-1 rounded-[calc(var(--radius)-2px)] border border-input bg-background px-1.5 py-1 focus-within:outline-1.5 focus-within:outline-offset-[-1px] focus-within:outline-ring',
      invalid.length > 0 && 'border-destructive',
      invalidCount > 0 && 'border-destructive'
    )}
  >
    {#each value as email, i (email)}
      <span class="inline-flex max-w-full items-center gap-1 rounded-md border border-border bg-muted py-0.5 pl-2 pr-0.5 text-xs">
        <span class="truncate font-medium">{email}</span>
        <button
          type="button"
          class="inline-flex size-5 shrink-0 items-center justify-center rounded hover:bg-accent focus-visible:outline-1.5 focus-visible:outline-ring"
          aria-label={t('compose.removeRecipient', { email })}
          onclick={() => removeAt(i)}
        >
          <X class="size-3" aria-hidden="true" />
        </button>
      </span>
    {/each}
    <input
      {id}
      class="min-w-[8rem] flex-1 bg-transparent px-1 py-0.5 text-[13px] outline-none placeholder:text-muted-foreground"
      value={text}
      {placeholder}
      aria-label={ariaLabel || placeholder}
      aria-invalid={invalid.length > 0 || undefined}
      autocomplete="off"
      inputmode="email"
      oninput={onInput}
      onkeydown={onKeydown}
      onblur={() => commit()}
      onpaste={(e) => {
        const pasted = e.clipboardData?.getData('text') || '';
        if (/[,;\n]/.test(pasted)) {
          e.preventDefault();
          commit(text + pasted);
        }
      }}
    />
  </div>
  {#if invalid.length > 0}
    <div class="flex flex-col gap-0.5" role="alert">
      {#each invalid as token, i (token + i)}
        <p class="field-error flex items-center gap-1">
          <span>{t('compose.invalidRecipient', { value: token })}</span>
          <button type="button" class="underline underline-offset-2" onclick={() => removeInvalid(i)}>{t('common.dismiss')}</button>
        </p>
      {/each}
    </div>
  {/if}
</div>
