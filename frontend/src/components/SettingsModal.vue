<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import {
  AlertCircle,
  ArrowDownToLine,
  ArrowUpToLine,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  Copy,
  Download,
  ExternalLink,
  Globe,
  Loader2,
  MessageSquareText,
  Monitor,
  Moon,
  PanelRight,
  RefreshCw,
  ShieldCheck,
  SlidersHorizontal,
  Sun,
  Table2,
  Type,
  X,
} from 'lucide-vue-next'
import { api } from '@/api/client'
import { UpdateDownloadStatus } from '@/api/types'
import { useI18n } from '@/i18n'
import {
  useSettingsStore,
  type DraftInsertPosition,
  type FontScale,
  type GridEditSurface,
  type LocalePreference,
  type ThemePreference,
} from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { formatVersionTag, useUpdaterStore } from '@/stores/updater'
import { copyToClipboard } from '@/utils/clipboard'
import { formatBytes } from '@/utils/format'
import BaseModal from './BaseModal.vue'

const settings = useSettingsStore()
const uiStore = useUiStore()
const updaterStore = useUpdaterStore()
const { t } = useI18n()

const releaseNotesExpanded = ref(true)
const copiedSavedPath = ref(false)
let copiedTimer: number | null = null

const platformLabel = computed(() => {
  const os = updaterStore.appInfo?.os?.trim()
  const arch = updaterStore.appInfo?.arch?.trim()
  if (os && arch) return `${os}/${arch}`
  return os || arch || ''
})

const shortCommit = computed(() => {
  const commit = updaterStore.appInfo?.commit?.trim()
  if (!commit) return ''
  return commit.length > 10 ? commit.slice(0, 8) : commit
})

const formattedPublishedDate = computed(() => {
  const raw = updaterStore.checkResult?.publishedAt?.trim()
  if (!raw) return ''
  const idx = raw.indexOf('T')
  return idx > 0 ? raw.slice(0, idx) : raw
})

const downloadPercentRounded = computed(() =>
  Math.max(0, Math.min(100, Math.round(updaterStore.downloadProgress.percent))),
)

const downloadStatusLabel = computed(() =>
  updaterStore.downloadStatus === UpdateDownloadStatus.UpdateDownloadVerifying
    ? t('core.settings.updates.verifyingSha')
    : t('core.settings.updates.downloadingPkg'),
)

const detectedSystemLocaleLabel = computed(() => {
  const name = settings.detectedSystemLocale === 'zh-CN' ? t('core.locale.zhCN') : t('core.locale.enUS')
  const rawTag = settings.detectedSystemLocaleTag
  return rawTag ? `${name} (${rawTag})` : name
})

watch(
  () => uiStore.settingsModalOpen,
  (isOpen) => {
    if (isOpen && !updaterStore.appInfo && api.isWailsRuntime()) {
      void updaterStore.loadAppInfo()
    }
  },
  { immediate: true },
)

onBeforeUnmount(() => {
  if (copiedTimer !== null) {
    window.clearTimeout(copiedTimer)
    copiedTimer = null
  }
})

async function copySavedPath() {
  const savedPath = updaterStore.downloadResult?.savedPath
  if (!savedPath) return
  const ok = await copyToClipboard(savedPath)
  if (ok) {
    copiedSavedPath.value = true
    if (copiedTimer !== null) {
      window.clearTimeout(copiedTimer)
    }
    copiedTimer = window.setTimeout(() => {
      copiedSavedPath.value = false
      copiedTimer = null
    }, 2000)
    uiStore.notify('success', t('core.settings.updates.copiedPathToast'))
  } else {
    uiStore.notify('error', t('core.settings.updates.copyPathFailedToast'))
  }
}

const localeOptions = computed<
  {
    value: LocalePreference
    label: string
    desc: string
  }[]
>(() => [
  {
    value: 'system',
    label: t('core.settings.language.system'),
    desc: t('core.settings.language.systemDesc'),
  },
  {
    value: 'zh-CN',
    label: '简体中文',
    desc: t('core.settings.language.zhCNDesc'),
  },
  {
    value: 'en-US',
    label: 'English',
    desc: t('core.settings.language.enUSDesc'),
  },
])

const themeOptions = computed<
  {
    value: ThemePreference
    label: string
    desc: string
  }[]
