<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, useId, watch } from 'vue'
import { Check, ChevronDown } from 'lucide-vue-next'

defineOptions({ inheritAttrs: false })

const props = withDefaults(
  defineProps<{
    modelValue?: string
    options: readonly string[]
    disabled?: boolean
    placeholder?: string
  }>(),
  {
    modelValue: '',
    disabled: false,
    placeholder: '',
  },
)

const emit = defineEmits<{
  'update:modelValue': [value: string]
}>()

const uid = useId()
const listboxId = `combo-listbox-${uid}`
const rootRef = ref<HTMLElement | null>(null)
const inputRef = ref<HTMLInputElement | null>(null)
const menuRef = ref<HTMLElement | null>(null)

const open = ref(false)
const userTypedSinceOpen = ref(false)
const activeIndex = ref(-1)
const interactingWithMenu = ref(false)
const menuStyle = ref<Record<string, string>>({})

const currentValue = computed(() => props.modelValue ?? '')

const uniqueOptions = computed<string[]>(() => {
  const seen = new Set<string>()
  const out: string[] = []
  for (const raw of props.options) {
    if (!raw || seen.has(raw)) continue
    seen.add(raw)
    out.push(raw)
  }
  return out
})

const filteredOptions = computed<string[]>(() => {
  const all = uniqueOptions.value
  if (!userTypedSinceOpen.value) return all
  const q = currentValue.value.trim().toLowerCase()
  if (!q) return all
  const prefix: string[] = []
  const contains: string[] = []
  for (const opt of all) {
    const low = opt.toLowerCase()
    if (low.startsWith(q)) {
      prefix.push(opt)
    } else if (low.includes(q)) {
      contains.push(opt)
    }
  }
  return [...prefix, ...contains]
})

const menuVisible = computed(() => open.value && !props.disabled && filteredOptions.value.length > 0)

function optionId(idx: number): string {
  return `${listboxId}-opt-${idx}`
}

function isSelected(opt: string): boolean {
  return currentValue.value === opt
}

function syncInitialActiveIndex(preferLast = false) {
  const opts = filteredOptions.value
  if (opts.length === 0) {
    activeIndex.value = -1
    return
  }
  if (preferLast) {
    activeIndex.value = opts.length - 1
    return
  }
  const exactIdx = opts.findIndex((o) => o === currentValue.value)
  activeIndex.value = exactIdx >= 0 ? exactIdx : 0
}

function scrollActiveOptionIntoView() {
  if (activeIndex.value < 0 || !menuRef.value || typeof document === 'undefined') return
  const el = document.getElementById(optionId(activeIndex.value))
  if (el && menuRef.value.contains(el)) {
    el.scrollIntoView?.({ block: 'nearest' })
  }
}

function updatePosition() {
  if (typeof window === 'undefined' || !inputRef.value) return
  const rect = inputRef.value.getBoundingClientRect()
  if (
    (rect.width > 0 || rect.height > 0) &&
    (rect.bottom < 0 || rect.top > window.innerHeight || rect.right < 0 || rect.left > window.innerWidth)
  ) {
    closeMenu()
    return
  }

  const margin = 8
  const gap = 4
  const spaceBelow = Math.max(0, window.innerHeight - rect.bottom - margin)
  const spaceAbove = Math.max(0, rect.top - margin)
  const openAbove = spaceBelow < 180 && spaceAbove > spaceBelow
  const availableHeight = openAbove ? spaceAbove : spaceBelow
  const maxHeight = Math.min(240, Math.max(120, availableHeight))
  const maxAllowedWidth = Math.max(160, window.innerWidth - margin * 2)
  const width = Math.min(Math.max(rect.width, 160), maxAllowedWidth)
  const maxWidth = Math.min(360, maxAllowedWidth)
  const left = Math.max(margin, Math.min(rect.left, Math.max(margin, window.innerWidth - width - margin)))

  const style: Record<string, string> = {
    position: 'fixed',
    left: `${left}px`,
    minWidth: `${width}px`,
    maxWidth: `${maxWidth}px`,
    maxHeight: `${maxHeight}px`,
  }
  if (openAbove) {
    style.bottom = `${Math.max(margin, window.innerHeight - rect.top + gap)}px`
  } else {
    style.top = `${rect.bottom + gap}px`
  }
  menuStyle.value = style
}

