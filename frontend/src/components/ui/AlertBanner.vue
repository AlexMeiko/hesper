<script setup lang="ts">
import { computed } from 'vue'
import { AlertOctagon, AlertTriangle, CheckCircle2, Info } from 'lucide-vue-next'

export type AlertTone = 'info' | 'success' | 'warning' | 'danger' | 'neutral'

const props = withDefaults(
  defineProps<{
    tone?: AlertTone
    title?: string
    compact?: boolean
    align?: 'start' | 'center'
    hideIcon?: boolean
  }>(),
  {
    tone: 'info',
    title: '',
    compact: false,
    align: 'start',
    hideIcon: false,
  },
)

const toneClasses = computed(() => {
  const map: Record<AlertTone, string> = {
    info: 'border-accent bg-accent-soft text-accent-text',
    success: 'border-success bg-success-soft text-success',
    warning: 'border-warning bg-warning-soft text-warning',
    danger: 'border-danger bg-danger-soft text-danger',
    neutral: 'border-border bg-subtle text-ink-secondary',
  }
  return map[props.tone] ?? map.info
})

const paddingClasses = computed(() => (props.compact ? 'px-3 py-2' : 'px-3.5 py-2.5'))
</script>

<template>
  <div
    :role="tone === 'danger' ? 'alert' : 'status'"
    :class="['rounded-lg border text-xs', paddingClasses, toneClasses, $slots.extra ? 'space-y-2' : '']"
  >
    <div :class="['flex justify-between gap-3', align === 'center' ? 'items-center' : 'items-start']">
      <div :class="['flex gap-2 min-w-0 flex-1', align === 'center' ? 'items-center' : 'items-start']">
        <template v-if="!hideIcon">
          <slot name="icon">
            <CheckCircle2
              v-if="tone === 'success'"
              :class="['w-4 h-4 shrink-0', align === 'start' ? 'mt-0.5' : '']"
            />
            <AlertTriangle
              v-else-if="tone === 'warning'"
              :class="['w-4 h-4 shrink-0', align === 'start' ? 'mt-0.5' : '']"
            />
            <AlertOctagon
              v-else-if="tone === 'danger'"
              :class="['w-4 h-4 shrink-0', align === 'start' ? 'mt-0.5' : '']"
            />
            <Info
              v-else
              :class="['w-4 h-4 shrink-0', align === 'start' ? 'mt-0.5' : '']"
            />
          </slot>
        </template>
        <div class="min-w-0 flex-1 space-y-0.5 leading-relaxed">
          <div v-if="title" class="font-semibold">{{ title }}</div>
          <slot />
        </div>
      </div>
      <div v-if="$slots.action" class="flex items-center gap-2 shrink-0">
        <slot name="action" />
      </div>
    </div>
    <slot name="extra" />
  </div>
</template>
