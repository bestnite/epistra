<script lang="ts">
  import { tick, untrack } from 'svelte';
  import { Popover } from 'bits-ui';
  import { Check, ChevronDown, Search } from '@lucide/svelte';
  import { cn } from '$lib/utils';

  export interface SearchSelectOption {
    value: string;
    label: string;
    disabled?: boolean;
    keywords?: string;
  }

  let {
    value = $bindable(''),
    options = [],
    placeholder = '',
    searchPlaceholder = '',
    emptyLabel = '',
    disabled = false,
    className = '',
    id,
    ariaLabel,
    name,
    onValueChange
  }: {
    value?: string;
    options?: SearchSelectOption[];
    placeholder?: string;
    searchPlaceholder?: string;
    emptyLabel?: string;
    disabled?: boolean;
    className?: string;
    id?: string;
    ariaLabel?: string;
    name?: string;
    onValueChange?: (value: string) => void;
  } = $props();

  let open = $state(false);
  let query = $state('');
  let activeIndex = $state(0);
  let triggerEl = $state<HTMLButtonElement | null>(null);
  let searchEl = $state<HTMLInputElement | null>(null);
  let listEl = $state<HTMLDivElement | null>(null);

  const selected = $derived(options.find((option) => option.value === value));
  const listboxId = $derived(`${id || 'search-select'}-listbox`);

  function normalize(text: string): string {
    return text
      .toLocaleLowerCase()
      .normalize('NFKD')
      .replace(/[\/_]+/g, ' ')
      .trim();
  }

  const filtered = $derived.by(() => {
    const terms = normalize(query).split(/\s+/).filter(Boolean);
    const enabled = options.filter((option) => !option.disabled);
    if (terms.length === 0) return enabled;
    return enabled.filter((option) => {
      const haystack = normalize(`${option.label} ${option.value} ${option.keywords || ''}`);
      return terms.every((term) => haystack.includes(term));
    });
  });

  const activePosition = $derived(
    filtered.length === 0 ? -1 : Math.min(Math.max(activeIndex, 0), filtered.length - 1)
  );

  function optionId(index: number): string {
    return `${listboxId}-option-${index}`;
  }

  function scrollActiveIntoView(): void {
    const node = listEl?.querySelector<HTMLElement>(`[data-index="${activePosition}"]`);
    node?.scrollIntoView({ block: 'nearest' });
  }

  function selectOption(option: SearchSelectOption | undefined): void {
    if (!option || option.disabled) return;
    value = option.value;
    onValueChange?.(option.value);
    open = false;
    void tick().then(() => triggerEl?.focus());
  }

  function onSearchInput(event: Event & { currentTarget: HTMLInputElement }): void {
    query = event.currentTarget.value;
    activeIndex = 0;
  }

  function onSearchKeydown(event: KeyboardEvent): void {
    if (event.isComposing) return;
    if (event.key === 'ArrowDown') {
      event.preventDefault();
      if (filtered.length === 0) return;
      activeIndex = Math.min(activePosition + 1, filtered.length - 1);
      void tick().then(scrollActiveIntoView);
    } else if (event.key === 'ArrowUp') {
      event.preventDefault();
      if (filtered.length === 0) return;
      activeIndex = Math.max(activePosition - 1, 0);
      void tick().then(scrollActiveIntoView);
    } else if (event.key === 'Enter') {
      event.preventDefault();
      selectOption(filtered[activePosition]);
    }
  }

  $effect(() => {
    if (!open) return;
    untrack(() => {
      query = '';
      const selectedIndex = options.findIndex((option) => option.value === value);
      activeIndex = selectedIndex >= 0 ? selectedIndex : 0;
      void tick().then(() => {
        requestAnimationFrame(() => {
          if (!open) return;
          searchEl?.focus({ preventScroll: true });
          scrollActiveIntoView();
        });
      });
    });
  });
</script>

<Popover.Root bind:open>
  <Popover.Trigger
    bind:ref={triggerEl}
    {id}
    class={cn('select-trigger', className)}
    aria-label={ariaLabel}
    {disabled}
  >
    <span class={cn('truncate', !selected && 'text-muted-foreground')}>
      {selected?.label || placeholder || value}
    </span>
    <ChevronDown class="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
  </Popover.Trigger>
  <Popover.Portal>
    <Popover.Content class="popover-content search-select-content" sideOffset={4} align="start">
      <div class="search-select-search">
        <Search class="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
        <input
          bind:this={searchEl}
          type="text"
          class="input search-select-input"
          value={query}
          placeholder={searchPlaceholder}
          aria-label={searchPlaceholder || ariaLabel}
          role="combobox"
          aria-autocomplete="list"
          aria-expanded="true"
          aria-controls={listboxId}
          aria-activedescendant={activePosition >= 0 ? optionId(activePosition) : undefined}
          autocomplete="off"
          spellcheck="false"
          oninput={onSearchInput}
          onkeydown={onSearchKeydown}
        />
      </div>
      <div bind:this={listEl} id={listboxId} class="search-select-list" role="listbox" aria-label={ariaLabel}>
        {#each filtered as option, index (option.value)}
          <button
            type="button"
            id={optionId(index)}
            role="option"
            aria-selected={option.value === value}
            data-index={index}
            data-active={index === activePosition ? 'true' : undefined}
            class="select-item search-select-option"
            onmouseenter={() => (activeIndex = index)}
            onclick={() => selectOption(option)}
          >
            <span class="flex size-3.5 shrink-0 items-center justify-center">
              {#if option.value === value}
                <Check class="size-3.5" aria-hidden="true" />
              {/if}
            </span>
            <span class="truncate">{option.label}</span>
          </button>
        {:else}
          <p class="search-select-empty">{emptyLabel}</p>
        {/each}
      </div>
      {#if name}
        <input type="hidden" {name} {value} />
      {/if}
    </Popover.Content>
  </Popover.Portal>
</Popover.Root>