function openMenu(preferLast = false, resetFilter = false) {
  if (props.disabled || uniqueOptions.value.length === 0) return
  if (!open.value || resetFilter) {
    userTypedSinceOpen.value = false
    open.value = true
  }
  syncInitialActiveIndex(preferLast)
  void nextTick(() => {
    updatePosition()
    scrollActiveOptionIntoView()
  })
}

function closeMenu() {
  open.value = false
  userTypedSinceOpen.value = false
  activeIndex.value = -1
  interactingWithMenu.value = false
}

function toggleMenu() {
  if (props.disabled || uniqueOptions.value.length === 0) return
  if (menuVisible.value) {
    closeMenu()
  } else {
    inputRef.value?.focus({ preventScroll: true })
    openMenu(false, true)
  }
}

function selectOption(opt: string) {
  emit('update:modelValue', opt)
  closeMenu()
}

function onInput(ev: Event) {
  const val = (ev.target as HTMLInputElement).value
  emit('update:modelValue', val)
  if (!props.disabled && uniqueOptions.value.length > 0) {
    userTypedSinceOpen.value = true
    if (!open.value) {
      open.value = true
    }
    void nextTick(() => {
      syncInitialActiveIndex()
      updatePosition()
    })
  }
}

function onFocus() {
  if (open.value) return
  openMenu()
}

function onInputClick() {
  if (!open.value) {
    openMenu()
  }
}

function onBlur(ev: FocusEvent) {
  if (interactingWithMenu.value) return
  const nextTarget = ev.relatedTarget
  if (nextTarget instanceof Node && (rootRef.value?.contains(nextTarget) || menuRef.value?.contains(nextTarget))) {
    return
  }
  closeMenu()
}

function onKeydown(ev: KeyboardEvent) {
  if (props.disabled) return
  if (ev.isComposing || ev.keyCode === 229) return
  if (ev.key === 'ArrowDown') {
    if (uniqueOptions.value.length === 0) return
    ev.preventDefault()
    if (!open.value) {
      openMenu(false)
      return
    }
    const len = filteredOptions.value.length
    if (len > 0) {
      activeIndex.value = (activeIndex.value + 1) % len
      void nextTick(scrollActiveOptionIntoView)
    }
    return
  }

  if (ev.key === 'ArrowUp') {
    if (uniqueOptions.value.length === 0) return
    ev.preventDefault()
    if (!open.value) {
      openMenu(true)
      return
    }
    const len = filteredOptions.value.length
    if (len > 0) {
      activeIndex.value = activeIndex.value <= 0 ? len - 1 : activeIndex.value - 1
      void nextTick(scrollActiveOptionIntoView)
    }
    return
  }

  if (ev.key === 'Enter') {
    if (menuVisible.value && activeIndex.value >= 0 && activeIndex.value < filteredOptions.value.length) {
      ev.preventDefault()
      selectOption(filteredOptions.value[activeIndex.value])
    }
    return
  }

  if (ev.key === 'Escape') {
    if (menuVisible.value) {
      ev.preventDefault()
      ev.stopPropagation()
      closeMenu()
    }
    return
  }

  if (ev.key === 'Tab') {
    closeMenu()
  }
}

function onMenuMouseDown() {
  interactingWithMenu.value = true
}

function onWindowMouseDown(ev: MouseEvent) {
  const target = ev.target
  if (!(target instanceof Node)) {
    closeMenu()
    return
  }
  if (rootRef.value?.contains(target) || menuRef.value?.contains(target)) {
    return
  }
  closeMenu()
}

function onWindowMouseUp() {
  if (!interactingWithMenu.value) return
  interactingWithMenu.value = false
  if (open.value && document.activeElement !== inputRef.value) {
    inputRef.value?.focus({ preventScroll: true })
  }
}

function onWindowScroll(ev: Event) {
  if (ev.target instanceof Node && menuRef.value?.contains(ev.target)) {
    return
  }
  updatePosition()
}

function onWindowResize() {
  updatePosition()
}

function onWindowBlur() {
  closeMenu()
}

