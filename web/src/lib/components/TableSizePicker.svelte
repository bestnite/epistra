<script lang="ts">
  import { t } from '$lib/i18n/index.svelte';
  import { cn } from '$lib/utils';
  import Button from '$lib/components/ui/Button.svelte';
  import Checkbox from '$lib/components/ui/Checkbox.svelte';
  import Input from '$lib/components/ui/Input.svelte';

  const GRID_SIZE = 8;
  const MAX_SIZE = 20;

  let {
    onInsert
  }: {
    onInsert: (rows: number, cols: number, withHeaderRow: boolean) => void;
  } = $props();

  let rows = $state(3);
  let cols = $state(3);
  let header = $state(true);
  let hover = $state<{ rows: number; cols: number } | null>(null);

  function clamp(value: unknown): number {
    const n = Math.round(Number(value));
    if (!Number.isFinite(n)) return 1;
    return Math.max(1, Math.min(MAX_SIZE, n));
  }

  function selectGrid(r: number, c: number) {
    rows = r;
    cols = c;
  }

  function submit() {
    const nextRows = clamp(rows);
    const nextCols = clamp(cols);
    rows = nextRows;
    cols = nextCols;
    onInsert(nextRows, nextCols, header);
  }

  const highlighted = $derived(hover ?? { rows: clamp(rows), cols: clamp(cols) });
</script>

<div class="flex w-64 flex-col gap-3 p-2">
  <div class="flex flex-col gap-2">
    <div class="grid grid-cols-8 gap-0.5" role="grid" aria-label={t('compose.toolbar.tableSize')}>
      {#each Array.from({ length: GRID_SIZE }, (_, i) => i + 1) as r (r)}
        {#each Array.from({ length: GRID_SIZE }, (_, i) => i + 1) as c (c)}
          <button
            type="button"
            class={cn(
              'size-5 rounded-sm border border-border transition-colors',
              r <= highlighted.rows && c <= highlighted.cols && 'border-primary bg-primary/80',
              r === clamp(rows) && c === clamp(cols) && 'ring-2 ring-ring ring-offset-1 ring-offset-popover'
            )}
            aria-label={`${r} × ${c}`}
            onmouseenter={() => (hover = { rows: r, cols: c })}
            onmouseleave={() => (hover = null)}
            onclick={() => selectGrid(r, c)}
          ></button>
        {/each}
      {/each}
    </div>
    <p class="text-center text-sm tabular-nums" aria-live="polite">{highlighted.rows} × {highlighted.cols}</p>
  </div>

  <div class="grid grid-cols-2 gap-2">
    <label class="flex flex-col gap-1">
      <span class="label-text">{t('compose.toolbar.tableRows')}</span>
      <Input type="number" min="1" max={MAX_SIZE} bind:value={rows} aria-label={t('compose.toolbar.tableRows')} />
    </label>
    <label class="flex flex-col gap-1">
      <span class="label-text">{t('compose.toolbar.tableCols')}</span>
      <Input type="number" min="1" max={MAX_SIZE} bind:value={cols} aria-label={t('compose.toolbar.tableCols')} />
    </label>
  </div>

  <label class="flex items-center gap-2 text-sm">
    <Checkbox bind:checked={header} ariaLabel={t('compose.toolbar.tableHeader')} />
    <span>{t('compose.toolbar.tableHeader')}</span>
  </label>

  <div class="flex justify-end">
    <Button variant="primary" size="sm" onclick={submit}>{t('compose.toolbar.tableInsert')}</Button>
  </div>
</div>
