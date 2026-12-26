<script lang="ts">
  import { ChevronDown, ChevronUp } from '@lucide/svelte';
  import { t } from '$lib/i18n/index.svelte';
  import { cn } from '$lib/utils';

  let {
    value = $bindable<any>(''),
    min,
    max,
    step = 1,
    disabled = false,
    readOnly = false,
    invalid = false,
    suffix = '',
    className = '',
    fieldClassName = '',
    ariaLabel = '',
    oninput,
    onblur,
    onkeydown,
    ...rest
  }: {
    value?: any;
    min?: number;
    max?: number;
    step?: number;
    disabled?: boolean;
    readOnly?: boolean;
    invalid?: boolean;
    suffix?: string;
    className?: string;
    fieldClassName?: string;
    ariaLabel?: string;
    oninput?: (event: Event & { currentTarget: HTMLInputElement }) => void;
    onblur?: (event: FocusEvent & { currentTarget: HTMLInputElement }) => void;
    onkeydown?: (event: KeyboardEvent) => void;
    [key: string]: unknown;
  } = $props();

  let inputEl = $state<HTMLInputElement | null>(null);

  const stepValue = $derived(Number.isFinite(Number(step)) && Number(step) > 0 ? Number(step) : 1);
  const minValue = $derived(Number.isFinite(Number(min)) && min !== undefined ? Number(min) : undefined);
  const maxValue = $derived(Number.isFinite(Number(max)) && max !== undefined ? Number(max) : undefined);

  function currentNumber(): number | null {
    if (value === '' || value === null || value === undefined) return null;
    const parsed = Number(value);
    return Number.isFinite(parsed) ? parsed : null;
  }

  function decimalPlaces(n: number): number {
    const text = String(n);
    const exponent = text.match(/e-(\d+)$/i);
    if (exponent) return Number(exponent[1]);
    const dot = text.indexOf('.');
    return dot < 0 ? 0 : text.length - dot - 1;
  }

  function normalize(next: number): number {
    const precision = Math.min(12, Math.max(decimalPlaces(stepValue), decimalPlaces(currentNumber() ?? 0)));
    let result = Number(next.toFixed(precision));
    if (minValue !== undefined) result = Math.max(minValue, result);
    if (maxValue !== undefined) result = Math.min(maxValue, result);
    return result;
  }

  const atMin = $derived.by(() => {
    if (minValue === undefined) return false;
    const current = currentNumber();
    return current !== null && current <= minValue;
  });

  const atMax = $derived.by(() => {
    if (maxValue === undefined) return false;
    const current = currentNumber();
    return current !== null && current >= maxValue;
  });

  function stepBy(direction: 1 | -1): void {
    if (disabled || readOnly) return;
    const current = currentNumber();
    let next: number;
    if (current === null) {
      if (direction > 0) next = minValue ?? stepValue;
      else next = minValue ?? 0;
    } else {
      next = current + direction * stepValue;
    }
    const normalized = normalize(next);
    if (!inputEl) {
      value = normalized;
      return;
    }
    inputEl.value = String(normalized);
    inputEl.dispatchEvent(
      new InputEvent('input', { bubbles: true, inputType: 'insertReplacementText', data: String(normalized) })
    );
  }

  const increaseLabel = $derived(`${t('common.increase')}${ariaLabel ? ` ${ariaLabel}` : ''}`);
  const decreaseLabel = $derived(`${t('common.decrease')}${ariaLabel ? ` ${ariaLabel}` : ''}`);
</script>

<div class={cn('number-input', suffix && 'has-suffix', className)}>
  <input
    bind:this={inputEl}
    type="number"
    class={cn('input number-input-field', fieldClassName)}
    bind:value
    aria-label={ariaLabel || undefined}
    aria-invalid={invalid || undefined}
    {min}
    {max}
    step={stepValue}
    {disabled}
    readonly={readOnly}
    {oninput}
    {onblur}
    {onkeydown}
    {...rest}
  />
  {#if suffix}
    <span class="number-input-suffix">{suffix}</span>
  {/if}
  <span class="number-input-stepper">
    <button
      type="button"
      class="number-input-step"
      tabindex="-1"
      aria-label={increaseLabel}
      disabled={disabled || readOnly || atMax}
      onpointerdown={(event) => event.preventDefault()}
      onclick={() => stepBy(1)}
    >
      <ChevronUp class="size-3" aria-hidden="true" />
    </button>
    <button
      type="button"
      class="number-input-step"
      tabindex="-1"
      aria-label={decreaseLabel}
      disabled={disabled || readOnly || atMin}
      onpointerdown={(event) => event.preventDefault()}
      onclick={() => stepBy(-1)}
    >
      <ChevronDown class="size-3" aria-hidden="true" />
    </button>
  </span>
</div>
