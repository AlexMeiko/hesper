<script setup lang="ts">
import { computed } from 'vue'

export type BadgeTone = 'default' | 'accent' | 'success' | 'warning' | 'danger' | 'muted'

const props = withDefaults(
  defineProps<{
    tone?: BadgeTone
    size?: 'xs' | 'sm'
    shape?: 'pill' | 'rounded'
    bordered?: boolean
    mono?: boolean
  }>(),
  {
    tone: 'default',
    size: 'sm',
    shape: 'pill',
    bordered: false,
    mono: false,
  },
)

const toneClasses = computed(() => {
  const baseMap: Record<BadgeTone, string> = {
    default: 'bg-subtle text-ink-secondary',
    accent: 'bg-accent-soft text-accent-text',
    success: 'bg-success-soft text-success',
    warning: 'bg-warning-soft text-warning',
    danger: 'bg-danger-soft text-danger',
    muted: 'bg-surface text-ink-muted',
  }
  const borderMap: Record<BadgeTone, string> = {
    default: 'border border-border',
    accent: 'border border-accent/40',
    success: 'border border-success/40',
    warning: 'border border-warning/40',
    danger: 'border border-danger/40',
    muted: 'border border-border',
  }
  const base = baseMap[props.tone] ?? baseMap.default
  return props.bordered ? `${base} ${borderMap[props.tone] ?? borderMap.default}` : base
})
</script>

<template>
  <span
    :class="[
      'inline-flex items-center gap-1 font-medium leading-none whitespace-nowrap',
      size === 'xs' ? 'px-1.5 py-0.5 text-[10px]' : 'px-2 py-0.5 text-[11px]',
      shape === 'rounded' ? 'rounded' : 'rounded-full',
      mono ? 'font-mono-tabular' : '',
      toneClasses,
    ]"
  >
    <slot />
  </span>
</template>
