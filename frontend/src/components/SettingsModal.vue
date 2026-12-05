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
import {
  useSettingsStore,
  type DraftInsertPosition,
  type FontScale,
  type GridEditSurface,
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
    ? '正在校验 SHA-256 摘要...'
    : '正在下载安装包...',
)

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
    uiStore.notify('success', '已复制保存路径')
  } else {
    uiStore.notify('error', '复制路径失败')
  }
}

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
    max-width-class="max-w-xl"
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

      <div class="border-t border-border" />

      <!-- Section 5: App Version & Updates -->
      <section data-testid="settings-update-section" class="space-y-3">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-1.5 text-[13px] font-medium text-ink">
            <Download class="w-4 h-4 text-ink-muted" />
            <span>应用版本与更新</span>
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
            <span>{{ updaterStore.checking ? '检查中...' : '检查更新' }}</span>
          </button>
        </div>

        <!-- Running version & auto-check preference -->
        <div class="rounded-lg border border-border bg-canvas p-3 space-y-2.5">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap items-center gap-2 text-xs">
              <span class="text-ink-muted">当前版本</span>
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
              <div class="text-xs font-medium text-ink">启动时自动检查更新</div>
              <div class="text-[11px] text-ink-muted">仅静默查询 GitHub Releases，离线时不弹窗打扰</div>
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
              已忽略版本
              <span class="font-mono-tabular text-ink">{{ formatVersionTag(settings.ignoredUpdateVersion) }}</span>
            </span>
            <button
              type="button"
              data-testid="clear-ignored-update-btn"
              class="btn btn-ghost btn-xs"
              @click="updaterStore.clearIgnoredVersion()"
            >
              恢复提醒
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
            重试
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
            <span class="font-medium">暂未发布正式版本</span>
          </div>
          <button
            type="button"
            data-testid="open-release-page-btn"
            class="btn btn-ghost btn-xs text-inherit"
            @click="updaterStore.openReleasePage()"
          >
            <ExternalLink class="w-3.5 h-3.5" />
            <span>打开发布页</span>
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
            <span class="font-medium">当前已是最新版本</span>
          </div>
          <span v-if="updaterStore.latestVersionLabel" class="font-mono-tabular text-[11px] opacity-85">
            最新 {{ updaterStore.latestVersionLabel }}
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
                发现新版本 {{ updaterStore.latestVersionLabel }}
              </span>
              <span
                v-if="updaterStore.isCurrentUpdateIgnored"
                class="text-[11px] px-1.5 py-0.5 rounded bg-subtle text-ink-muted"
              >
                已忽略提醒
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
              <span>更新说明</span>
              <ChevronUp v-if="releaseNotesExpanded" class="w-3.5 h-3.5" />
              <ChevronDown v-else class="w-3.5 h-3.5" />
            </button>
            <div v-if="releaseNotesExpanded" class="px-2.5 pb-2.5 border-t border-border/70">
              <pre
                data-testid="update-release-notes"
                class="m-0 pt-2 max-h-36 overflow-y-auto whitespace-pre-wrap break-words font-sans text-xs text-ink-secondary leading-relaxed"
              >{{ updaterStore.checkResult.releaseNotes }}</pre>
              <div v-if="updaterStore.checkResult.releaseNotesTruncated" class="mt-1.5 text-[11px] text-ink-muted">
                说明内容较长已截断，请点击「打开发布页」查看完整更新日志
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
            当前平台安装包未匹配到可用直连校验清单，请前往 GitHub 发布页手动下载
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
              <span>下载并校验安装包</span>
            </button>

            <button
              type="button"
              data-testid="open-release-page-btn"
              class="btn btn-sm"
              @click="updaterStore.openReleasePage()"
            >
              <ExternalLink class="w-3.5 h-3.5" />
              <span>打开发布页</span>
            </button>

            <button
              v-if="!updaterStore.isCurrentUpdateIgnored"
              type="button"
              data-testid="ignore-update-btn"
              class="btn btn-ghost btn-sm ml-auto"
              :disabled="updaterStore.downloading"
              @click="updaterStore.ignoreCurrentUpdate()"
            >
              忽略此版本
            </button>
            <button
              v-else
              type="button"
              data-testid="clear-ignored-update-btn"
              class="btn btn-ghost btn-sm ml-auto"
              @click="updaterStore.clearIgnoredVersion()"
            >
              取消忽略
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
                  : '计算中'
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
              <span>{{ updaterStore.cancelRequested ? '正在取消...' : '取消下载' }}</span>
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
                SHA-256 校验通过<template v-if="updaterStore.downloadedReleaseLabel"> · {{ updaterStore.downloadedReleaseLabel }}</template>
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
              <span>{{ copiedSavedPath ? '已复制' : '复制路径' }}</span>
            </button>
          </div>
          <div data-testid="update-saved-path" class="font-mono-tabular text-xs text-ink break-all">
            {{ updaterStore.downloadResult.savedPath }}
          </div>
          <div class="font-mono-tabular text-[11px] text-ink-secondary break-all">
            SHA-256: {{ updaterStore.downloadResult.verifiedSha256 }}
          </div>
          <div class="text-[11px] text-ink-muted">
            安装包已安全保存至本地，Hesper 不会自动执行下载文件，请手动解压或替换运行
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
            重试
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
