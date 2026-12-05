<script setup lang="ts">
defineProps<{
  testId?: string
}>()
</script>

<template>
  <div
    :data-testid="testId"
    class="shrink-0 px-3 py-2 border-t border-warning/50 bg-warning-soft/75 flex flex-wrap items-center justify-between gap-2 text-xs"
  >
    <div class="flex flex-wrap items-center gap-2 text-ink">
      <slot name="summary">
        <slot />
      </slot>
    </div>

    <div v-if="$slots.actions" class="flex items-center gap-1.5">
      <slot name="actions" />
    </div>
  </div>
</template>
