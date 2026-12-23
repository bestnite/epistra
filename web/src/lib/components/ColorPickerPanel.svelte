<script lang="ts">
  import { onMount } from 'svelte';
  import Pickr from '@simonwep/pickr';
  import '@simonwep/pickr/dist/themes/classic.min.css';
  import { t } from '$lib/i18n/index.svelte';
  import Button from '$lib/components/ui/Button.svelte';

  const swatches = ['#111827', '#b91c1c', '#c2410c', '#15803d', '#1d4ed8', '#7e22ce'];

  let {
    value = '',
    onApply,
    onDefault
  }: {
    value?: string;
    onApply: (color: string) => void;
    onDefault: () => void;
  } = $props();

  let host = $state<HTMLDivElement | null>(null);
  let pickr: Pickr | null = null;
  let selected = $state('#000000');

  function normalizeHex(input: string): string {
    return /^#[0-9a-f]{6}$/i.test(input) ? input : '#000000';
  }

  onMount(() => {
    if (!host) return;
    selected = normalizeHex(value);
    const instance = Pickr.create({
      el: host,
      theme: 'classic',
      inline: true,
      showAlways: true,
      lockOpacity: true,
      default: selected,
      swatches,
      components: {
        preview: true,
        opacity: false,
        hue: true,
        palette: true,
        interaction: {
          hex: true,
          input: true,
          save: false,
          clear: false,
          cancel: false
        }
      },
      i18n: {
        'ui:dialog': t('compose.toolbar.color'),
        'aria:input': t('compose.toolbar.colorHex'),
        'aria:palette': t('compose.toolbar.colorPalette'),
        'aria:hue': t('compose.toolbar.colorHue'),
        'btn:swatch': t('compose.toolbar.colorSwatch')
      }
    });
    pickr = instance;
    instance.on('change', (color: { toHEXA(): { toString(): string } } | null) => {
      if (!color) return;
      const hex = color.toHEXA().toString().slice(0, 7).toLowerCase();
      if (/^#[0-9a-f]{6}$/.test(hex)) selected = hex;
    });
    return () => {
      instance.destroyAndRemove();
      pickr = null;
    };
  });
</script>

<div class="flex w-72 flex-col gap-2" data-color-picker>
  <div bind:this={host} aria-hidden="true"></div>
  <div class="flex items-center justify-between gap-2 border-t border-border pt-2">
    <Button variant="ghost" size="sm" onclick={onDefault}>{t('compose.toolbar.colorDefault')}</Button>
    <Button variant="primary" size="sm" onclick={() => onApply(selected)}>{t('compose.toolbar.colorApply')}</Button>
  </div>
</div>
