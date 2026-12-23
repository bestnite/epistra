<script lang="ts">
  import AISection from '$lib/components/settings/AISection.svelte';
  import MCPSection from '$lib/components/settings/MCPSection.svelte';

  let { dirty = $bindable(false) }: { dirty?: boolean } = $props();

  let aiDirty = $state(false);

  $effect(() => {
    dirty = aiDirty;
  });
</script>

<div class="flex flex-col gap-4">
  <AISection bind:dirty={aiDirty} />

  <div id="mcp">
    <MCPSection />
  </div>
</div>
