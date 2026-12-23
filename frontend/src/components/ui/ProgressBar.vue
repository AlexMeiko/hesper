<script setup lang="ts">
import { computed } from 'vue'

export type ProgressTone = 'accent' | 'success' | 'warning' | 'danger'

const props = withDefaults(
  defineProps<{
    percent?: number | null
    indeterminate?: boolean
    tone?: ProgressTone
    size?: 'sm' | 'md'
    label?: string
  }>(),
  {
    percent: null,
    indeterminate: false,
    tone: 'accent',
    size: 'sm',
    label: '',
  },
)

const isIndeterminate = computed(() => props.indeterminate || props.percent === null || props.percent === undefined || Number.isNaN(props.percent))

const clampedPercent = computed(() => {
  if (isIndeterminate.value) return 0
  return Math.max(0, Math.min(100, Math.round(Number(props.percent))))
})

const fillToneClass = computed(() => {
  const map: Record<ProgressTone, string> = {
    accent: 'bg-accent',
    success: 'bg-success',
    warning: 'bg-warning',
    danger: 'bg-danger',
  }
  return map[props.tone] ?? map.accent
})
</script>

<template>
  <div
    role="progressbar"
    :aria-label="label || undefined"
    :aria-valuenow="isIndeterminate ? undefined : clampedPercent"
    aria-valuemin="0"
    aria-valuemax="100"
    :class="['w-full rounded-full bg-subtle overflow-hidden', size === 'md' ? 'h-2' : 'h-1.5']"
  >
    <div
      v-if="isIndeterminate"
      :class="['h-full w-2/3 rounded-full animate-pulse', fillToneClass]"
    />
    <div
      v-else
      :class="['h-full transition-all duration-150', fillToneClass]"
      :style="{ width: `${clampedPercent}%` }"
    />
  </div>
</template>
