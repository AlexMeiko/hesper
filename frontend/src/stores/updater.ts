import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { api, parseAppError } from '@/api/client'
import {
  ErrorCode,
  UpdateDownloadStatus,
  type AppError,
  type AppInfo,
  type UpdateCheckResult,
  type UpdateDownloadProgress,
  type UpdateDownloadResult,
} from '@/api/types'
import { t } from '@/i18n'
import { useSettingsStore } from './settings'
import { useUiStore } from './ui'

export interface UpdateDownloadProgressState {
  bytesDownloaded: number
  totalBytes: number
  percent: number
}

const DEFAULT_RELEASES_URL = 'https://github.com/AlexMeiko/hesper/releases'

function makeUpdateTaskId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `updater-${crypto.randomUUID()}`
  }
  return `updater-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`
}

export function formatVersionTag(version?: string | null): string {
  const trimmed = (version ?? '').trim()
  if (!trimmed) return ''
  return trimmed.startsWith('v') ? trimmed : `v${trimmed}`
}

/**
 * Manages running binary version metadata, GitHub Releases update checks,
 * SHA-256 verified release downloads, and throttled `updater:progress` events.
 */
export const useUpdaterStore = defineStore('updater', () => {
  const settings = useSettingsStore()
  const uiStore = useUiStore()

  const appInfo = ref<AppInfo | null>(null)
  const checking = ref<boolean>(false)
  const checkResult = ref<UpdateCheckResult | null>(null)
  const checkError = ref<AppError | null>(null)

  const downloading = ref<boolean>(false)
  const downloadTaskId = ref<string>('')
  const downloadStatus = ref<UpdateDownloadStatus | ''>('')
  const downloadProgress = ref<UpdateDownloadProgressState>({
    bytesDownloaded: 0,
    totalBytes: 0,
    percent: 0,
  })
  const downloadResult = ref<UpdateDownloadResult | null>(null)
  const downloadedReleaseLabel = ref<string>('')
  const downloadedVersion = ref<string>('')
  const downloadError = ref<AppError | null>(null)
  const cancelRequested = ref<boolean>(false)

  let startupInitialized = false
  let pickingSavePath = false
  let inflightAppInfo: Promise<AppInfo | null> | null = null
  let inflightCheck: Promise<UpdateCheckResult | null> | null = null
  let inflightCheckHasNonSilentCaller = false

  const hasVisibleUpdate = computed<boolean>(() =>
    Boolean(
      checkResult.value?.hasUpdate &&
        checkResult.value.latestVersion &&
        checkResult.value.latestVersion !== settings.ignoredUpdateVersion,
    ),
  )

  const isCurrentUpdateIgnored = computed<boolean>(() =>
    Boolean(
      checkResult.value?.hasUpdate &&
        checkResult.value.latestVersion &&
        checkResult.value.latestVersion === settings.ignoredUpdateVersion,
    ),
  )

  const currentVersionLabel = computed<string>(() =>
    formatVersionTag(appInfo.value?.version || checkResult.value?.currentVersion || ''),
  )

  const latestVersionLabel = computed<string>(() => {
    const res = checkResult.value
    if (!res) return ''
    if (res.tagName?.trim()) return res.tagName.trim()
    return formatVersionTag(res.latestVersion)
  })

  async function loadAppInfo(): Promise<AppInfo | null> {
    if (inflightAppInfo) return inflightAppInfo
    const observedLocaleTick = settings.getBrowserLocaleTick()
    inflightAppInfo = api
      .getAppInfo()
      .then((info) => {
        appInfo.value = info
        if (info?.systemLocale) {
          settings.setOsSystemLocale(info.systemLocale, observedLocaleTick)
        }
        return info
      })
      .catch(() => null)
      .finally(() => {
        inflightAppInfo = null
      })
    return inflightAppInfo
  }

  async function checkForUpdates(opts?: { silent?: boolean }): Promise<UpdateCheckResult | null> {
    const silent = Boolean(opts?.silent)
    if (!silent) {
      inflightCheckHasNonSilentCaller = true
      checkError.value = null
      downloadError.value = null
    }
    if (inflightCheck) {
      return inflightCheck
    }

    checking.value = true
    const prevLatestVersion = (checkResult.value?.latestVersion ?? '').trim()
    const run = api
      .checkForUpdates()
      .then((res) => {
        checkResult.value = res
        checkError.value = null
        const nextLatestVersion = (res.latestVersion ?? '').trim()
        if (
          !downloading.value &&
          ((prevLatestVersion && nextLatestVersion !== prevLatestVersion) ||
            (downloadedVersion.value && nextLatestVersion !== downloadedVersion.value))
        ) {
          downloadResult.value = null
          downloadedReleaseLabel.value = ''
          downloadedVersion.value = ''
        }
        return res
      })
      .catch((err) => {
        if (inflightCheckHasNonSilentCaller) {
          checkError.value = parseAppError(err)
        }
        return null
      })
      .finally(() => {
        checking.value = false
        inflightCheck = null
        inflightCheckHasNonSilentCaller = false
      })

    inflightCheck = run
    return run
  }

  async function initStartupCheck(): Promise<void> {
    if (startupInitialized) return
    startupInitialized = true
    await loadAppInfo()
    if (settings.autoCheckUpdates) {
      await checkForUpdates({ silent: true })
    }
  }

  function applyDownloadProgress(evt: UpdateDownloadProgress) {
    if (!evt || typeof evt.taskId !== 'string' || !evt.taskId) return
    if (!downloading.value || evt.taskId !== downloadTaskId.value) return

    downloadStatus.value = evt.status
    const bytesDownloaded = Number.isFinite(evt.bytesDownloaded) ? Math.max(0, evt.bytesDownloaded) : 0
    const totalBytes = Number.isFinite(evt.totalBytes) ? Math.max(0, evt.totalBytes) : 0
    const percent =
      Number.isFinite(evt.percent) && evt.percent >= 0
        ? Math.min(100, evt.percent)
        : totalBytes > 0
          ? Math.min(100, (bytesDownloaded / totalBytes) * 100)
          : 0

    downloadProgress.value = {
      bytesDownloaded,
      totalBytes,
      percent,
    }
  }

  async function downloadLatestUpdate(): Promise<UpdateDownloadResult | null> {
    if (downloading.value || pickingSavePath || checking.value) return null
    const res = checkResult.value
    if (!res || !res.hasUpdate || !res.supportedAutoDownload || !res.assetUrl || !res.expectedSha256) {
      return null
    }

    const targetReleaseLabel = res.tagName?.trim() || formatVersionTag(res.latestVersion)
    const targetVersion = (res.latestVersion ?? '').trim()

    downloadError.value = null
    downloadResult.value = null
    downloadedReleaseLabel.value = ''
    downloadedVersion.value = ''

    let destPath = ''
    pickingSavePath = true
    try {
      destPath = await api.pickUpdateSavePath(res.assetName || 'Hesper-update')
    } catch (err) {
      downloadError.value = parseAppError(err)
      return null
    } finally {
      pickingSavePath = false
    }

    if (!destPath) {
      return null
    }

    const taskId = makeUpdateTaskId()
    downloading.value = true
    cancelRequested.value = false
    downloadTaskId.value = taskId
    downloadStatus.value = UpdateDownloadStatus.UpdateDownloadRunning
    downloadProgress.value = {
      bytesDownloaded: 0,
      totalBytes: res.assetSize ?? 0,
      percent: 0,
    }

    try {
      const result = await api.downloadUpdate({
        taskId,
        assetUrl: res.assetUrl,
        assetName: res.assetName,
        expectedSha256: res.expectedSha256,
        expectedSize: res.assetSize,
        destPath,
      })
      downloadResult.value = result
      downloadedReleaseLabel.value = targetReleaseLabel
      downloadedVersion.value = targetVersion
      downloadStatus.value = UpdateDownloadStatus.UpdateDownloadSucceeded
      downloadProgress.value = {
        bytesDownloaded: result.bytesWritten,
        totalBytes: result.bytesWritten || (res.assetSize ?? 0),
        percent: 100,
      }
      downloadError.value = null
      uiStore.notify('success', t('core.updater.downloadComplete'), result.savedPath)
      return result
    } catch (err) {
      const appErr = parseAppError(err)
      if (appErr.code === ErrorCode.ErrStatementCanceled) {
        downloadStatus.value = UpdateDownloadStatus.UpdateDownloadCanceled
        downloadError.value = null
        uiStore.notify('info', t('core.updater.downloadCanceled'))
      } else {
        downloadStatus.value = UpdateDownloadStatus.UpdateDownloadFailed
        downloadError.value = appErr
        uiStore.notify('error', t('core.updater.downloadFailed'), appErr.message)
      }
      return null
    } finally {
      downloading.value = false
      cancelRequested.value = false
      downloadTaskId.value = ''
    }
  }

  async function cancelDownload(): Promise<boolean> {
    const id = downloadTaskId.value
    if (!downloading.value || !id) return false
    cancelRequested.value = true
    try {
      const accepted = await api.cancelUpdateDownload(id)
      if (!accepted && downloading.value && downloadTaskId.value === id) {
        cancelRequested.value = false
      }
      return accepted
    } catch {
      if (downloading.value && downloadTaskId.value === id) {
        cancelRequested.value = false
      }
      return false
    }
  }

  async function openReleasePage(): Promise<void> {
    const releaseUrl = checkResult.value?.releaseUrl?.trim()
    const repoUrl = appInfo.value?.repoUrl?.trim()
    const fallbackUrl = repoUrl
      ? repoUrl.endsWith('/releases')
        ? repoUrl
        : `${repoUrl.replace(/\/+$/, '')}/releases`
      : DEFAULT_RELEASES_URL
    const url = releaseUrl || fallbackUrl
    try {
      await api.openReleaseURL(url)
    } catch (err) {
      const appErr = parseAppError(err)
      uiStore.notify('error', t('core.updater.openReleaseFailed'), appErr.message)
    }
  }

  function ignoreCurrentUpdate() {
    const latest = checkResult.value?.latestVersion?.trim()
    if (!latest) return
    settings.setIgnoredUpdateVersion(latest)
  }

  function clearIgnoredVersion() {
    settings.clearIgnoredUpdateVersion()
  }

  return {
    appInfo,
    checking,
    checkResult,
    checkError,
    downloading,
    downloadTaskId,
    downloadStatus,
    downloadProgress,
    downloadResult,
    downloadedReleaseLabel,
    downloadError,
    cancelRequested,
    hasVisibleUpdate,
    isCurrentUpdateIgnored,
    currentVersionLabel,
    latestVersionLabel,
    loadAppInfo,
    initStartupCheck,
    checkForUpdates,
    applyDownloadProgress,
    downloadLatestUpdate,
    cancelDownload,
    openReleasePage,
    ignoreCurrentUpdate,
    clearIgnoredVersion,
  }
})
