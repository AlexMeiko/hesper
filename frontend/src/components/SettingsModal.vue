<script setup lang="ts">
import {
  ArrowDownToLine,
  ArrowUpToLine,
  MessageSquareText,
  Monitor,
  Moon,
  PanelRight,
  SlidersHorizontal,
  Sun,
  Table2,
  Type,
} from 'lucide-vue-next'
import {
  useSettingsStore,
  type DraftInsertPosition,
  type FontScale,
  type GridEditSurface,
  type ThemePreference,
} from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import BaseModal from './BaseModal.vue'

const settings = useSettingsStore()
const uiStore = useUiStore()

const themeOptions: {
  value: ThemePreference
  label: string
  desc: string
}[] = [
  { value: 'system', label: '跟随系统', desc: '自动同步操作系统外观' },
  { value: 'light', label: '亮色', desc: '清爽高对比日间主题' },
  { value: 'dark', label: '暗色', desc: '低眩光深色护眼主题' },
]

const fontScaleOptions: {
  value: FontScale
  label: string
  spec: string
  samplePx: string
}[] = [
  { value: 'compact', label: '紧凑', spec: '12px · 行高 28px', samplePx: '12px' },
  { value: 'standard', label: '标准', spec: '13px · 行高 31px', samplePx: '13px' },
  { value: 'comfortable', label: '舒适', spec: '14px · 行高 34px', samplePx: '14px' },
]

const editSurfaceOptions: {
  value: GridEditSurface
  label: string
  desc: string
}[] = [
  {
    value: 'popover',
    label: '贴附气泡 (默认)',
    desc: '双击或按 Enter / F2 在单元格正下方弹出轻量编辑气泡，不占侧栏宽度',
  },
  {
    value: 'drawer',
    label: '右侧常驻面板',
    desc: '在表格右侧展开可关闭编辑面板；单击同步查看，关闭后双击单元格自动重新显示',
  },
]

const draftPositionOptions: {
  value: DraftInsertPosition
  label: string
  desc: string
}[] = [
  { value: 'top', label: '置顶显示 (默认)', desc: '新草稿行固定显示在顶部 (+1)，无需翻到底部即可录入' },
  { value: 'bottom', label: '表尾追加', desc: '新草稿行追加在本页数据末尾，贴近传统表格习惯' },
]
</script>

