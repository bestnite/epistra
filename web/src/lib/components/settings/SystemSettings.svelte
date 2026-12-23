<script lang="ts">
  import ServerSection from '$lib/components/settings/ServerSection.svelte';
  import DatabaseSection from '$lib/components/settings/DatabaseSection.svelte';
  import AboutSection from '$lib/components/settings/AboutSection.svelte';
</script>

<div class="flex flex-col gap-4">
  <div id="server"><ServerSection /></div>
  <div id="database"><DatabaseSection /></div>
  <div id="about"><AboutSection /></div>
</div>
