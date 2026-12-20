<script lang="ts">
  import { t } from '$lib/i18n/index.svelte';
  import Link from '$lib/components/ui/Link.svelte';
  import { MailQuestion, ArrowLeft } from '@lucide/svelte';
</script>

<svelte:head><title>{t('notFound.title')} · {t('common.appName')}</title></svelte:head>

<div class="flex h-full flex-col items-center justify-center gap-4 bg-muted/30 px-4 text-center">
  <div class="flex size-12 items-center justify-center rounded-full bg-muted"><MailQuestion class="size-6" aria-hidden="true" /></div>
  <div>
    <h1 class="text-lg font-semibold tracking-tight">{t('notFound.title')}</h1>
    <p class="mt-1 max-w-sm text-sm text-muted-foreground">{t('notFound.body')}</p>
  </div>
  <Link href="/" className="btn btn-primary"><ArrowLeft class="size-4" aria-hidden="true" /> {t('notFound.back')}</Link>
</div>
