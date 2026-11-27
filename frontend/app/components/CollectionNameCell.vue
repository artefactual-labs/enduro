<script setup lang="ts">
import { useResizeObserver } from '@vueuse/core'

const props = defineProps<{ name: string, to: string }>()
const container = useTemplateRef('container')
const label = useTemplateRef('label')
const truncated = ref(false)

function measure() {
  if (container.value && label.value) {
    // Compare with the entire cell so the popover button never affects the decision.
    truncated.value = label.value.scrollWidth > container.value.clientWidth
  }
}

useResizeObserver([container, label], measure)
watch(() => props.name, measure, { flush: 'post' })
</script>

<template>
  <div
    ref="container"
    class="flex items-center"
  >
    <UButton
      :to="props.to"
      color="primary"
      variant="link"
      size="xs"
      class="min-w-0 p-0 leading-none"
    >
      <span
        ref="label"
        class="truncate"
      >{{ props.name }}</span>
    </UButton>
    <UPopover v-if="truncated">
      <UButton
        icon="i-lucide-expand"
        aria-label="Show full collection name"
        variant="ghost"
        color="neutral"
        size="xs"
        class="ml-1 shrink-0"
      />
      <template #content>
        <p class="max-w-[min(24rem,90vw)] p-3 text-sm wrap-anywhere">
          {{ props.name }}
        </p>
      </template>
    </UPopover>
  </div>
</template>
