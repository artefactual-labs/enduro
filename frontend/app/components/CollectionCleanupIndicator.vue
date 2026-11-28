<script setup lang="ts">
const props = defineProps<{ collectionId: number, phase?: string }>()
const { $enduroApi } = useNuxtApp()
const failureReason = ref('')
const loading = ref(false)

const tip = computed(() => {
  switch (props.phase) {
    case 'awaiting_deletion': return 'AIP stored. Waiting to delete the source. The pipeline slot is free.'
    case 'deletion_failed': return failureReason.value
      ? `AIP stored. Source deletion failed: ${failureReason.value}`
      : 'AIP stored. Source deletion failed. Check the source in Overview.'
    case 'deletion_unknown': return 'AIP stored. Source deletion outcome unknown. Check the source.'
    case 'deletion_skipped': return 'AIP stored. Source deletion was skipped.'
    default: return ''
  }
})

// Only the detail response includes the reason. Fetch it when someone opens the tip.
async function onOpen(open: boolean) {
  if (!open || props.phase !== 'deletion_failed' || loading.value || failureReason.value) return
  loading.value = true
  try {
    const detail = await $enduroApi.collections.show(props.collectionId)
    failureReason.value = detail.sourceCleanupError || ''
  } catch {
    // The list already has enough information to explain the failure.
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <UTooltip
    v-if="tip"
    :text="tip"
    :ui="{ content: 'h-auto max-w-xs py-1', text: 'whitespace-normal wrap-anywhere' }"
    @update:open="onOpen"
  >
    <UButton
      :to="`/collections/${collectionId}`"
      :icon="phase === 'awaiting_deletion' ? 'i-lucide-clock' : 'i-lucide-triangle-alert'"
      :color="phase === 'awaiting_deletion' ? 'neutral' : 'warning'"
      :aria-label="`${tip} Open collection Overview.`"
      size="xs"
      variant="ghost"
      class="ml-1 align-middle"
      @click.stop
    />
  </UTooltip>
</template>