let listenersAttached = false

function attachWindowListeners() {
  if (listenersAttached || typeof window === 'undefined') return
  window.addEventListener('mousedown', onWindowMouseDown, true)
  window.addEventListener('mouseup', onWindowMouseUp, true)
  window.addEventListener('scroll', onWindowScroll, true)
  window.addEventListener('resize', onWindowResize)
  window.addEventListener('blur', onWindowBlur)
  listenersAttached = true
}

function detachWindowListeners() {
  if (!listenersAttached || typeof window === 'undefined') return
  window.removeEventListener('mousedown', onWindowMouseDown, true)
  window.removeEventListener('mouseup', onWindowMouseUp, true)
  window.removeEventListener('scroll', onWindowScroll, true)
  window.removeEventListener('resize', onWindowResize)
  window.removeEventListener('blur', onWindowBlur)
  listenersAttached = false
}

watch(menuVisible, (visible) => {
  if (visible) {
    attachWindowListeners()
    void nextTick(updatePosition)
  } else {
    detachWindowListeners()
  }
})

watch(
  () => props.disabled,
  (isDisabled) => {
    if (isDisabled) closeMenu()
  },
)

watch(filteredOptions, (opts) => {
  if (!open.value) return
  if (opts.length === 0) {
    activeIndex.value = -1
  } else if (activeIndex.value < 0 || activeIndex.value >= opts.length) {
    syncInitialActiveIndex()
  }
})

onBeforeUnmount(() => {
  detachWindowListeners()
})
</script>

<template>
  <div ref="rootRef" class="relative w-full">
    <input
      ref="inputRef"
      v-bind="$attrs"
      :value="currentValue"
      type="text"
      role="combobox"
      autocomplete="off"
      spellcheck="false"
      aria-autocomplete="list"
      :aria-expanded="menuVisible ? 'true' : 'false'"
      :aria-controls="menuVisible ? listboxId : undefined"
      :aria-activedescendant="menuVisible && activeIndex >= 0 ? optionId(activeIndex) : undefined"
      :placeholder="placeholder"
      :disabled="disabled"
      :class="uniqueOptions.length > 0 ? 'pr-6' : ''"
      @input="onInput"
      @focus="onFocus"
      @click="onInputClick"
      @blur="onBlur"
      @keydown="onKeydown"
    />

    <button
      v-if="uniqueOptions.length > 0 && !disabled"
      type="button"
      tabindex="-1"
      aria-hidden="true"
      data-testid="combo-input-toggle"
      class="absolute inset-y-0 right-0 flex items-center px-1.5 border-0 bg-transparent text-ink-muted hover:text-ink cursor-pointer"
      @mousedown.prevent="toggleMenu"
    >
      <ChevronDown class="w-3 h-3 transition-transform" :class="menuVisible ? 'rotate-180' : ''" />
    </button>

    <Teleport to="body">
      <div
        v-if="menuVisible"
        :id="listboxId"
        ref="menuRef"
        role="listbox"
        data-testid="combo-input-menu"
        :style="menuStyle"
        class="z-40 rounded-md border border-border bg-surface shadow-lg overflow-y-auto py-1 text-xs"
        @mousedown="onMenuMouseDown"
      >
        <button
          v-for="(opt, idx) in filteredOptions"
          :id="optionId(idx)"
          :key="opt"
          type="button"
          role="option"
          :aria-selected="isSelected(opt) ? 'true' : 'false'"
          data-testid="combo-input-option"
          class="w-full px-2.5 py-1.5 border-0 text-left font-mono-tabular flex items-center justify-between gap-2 cursor-pointer transition-colors"
          :class="
            idx === activeIndex
              ? 'bg-accent-soft text-accent-text'
              : isSelected(opt)
                ? 'bg-subtle/70 text-ink font-medium'
                : 'bg-transparent text-ink hover:bg-subtle/60'
          "
          @mouseenter="activeIndex = idx"
          @mousedown.prevent
          @click="selectOption(opt)"
        >
          <span class="truncate">{{ opt }}</span>
          <Check v-if="isSelected(opt)" class="w-3 h-3 shrink-0 text-accent" />
        </button>
      </div>
    </Teleport>
  </div>
</template>