>(() => [
  { value: 'system', label: t('core.settings.theme.system'), desc: t('core.settings.theme.systemDesc') },
  { value: 'light', label: t('core.settings.theme.light'), desc: t('core.settings.theme.lightDesc') },
  { value: 'dark', label: t('core.settings.theme.dark'), desc: t('core.settings.theme.darkDesc') },
])

const fontScaleOptions = computed<
  {
    value: FontScale
    label: string
    spec: string
    samplePx: string
  }[]
>(() => [
  { value: 'compact', label: t('core.settings.fontScale.compact'), spec: t('core.settings.fontScale.compactSpec'), samplePx: '12px' },
  { value: 'standard', label: t('core.settings.fontScale.standard'), spec: t('core.settings.fontScale.standardSpec'), samplePx: '13px' },
  { value: 'comfortable', label: t('core.settings.fontScale.comfortable'), spec: t('core.settings.fontScale.comfortableSpec'), samplePx: '14px' },
])

const editSurfaceOptions = computed<
  {
    value: GridEditSurface
    label: string
    desc: string
  }[]
>(() => [
  {
    value: 'popover',
    label: t('core.settings.editSurface.popover'),
    desc: t('core.settings.editSurface.popoverDesc'),
  },
  {
    value: 'drawer',
    label: t('core.settings.editSurface.drawer'),
    desc: t('core.settings.editSurface.drawerDesc'),
  },
])

const draftPositionOptions = computed<
  {
    value: DraftInsertPosition
    label: string
    desc: string
  }[]
>(() => [
  { value: 'top', label: t('core.settings.draftPos.top'), desc: t('core.settings.draftPos.topDesc') },
  { value: 'bottom', label: t('core.settings.draftPos.bottom'), desc: t('core.settings.draftPos.bottomDesc') },
])
</script>