<template>
  <BaseModal
    :open="uiStore.settingsModalOpen"
    max-width-class="max-w-lg"
    test-id="settings-modal"
    @close="uiStore.closeSettingsModal()"
  >
    <template #header>
      <div class="flex items-center gap-2">
        <SlidersHorizontal class="w-4 h-4 text-accent" />
        <span class="font-semibold text-sm text-ink">偏好设置</span>
      </div>
    </template>

    <!-- Body -->
    <div class="p-5 space-y-6 overflow-y-auto">
      <!-- Section 1: Theme Mode -->
      <section class="space-y-2.5">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-1.5 text-[13px] font-medium text-ink">
            <Sun class="w-4 h-4 text-ink-muted" />
            <span>外观主题</span>
          </div>
          <span v-if="settings.themePreference === 'system'" class="text-xs text-ink-muted">
            当前生效：{{ settings.theme === 'dark' ? '暗色' : '亮色' }}
          </span>
        </div>

        <div class="grid grid-cols-3 gap-2.5">
          <button
            v-for="opt in themeOptions"
            :key="opt.value"
            type="button"
            :data-testid="`theme-option-${opt.value}`"
            class="rounded-lg border p-3 text-left flex flex-col gap-1.5 cursor-pointer outline-none transition-colors"
            :class="
              settings.themePreference === opt.value
                ? 'border-accent bg-accent-soft'
                : 'border-border bg-canvas hover:bg-subtle'
            "
            @click="settings.setThemePreference(opt.value)"
          >
            <div
              class="flex items-center gap-1.5 text-[13px] font-medium"
              :class="settings.themePreference === opt.value ? 'text-accent-text' : 'text-ink'"
            >
              <Monitor v-if="opt.value === 'system'" class="w-4 h-4 shrink-0" />
              <Sun v-else-if="opt.value === 'light'" class="w-4 h-4 shrink-0" />
              <Moon v-else class="w-4 h-4 shrink-0" />
              <span>{{ opt.label }}</span>
            </div>
            <div class="text-[11px] leading-snug text-ink-muted">
              {{ opt.desc }}
            </div>
          </button>
        </div>
      </section>

      <div class="border-t border-border" />

      <!-- Section 2: Font Scale -->
      <section class="space-y-2.5">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-1.5 text-[13px] font-medium text-ink">
            <Type class="w-4 h-4 text-ink-muted" />
            <span>界面字号与密度</span>
          </div>
          <span class="text-xs text-ink-muted">
            同步调整对象树、结果网格与编辑器
          </span>
        </div>

        <div class="grid grid-cols-3 gap-2.5">
          <button
            v-for="opt in fontScaleOptions"
            :key="opt.value"
            type="button"
            :data-testid="`font-scale-option-${opt.value}`"
            class="rounded-lg border p-3 text-left flex flex-col gap-1 cursor-pointer outline-none transition-colors"
            :class="
              settings.fontScale === opt.value
                ? 'border-accent bg-accent-soft'
                : 'border-border bg-canvas hover:bg-subtle'
            "
            @click="settings.setFontScale(opt.value)"
          >
            <div class="flex items-baseline justify-between gap-1">
              <span
                class="text-[13px] font-medium"
                :class="settings.fontScale === opt.value ? 'text-accent-text' : 'text-ink'"
              >
                {{ opt.label }}
              </span>
              <span
                class="font-mono-tabular font-medium"
                :class="settings.fontScale === opt.value ? 'text-accent-text' : 'text-ink-secondary'"
                :style="{ fontSize: opt.samplePx }"
              >
                Aa
              </span>
            </div>
            <div class="text-[11px] font-mono-tabular text-ink-muted">
              {{ opt.spec }}
            </div>
          </button>
        </div>
      </section>

      <div class="border-t border-border" />

      <!-- Section 3: Grid Cell Edit Surface -->
      <section class="space-y-2.5">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-1.5 text-[13px] font-medium text-ink">
            <PanelRight class="w-4 h-4 text-ink-muted" />
            <span>单元格编辑方式</span>
          </div>
          <span class="text-xs text-ink-muted">
            实时表浏览编辑单元格时的浮窗与面板形态
          </span>
        </div>

        <div class="grid grid-cols-2 gap-2.5">
          <button
            v-for="opt in editSurfaceOptions"
            :key="opt.value"
            type="button"
            :data-testid="`grid-edit-surface-${opt.value}`"
            :aria-pressed="settings.gridEditSurface === opt.value"
            class="rounded-lg border p-3 text-left flex flex-col gap-1.5 cursor-pointer outline-none transition-colors"
            :class="
              settings.gridEditSurface === opt.value
                ? 'border-accent bg-accent-soft'
                : 'border-border bg-canvas hover:bg-subtle'
            "
            @click="settings.setGridEditSurface(opt.value)"
          >
            <div
              class="flex items-center gap-1.5 text-[13px] font-medium"
              :class="settings.gridEditSurface === opt.value ? 'text-accent-text' : 'text-ink'"
            >
              <MessageSquareText v-if="opt.value === 'popover'" class="w-4 h-4 shrink-0" />
              <PanelRight v-else class="w-4 h-4 shrink-0" />
              <span>{{ opt.label }}</span>
            </div>
            <div class="text-[11px] leading-snug text-ink-muted">
              {{ opt.desc }}
            </div>
          </button>
        </div>
      </section>

      <div class="border-t border-border" />

      <!-- Section 4: Draft Insert Row Position -->
      <section class="space-y-2.5">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-1.5 text-[13px] font-medium text-ink">
            <Table2 class="w-4 h-4 text-ink-muted" />
            <span>新增草稿行位置</span>
          </div>
          <span class="text-xs text-ink-muted">
            表浏览点击「+ 新增行」时的展示位置
          </span>
        </div>

        <div class="grid grid-cols-2 gap-2.5">
          <button
            v-for="opt in draftPositionOptions"
            :key="opt.value"
            type="button"
            :data-testid="`draft-insert-pos-${opt.value}`"
            :aria-pressed="settings.draftInsertPosition === opt.value"
            class="rounded-lg border p-3 text-left flex flex-col gap-1.5 cursor-pointer outline-none transition-colors"
            :class="
              settings.draftInsertPosition === opt.value
                ? 'border-accent bg-accent-soft'
                : 'border-border bg-canvas hover:bg-subtle'
            "
            @click="settings.setDraftInsertPosition(opt.value)"
          >
            <div
              class="flex items-center gap-1.5 text-[13px] font-medium"
              :class="settings.draftInsertPosition === opt.value ? 'text-accent-text' : 'text-ink'"
            >
              <ArrowUpToLine v-if="opt.value === 'top'" class="w-4 h-4 shrink-0" />
              <ArrowDownToLine v-else class="w-4 h-4 shrink-0" />
              <span>{{ opt.label }}</span>
            </div>
            <div class="text-[11px] leading-snug text-ink-muted">
              {{ opt.desc }}
            </div>
          </button>
        </div>
      </section>
    </div>

    <template #footer>
      <span class="text-xs text-ink-muted">设置自动保存在本地并即时生效</span>
      <button type="button" class="btn btn-primary" @click="uiStore.closeSettingsModal()">完成</button>
    </template>
  </BaseModal>
</template>
