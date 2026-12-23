<script setup lang="ts">
import { computed } from 'vue'
import { ShieldAlert } from 'lucide-vue-next'

const props = withDefaults(
  defineProps<{
    modelValue: string
    target: string
    targetFallback?: string
    title?: string
    description?: string
    promptPrefix?: string
    promptSuffix?: string
    placeholder?: string
    disabled?: boolean
    compactInput?: boolean
    variant?: 'box' | 'modal'
    targetTestId?: string
    inputTestId?: string
  }>(),
  {
    targetFallback: '',
    title: '',
    description: '',
    promptPrefix: '',
    promptSuffix: '',
    placeholder: '',
    disabled: false,
    compactInput: true,
    variant: 'box',
    targetTestId: undefined,
    inputTestId: undefined,
  },
)

const emit = defineEmits<{
  (e: 'update:modelValue', value: string): void
  (e: 'submit'): void
}>()

const isMatch = computed(() => Boolean(props.target) && props.modelValue === props.target)

function onInput(ev: Event) {
  emit('update:modelValue', (ev.target as HTMLInputElement).value)
}

function onEnter() {
  if (!props.disabled && isMatch.value) {
    emit('submit')
  }
}
</script>

<template>
  <div
    v-if="variant === 'modal'"
    class="space-y-3.5 text-xs"
  >
    <div
      v-if="title || description"
      role="alert"
      class="rounded-lg border border-danger bg-danger-soft text-danger p-3 space-y-1"
    >
      <div v-if="title" class="font-semibold">{{ title }}</div>
      <p v-if="description" class="m-0 leading-relaxed">{{ description }}</p>
    </div>

    <div class="space-y-1.5">
      <div v-if="promptPrefix || promptSuffix" class="text-ink-secondary">
        {{ promptPrefix }}{{ promptSuffix }}
      </div>
      <code
        :data-testid="targetTestId"
        class="block px-2.5 py-1.5 rounded border border-border bg-subtle font-mono-tabular text-ink select-all break-all"
      >{{ target || targetFallback }}</code>
      <input
        :value="modelValue"
        :data-testid="inputTestId"
        type="text"
        autocomplete="off"
        spellcheck="false"
        :class="['input-field w-full font-mono-tabular', compactInput ? 'input-field-sm' : '']"
        :placeholder="placeholder || target"
        :disabled="disabled"
        @input="onInput"
        @keydown.enter.prevent="onEnter"
      />
    </div>
  </div>

  <div
    v-else
    class="rounded-lg border border-danger bg-danger-soft/50 p-3 space-y-2 text-xs"
  >
    <div v-if="title" class="font-semibold text-danger flex items-center gap-1.5">
      <ShieldAlert class="w-4 h-4 shrink-0" />
      <span>{{ title }}</span>
    </div>
    <p class="m-0 leading-relaxed" :class="title ? 'text-ink' : 'font-semibold text-danger'">
      {{ promptPrefix }}<code
        :data-testid="targetTestId"
        class="code-inline text-danger font-semibold select-text"
      >{{ target || targetFallback }}</code>{{ promptSuffix }}
    </p>
    <input
      :value="modelValue"
      :data-testid="inputTestId"
      type="text"
      autocomplete="off"
      spellcheck="false"
      :class="['input-field w-full font-mono-tabular', compactInput ? 'input-field-sm' : '']"
      :placeholder="placeholder || target"
      :disabled="disabled"
      @input="onInput"
      @keydown.enter.prevent="onEnter"
    />
  </div>
</template>