<template>
  <BaseModal
    :open="uiStore.settingsModalOpen"
    max-width-class="max-w-xl"
    test-id="settings-modal"
    @close="uiStore.closeSettingsModal()"
  >
    <template #header>
      <div class="flex items-center gap-2">
        <SlidersHorizontal class="w-4 h-4 text-accent" />
        <span class="font-semibold text-sm text-ink">{{ t('core.settings.title') }}</span>
      </div>
    </template>

    <!-- Body -->
    <div class="p-5 space-y-6 overflow-y-auto">
      <!-- Section 1: Theme Mode -->
      <section class="space-y-2.5">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-1.5 text-[13px] font-medium text-ink">
            <Sun class="w-4 h-4 text-ink-muted" />
            <span>{{ t('core.settings.theme.title') }}</span>
          </div>
          <span v-if="settings.themePreference === 'system'" class="text-xs text-ink-muted">
            {{ t('core.settings.theme.active', { mode: settings.theme === 'dark' ? t('core.settings.theme.dark') : t('core.settings.theme.light') }) }}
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

      <!-- Section 2: Interface Language -->
      <section data-testid="settings-language-section" class="space-y-2.5">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-1.5 text-[13px] font-medium text-ink">
            <Globe class="w-4 h-4 text-ink-muted" />
            <span>{{ t('core.settings.language.title') }}</span>
          </div>
          <span data-testid="detected-system-locale" class="text-xs text-ink-muted">
            {{ t('core.settings.language.detected', { locale: detectedSystemLocaleLabel }) }}
          </span>
        </div>

        <div class="grid grid-cols-3 gap-2.5">
          <button
            v-for="opt in localeOptions"
            :key="opt.value"
            type="button"
            :data-testid="`locale-option-${opt.value}`"
            :aria-pressed="settings.localePreference === opt.value"
            class="rounded-lg border p-3 text-left flex flex-col gap-1.5 cursor-pointer outline-none transition-colors"
            :class="
              settings.localePreference === opt.value
                ? 'border-accent bg-accent-soft'
                : 'border-border bg-canvas hover:bg-subtle'
            "
            @click="settings.setLocalePreference(opt.value)"
          >
            <div
              class="flex items-center gap-1.5 text-[13px] font-medium"
              :class="settings.localePreference === opt.value ? 'text-accent-text' : 'text-ink'"
            >
              <Monitor v-if="opt.value === 'system'" class="w-4 h-4 shrink-0" />
              <Globe v-else class="w-4 h-4 shrink-0" />
              <span>{{ opt.label }}</span>
            </div>
            <div class="text-[11px] leading-snug text-ink-muted">
              {{ opt.desc }}
            </div>
          </button>
        </div>

        <div
          v-if="settings.localeStorageFailed"
          data-testid="locale-storage-warning"
          class="rounded-md border border-warning/40 bg-warning-soft px-3 py-2 flex items-start gap-2 text-xs text-warning"
        >
          <AlertCircle class="w-4 h-4 shrink-0 mt-0.5" />
          <span>{{ t('core.settings.language.storageWarning') }}</span>
        </div>
      </section>

      <div class="border-t border-border" />

      <!-- Section 3: Font Scale -->
      <section class="space-y-2.5">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-1.5 text-[13px] font-medium text-ink">
            <Type class="w-4 h-4 text-ink-muted" />
            <span>{{ t('core.settings.fontScale.title') }}</span>
          </div>
          <span class="text-xs text-ink-muted">
            {{ t('core.settings.fontScale.hint') }}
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
            <span>{{ t('core.settings.editSurface.title') }}</span>
          </div>
          <span class="text-xs text-ink-muted">
            {{ t('core.settings.editSurface.hint') }}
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
            <span>{{ t('core.settings.draftPos.title') }}</span>
          </div>
          <span class="text-xs text-ink-muted">
            {{ t('core.settings.draftPos.hint') }}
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

      <div class="border-t border-border" />

      <!-- Section 5: App Version & Updates -->
      <section data-testid="settings-update-section" class="space-y-3">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-1.5 text-[13px] font-medium text-ink">
            <Download class="w-4 h-4 text-ink-muted" />
            <span>{{ t('core.settings.updates.title') }}</span>
          </div>
          <button
            type="button"
            data-testid="check-updates-btn"
            class="btn btn-sm"
            :disabled="updaterStore.checking || updaterStore.downloading"
            @click="updaterStore.checkForUpdates()"
          >
            <Loader2 v-if="updaterStore.checking" class="w-3.5 h-3.5 animate-spin" />
            <RefreshCw v-else class="w-3.5 h-3.5" />
            <span>{{ updaterStore.checking ? t('core.settings.updates.checking') : t('core.settings.updates.checkBtn') }}</span>
          </button>
        </div>

        <!-- Running version & auto-check preference -->
        <div class="rounded-lg border border-border bg-canvas p-3 space-y-2.5">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap items-center gap-2 text-xs">
              <span class="text-ink-muted">{{ t('core.settings.updates.currentVersion') }}</span>
              <span
                data-testid="current-app-version"
                class="font-mono-tabular font-semibold text-ink px-1.5 py-0.5 rounded bg-subtle"
              >
                {{ updaterStore.currentVersionLabel || 'v0.5.0-dev' }}
              </span>
              <span
                v-if="shortCommit"
                class="font-mono-tabular text-[11px] text-ink-muted"
                :title="updaterStore.appInfo?.commit"
              >
                {{ shortCommit }}
              </span>
              <span v-if="platformLabel" class="font-mono-tabular text-[11px] text-ink-muted">
                {{ platformLabel }}
              </span>
            </div>
            <span v-if="updaterStore.appInfo?.buildDate" class="font-mono-tabular text-[11px] text-ink-faint">
              {{ updaterStore.appInfo.buildDate }}
            </span>
          </div>

          <label class="flex items-center justify-between gap-3 pt-2 border-t border-border cursor-pointer select-none">
            <div class="space-y-0.5">
              <div class="text-xs font-medium text-ink">{{ t('core.settings.updates.autoCheck') }}</div>
              <div class="text-[11px] text-ink-muted">{{ t('core.settings.updates.autoCheckDesc') }}</div>
            </div>
            <input
              type="checkbox"
              data-testid="auto-check-updates-checkbox"
              class="w-4 h-4 accent-[var(--accent)] cursor-pointer shrink-0"
              :checked="settings.autoCheckUpdates"
              @change="settings.setAutoCheckUpdates(($event.target as HTMLInputElement).checked)"
            />
          </label>

          <div
            v-if="settings.ignoredUpdateVersion && !updaterStore.checkResult?.hasUpdate"
            class="flex items-center justify-between gap-2 pt-2 border-t border-border text-xs text-ink-muted"
          >
            <span>
              {{ t('core.settings.updates.ignoredVersion') }}
              <span class="font-mono-tabular text-ink">{{ formatVersionTag(settings.ignoredUpdateVersion) }}</span>
            </span>
            <button
              type="button"
              data-testid="clear-ignored-update-btn"
              class="btn btn-ghost btn-xs"
              @click="updaterStore.clearIgnoredVersion()"
            >
              {{ t('core.settings.updates.restoreReminder') }}
            </button>
          </div>
        </div>

        <!-- Check error state -->
        <div
          v-if="updaterStore.checkError"
          data-testid="update-check-error"
          class="rounded-lg border border-danger/35 bg-danger-soft p-3 flex items-start justify-between gap-3"
        >
          <div class="flex items-start gap-2 min-w-0">
            <AlertCircle class="w-4 h-4 text-danger shrink-0 mt-0.5" />
            <div class="min-w-0 space-y-0.5">
              <div class="text-xs font-medium text-danger">{{ updaterStore.checkError.message }}</div>
              <div
                v-if="updaterStore.checkError.detail && updaterStore.checkError.detail !== updaterStore.checkError.message"
                class="text-[11px] text-ink-secondary break-words"
              >
                {{ updaterStore.checkError.detail }}
              </div>
            </div>
          </div>
          <button
            type="button"
            data-testid="retry-check-updates-btn"
            class="btn btn-xs shrink-0"
            :disabled="updaterStore.checking"
            @click="updaterStore.checkForUpdates()"
          >
            {{ t('core.common.retry') }}
          </button>
        </div>

        <!-- No release yet -->
        <div
          v-else-if="updaterStore.checkResult?.noReleaseYet"
          data-testid="update-no-release"
          class="rounded-lg border border-success/35 bg-success-soft px-3 py-2.5 flex items-center justify-between gap-2 text-xs text-success"
        >
          <div class="flex items-center gap-2">
            <CheckCircle2 class="w-4 h-4 shrink-0" />
            <span class="font-medium">{{ t('core.settings.updates.noRelease') }}</span>
          </div>
          <button
            type="button"
            data-testid="open-release-page-btn"
            class="btn btn-ghost btn-xs text-inherit"
            @click="updaterStore.openReleasePage()"
          >
            <ExternalLink class="w-3.5 h-3.5" />
            <span>{{ t('core.settings.updates.openReleasePage') }}</span>
          </button>
        </div>

        <!-- Up to date -->
        <div
          v-else-if="updaterStore.checkResult && !updaterStore.checkResult.hasUpdate"
          data-testid="update-up-to-date"
          class="rounded-lg border border-success/35 bg-success-soft px-3 py-2.5 flex items-center justify-between gap-2 text-xs text-success"
        >
          <div class="flex items-center gap-2">
            <CheckCircle2 class="w-4 h-4 shrink-0" />
            <span class="font-medium">{{ t('core.settings.updates.upToDate') }}</span>
          </div>
          <span v-if="updaterStore.latestVersionLabel" class="font-mono-tabular text-[11px] opacity-85">
            {{ t('core.settings.updates.latestTag', { version: updaterStore.latestVersionLabel }) }}
          </span>
        </div>

        <!-- Update available -->
        <div
          v-else-if="updaterStore.checkResult?.hasUpdate"
          data-testid="update-available-card"
          class="rounded-lg border border-accent/45 bg-accent-soft/45 p-3 space-y-2.5"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap items-center gap-2">
              <span class="text-xs font-semibold text-accent-text">
                {{ t('core.settings.updates.newVersionFound', { version: updaterStore.latestVersionLabel }) }}
              </span>
              <span
                v-if="updaterStore.isCurrentUpdateIgnored"
                class="text-[11px] px-1.5 py-0.5 rounded bg-subtle text-ink-muted"
              >
                {{ t('core.settings.updates.reminderIgnored') }}
              </span>
            </div>
            <span v-if="formattedPublishedDate" class="font-mono-tabular text-[11px] text-ink-muted">
              {{ formattedPublishedDate }}
            </span>
          </div>

          <!-- Release notes (collapsible + scrollable plain text, never v-html) -->
          <div v-if="updaterStore.checkResult.releaseNotes" class="rounded-md border border-border bg-canvas/85">
            <button
              type="button"
              data-testid="toggle-release-notes-btn"
              class="w-full px-2.5 py-1.5 flex items-center justify-between text-[11px] font-medium text-ink-secondary bg-transparent border-0 cursor-pointer hover:text-ink"
              @click="releaseNotesExpanded = !releaseNotesExpanded"
            >
              <span>{{ t('core.settings.updates.releaseNotes') }}</span>
              <ChevronUp v-if="releaseNotesExpanded" class="w-3.5 h-3.5" />
              <ChevronDown v-else class="w-3.5 h-3.5" />
            </button>
            <div v-if="releaseNotesExpanded" class="px-2.5 pb-2.5 border-t border-border/70">
              <pre
                data-testid="update-release-notes"
                class="m-0 pt-2 max-h-36 overflow-y-auto whitespace-pre-wrap break-words font-sans text-xs text-ink-secondary leading-relaxed"
              >{{ updaterStore.checkResult.releaseNotes }}</pre>
              <div v-if="updaterStore.checkResult.releaseNotesTruncated" class="mt-1.5 text-[11px] text-ink-muted">
                {{ t('core.settings.updates.releaseNotesTruncated') }}
              </div>
            </div>
          </div>

          <!-- Asset metadata + SHA-256 badge -->
          <div
            v-if="updaterStore.checkResult.assetName || updaterStore.checkResult.expectedSha256"
            class="flex flex-wrap items-center justify-between gap-2 text-[11px]"
          >
            <div v-if="updaterStore.checkResult.assetName" class="flex items-center gap-1.5 min-w-0 text-ink-secondary">
              <span class="font-mono-tabular truncate">{{ updaterStore.checkResult.assetName }}</span>
              <span v-if="updaterStore.checkResult.assetSize" class="font-mono-tabular text-ink-muted shrink-0">
                {{ formatBytes(updaterStore.checkResult.assetSize) }}
              </span>
            </div>
            <span
              v-if="updaterStore.checkResult.expectedSha256"
              data-testid="update-sha256-badge"
              class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded border border-success/35 bg-success-soft text-success font-mono-tabular"
              :title="`SHA-256: ${updaterStore.checkResult.expectedSha256}`"
            >
              <ShieldCheck class="w-3.5 h-3.5 shrink-0" />
              <span>SHA-256 {{ updaterStore.checkResult.expectedSha256.slice(0, 12) }}...</span>
            </span>
          </div>

          <div
            v-if="!updaterStore.checkResult.supportedAutoDownload"
            class="text-[11px] text-ink-muted"
          >
            {{ t('core.settings.updates.unsupportedAutoDownload') }}
          </div>

          <!-- Action buttons -->
          <div class="flex flex-wrap items-center gap-2 pt-0.5">
            <button
              type="button"
              data-testid="download-update-btn"
              class="btn btn-primary btn-sm"
              :disabled="!updaterStore.checkResult.supportedAutoDownload || updaterStore.downloading || updaterStore.checking"
              @click="updaterStore.downloadLatestUpdate()"
            >
              <Download class="w-3.5 h-3.5" />
              <span>{{ t('core.settings.updates.downloadBtn') }}</span>
            </button>

            <button
              type="button"
              data-testid="open-release-page-btn"
              class="btn btn-sm"
              @click="updaterStore.openReleasePage()"
            >
              <ExternalLink class="w-3.5 h-3.5" />
              <span>{{ t('core.settings.updates.openReleasePage') }}</span>
            </button>

            <button
              v-if="!updaterStore.isCurrentUpdateIgnored"
              type="button"
              data-testid="ignore-update-btn"
              class="btn btn-ghost btn-sm ml-auto"
              :disabled="updaterStore.downloading"
              @click="updaterStore.ignoreCurrentUpdate()"
            >
              {{ t('core.settings.updates.ignoreBtn') }}
            </button>
            <button
              v-else
              type="button"
              data-testid="clear-ignored-update-btn"
              class="btn btn-ghost btn-sm ml-auto"
              @click="updaterStore.clearIgnoredVersion()"
            >
              {{ t('core.settings.updates.unignoreBtn') }}
            </button>
          </div>
        </div>

        <!-- Downloading progress -->
        <div
          v-if="updaterStore.downloading"
          data-testid="update-download-progress"
          class="rounded-lg border border-border-strong bg-canvas p-3 space-y-2"
        >
          <div class="flex items-center justify-between gap-2 text-xs">
            <div class="flex items-center gap-1.5 text-ink font-medium">
              <Loader2 class="w-3.5 h-3.5 animate-spin text-accent" />
              <span>{{ downloadStatusLabel }}</span>
            </div>
            <div class="font-mono-tabular text-[11px] text-ink-muted">
              {{ formatBytes(updaterStore.downloadProgress.bytesDownloaded) }} /
              {{
                updaterStore.downloadProgress.totalBytes > 0
                  ? formatBytes(updaterStore.downloadProgress.totalBytes)
                  : t('core.settings.updates.calculating')
              }}
              · {{ downloadPercentRounded }}%
            </div>
          </div>

          <div
            role="progressbar"
            :aria-valuenow="downloadPercentRounded"
            aria-valuemin="0"
            aria-valuemax="100"
            class="h-2 w-full rounded-full bg-subtle overflow-hidden"
          >
            <div
              class="h-full bg-accent transition-all duration-150"
              :style="{ width: `${downloadPercentRounded}%` }"
            />
          </div>

          <div class="flex justify-end">
            <button
              type="button"
              data-testid="cancel-download-btn"
              class="btn btn-xs"
              :disabled="updaterStore.cancelRequested"
              @click="updaterStore.cancelDownload()"
            >
              <X class="w-3.5 h-3.5" />
              <span>{{ updaterStore.cancelRequested ? t('core.settings.updates.canceling') : t('core.settings.updates.cancelDownload') }}</span>
            </button>
          </div>
        </div>

        <!-- Verified download complete -->
        <div
          v-if="updaterStore.downloadResult && !updaterStore.downloading"
          data-testid="update-download-complete"
          class="rounded-lg border border-success/40 bg-success-soft p-3 space-y-2"
        >
          <div class="flex items-center justify-between gap-2">
            <div class="flex items-center gap-1.5 text-xs font-semibold text-success">
              <ShieldCheck class="w-4 h-4 shrink-0" />
              <span>
                {{ t('core.settings.updates.shaVerified') }}<template v-if="updaterStore.downloadedReleaseLabel"> · {{ updaterStore.downloadedReleaseLabel }}</template>
              </span>
            </div>
            <button
              type="button"
              data-testid="copy-saved-path-btn"
              class="btn btn-xs"
              @click="copySavedPath()"
            >
              <Check v-if="copiedSavedPath" class="w-3.5 h-3.5 text-success" />
              <Copy v-else class="w-3.5 h-3.5" />
              <span>{{ copiedSavedPath ? t('core.common.copied') : t('core.settings.updates.copyPath') }}</span>
            </button>
          </div>
          <div data-testid="update-saved-path" class="font-mono-tabular text-xs text-ink break-all">
            {{ updaterStore.downloadResult.savedPath }}
          </div>
          <div class="font-mono-tabular text-[11px] text-ink-secondary break-all">
            SHA-256: {{ updaterStore.downloadResult.verifiedSha256 }}
          </div>
          <div class="text-[11px] text-ink-muted">
            {{ t('core.settings.updates.manualInstallHint') }}
          </div>
        </div>

        <!-- Download error -->
        <div
          v-if="updaterStore.downloadError && !updaterStore.downloading"
          data-testid="update-download-error"
          class="rounded-lg border border-danger/35 bg-danger-soft p-3 flex items-start justify-between gap-3"
        >
          <div class="flex items-start gap-2 min-w-0">
            <AlertCircle class="w-4 h-4 text-danger shrink-0 mt-0.5" />
            <div class="min-w-0 space-y-0.5">
              <div class="text-xs font-medium text-danger">{{ updaterStore.downloadError.message }}</div>
              <div
                v-if="
                  updaterStore.downloadError.detail &&
                  updaterStore.downloadError.detail !== updaterStore.downloadError.message
                "
                class="text-[11px] text-ink-secondary break-words"
              >
                {{ updaterStore.downloadError.detail }}
              </div>
            </div>
          </div>
          <button
            v-if="updaterStore.checkResult?.supportedAutoDownload"
            type="button"
            data-testid="retry-download-btn"
            class="btn btn-xs shrink-0"
            :disabled="updaterStore.checking || updaterStore.downloading"
            @click="updaterStore.downloadLatestUpdate()"
          >
            {{ t('core.common.retry') }}
          </button>
        </div>
      </section>
    </div>

    <template #footer>
      <span class="text-xs text-ink-muted">{{ t('core.settings.footerHint') }}</span>
      <button type="button" class="btn btn-primary" @click="uiStore.closeSettingsModal()">{{ t('core.common.done') }}</button>
    </template>
  </BaseModal>
</template>
