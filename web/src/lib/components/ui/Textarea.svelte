<script lang="ts">
  import { cn } from '$lib/utils';

  let {
    value = $bindable(''),
    rows = 4,
    className = '',
    invalid = false,
    ...rest
  }: {
    value?: string;
    rows?: number;
    className?: string;
    invalid?: boolean;
    [key: string]: unknown;
  } = $props();

  let el = $state<HTMLTextAreaElement | null>(null);

  export function getTextarea(): HTMLTextAreaElement | null {
    return el;
  }
</script>

<textarea bind:this={el} class={cn('textarea', className)} {rows} bind:value aria-invalid={invalid || undefined} {...rest}></textarea>
