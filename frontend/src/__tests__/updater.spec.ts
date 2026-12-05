import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { api } from '@/api/client'
import {
  ErrorCode,
  UpdateDownloadStatus,
  type AppInfo,
  type UpdateCheckResult,
  type UpdateDownloadProgress,
  type UpdateDownloadResult,
} from '@/api/types'
import App from '@/App.vue'
import SettingsModal from '@/components/SettingsModal.vue'
import TopBar from '@/components/TopBar.vue'
import { useSettingsStore } from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { useUpdaterStore } from '@/stores/updater'
import * as clipboard from '@/utils/clipboard'

enableAutoUnmount(afterEach)

const SAMPLE_SHA256 = 'a'.repeat(64)

function makeAppInfo(overrides: Partial<AppInfo> = {}): AppInfo {
  return {
    version: '0.5.0-dev',
    commit: '1d8a280abcdef1234',
    buildDate: '2026-12-05T10:00:00Z',
    os: 'windows',
    arch: 'amd64',
    repoUrl: 'https://github.com/AlexMeiko/hesper',
    ...overrides,
  }
}

function makeUpdateAvailable(overrides: Partial<UpdateCheckResult> = {}): UpdateCheckResult {
  return {
    currentVersion: '0.5.0-dev',
    latestVersion: '0.6.0',
    tagName: 'v0.6.0',
    hasUpdate: true,
    noReleaseYet: false,
    releaseName: 'Hesper v0.6.0',
    releaseNotes: '## 新特性\n- 应用内更新检查\n- SHA-256 校验下载',
    releaseNotesTruncated: false,
    releaseUrl: 'https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0',
    publishedAt: '2026-12-05T08:30:00Z',
    assetName: 'Hesper-0.6.0-windows-x86_64.zip',
    assetUrl: 'https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0-windows-x86_64.zip',
    assetSize: 24 * 1024 * 1024,
    expectedSha256: SAMPLE_SHA256,
    supportedAutoDownload: true,
    checkedAt: '2026-12-05T09:00:00Z',
    ...overrides,
  }
}

describe('In-app updater store, TopBar badge, SettingsModal UI, and App lifecycle', () => {
  beforeEach(() => {
    localStorage.clear()
    setActivePinia(createPinia())
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('persists autoCheckUpdates (default true) and ignoredUpdateVersion in localStorage', async () => {
    const settings = useSettingsStore()
    expect(settings.autoCheckUpdates).toBe(true)
    expect(settings.ignoredUpdateVersion).toBe('')

    settings.setAutoCheckUpdates(false)
    settings.setIgnoredUpdateVersion('0.6.0')
    expect(localStorage.getItem('sqlm:autoCheckUpdates')).toBe('false')
    expect(localStorage.getItem('sqlm:ignoredUpdateVersion')).toBe('0.6.0')

    // Recreate Pinia store to confirm persistence across reloads
    setActivePinia(createPinia())
    const restored = useSettingsStore()
    expect(restored.autoCheckUpdates).toBe(false)
    expect(restored.ignoredUpdateVersion).toBe('0.6.0')

    restored.clearIgnoredUpdateVersion()
    expect(restored.ignoredUpdateVersion).toBe('')
    expect(localStorage.getItem('sqlm:ignoredUpdateVersion')).toBeNull()
  })

  it('runs silent startup check when autoCheckUpdates is enabled and swallows offline errors without toasts', async () => {
    const uiStore = useUiStore()
    const updaterStore = useUpdaterStore()

    const infoSpy = vi.spyOn(api, 'getAppInfo').mockResolvedValue(makeAppInfo())
    const checkSpy = vi.spyOn(api, 'checkForUpdates').mockRejectedValue({
      code: ErrorCode.ErrConnectionFailed,
      message: '网络不可达',
      retrySafe: true,
    })

    await updaterStore.initStartupCheck()

    expect(infoSpy).toHaveBeenCalledTimes(1)
    expect(checkSpy).toHaveBeenCalledTimes(1)
    expect(updaterStore.appInfo?.version).toBe('0.5.0-dev')
    expect(updaterStore.checking).toBe(false)
    expect(updaterStore.checkResult).toBeNull()
    expect(updaterStore.checkError).toBeNull()
    expect(uiStore.toasts).toHaveLength(0)
    expect(uiStore.hasOpenModal).toBe(false)
  })

  it('skips startup update check when autoCheckUpdates is disabled in settings', async () => {
    const settings = useSettingsStore()
    settings.setAutoCheckUpdates(false)
    const updaterStore = useUpdaterStore()

    const infoSpy = vi.spyOn(api, 'getAppInfo').mockResolvedValue(makeAppInfo())
    const checkSpy = vi.spyOn(api, 'checkForUpdates').mockResolvedValue(makeUpdateAvailable())

    await updaterStore.initStartupCheck()

    expect(infoSpy).toHaveBeenCalledTimes(1)
    expect(checkSpy).not.toHaveBeenCalled()
    expect(updaterStore.appInfo?.os).toBe('windows')
  })

  it('wires App.vue mount/unmount progress subscription and respects isWailsRuntime guard', async () => {
    vi.spyOn(api, 'listConnections').mockResolvedValue([])
    vi.spyOn(api, 'onSessionStateChanged').mockReturnValue(() => {})
    vi.spyOn(api, 'onTransferProgress').mockReturnValue(() => {})

    // 1. Default headless test environment (isWailsRuntime === false): never fires unmocked RPCs
    const getInfoDefaultSpy = vi.spyOn(api, 'getAppInfo')
    const checkDefaultSpy = vi.spyOn(api, 'checkForUpdates')
    const defaultApp = mount(App, {
      global: { stubs: { ExplorerSidebar: true, TopBar: true, SettingsModal: true } },
    })
    await flushPromises()
    expect(getInfoDefaultSpy).not.toHaveBeenCalled()
    expect(checkDefaultSpy).not.toHaveBeenCalled()
    defaultApp.unmount()

    // 2. Wails runtime available: runs silent startup check and subscribes/unsubscribes updater progress
    setActivePinia(createPinia())
    vi.spyOn(api, 'isWailsRuntime').mockReturnValue(true)
    vi.spyOn(api, 'listConnections').mockResolvedValue([])
    vi.spyOn(api, 'getAppInfo').mockResolvedValue(makeAppInfo())
    vi.spyOn(api, 'checkForUpdates').mockResolvedValue(makeUpdateAvailable())
    const unsubProgress = vi.fn()
    const progressHandlers: Array<(evt: UpdateDownloadProgress) => void> = []
    vi.spyOn(api, 'onUpdateDownloadProgress').mockImplementation((cb) => {
      progressHandlers.push(cb)
      return unsubProgress
    })

    const wailsApp = mount(App, {
      global: { stubs: { ExplorerSidebar: true, TopBar: true, SettingsModal: true } },
    })
    await flushPromises()

    const updaterStore = useUpdaterStore()
    expect(updaterStore.appInfo?.version).toBe('0.5.0-dev')
    expect(updaterStore.hasVisibleUpdate).toBe(true)
    expect(progressHandlers).toHaveLength(1)

    wailsApp.unmount()
    expect(unsubProgress).toHaveBeenCalledTimes(1)
  })

  it('handles manual update check states: update available, up-to-date, no release yet, and retryable error', async () => {
    const uiStore = useUiStore()
    const updaterStore = useUpdaterStore()
    updaterStore.appInfo = makeAppInfo()
    uiStore.openSettingsModal()

    const checkSpy = vi.spyOn(api, 'checkForUpdates')
    const wrapper = mount(SettingsModal)
    expect(wrapper.find('[data-testid="settings-update-section"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="current-app-version"]').text()).toBe('v0.5.0-dev')

    // 1. Update available with release notes and SHA-256 badge
    checkSpy.mockResolvedValueOnce(makeUpdateAvailable({ releaseNotesTruncated: true }))
    await wrapper.find('[data-testid="check-updates-btn"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="update-available-card"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('发现新版本 v0.6.0')
    expect(wrapper.text()).toContain('Hesper-0.6.0-windows-x86_64.zip')
    expect(wrapper.find('[data-testid="update-sha256-badge"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="update-release-notes"]').text()).toContain('SHA-256 校验下载')
    expect(wrapper.text()).toContain('说明内容较长已截断')
    expect((wrapper.find('[data-testid="download-update-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // Collapse and re-expand release notes
    await wrapper.find('[data-testid="toggle-release-notes-btn"]').trigger('click')
    expect(wrapper.find('[data-testid="update-release-notes"]').exists()).toBe(false)
    await wrapper.find('[data-testid="toggle-release-notes-btn"]').trigger('click')
    expect(wrapper.find('[data-testid="update-release-notes"]').exists()).toBe(true)

    // 2. Unsupported auto-download disables download button but keeps release page button enabled
    checkSpy.mockResolvedValueOnce(
      makeUpdateAvailable({
        supportedAutoDownload: false,
        assetName: '',
        assetUrl: '',
        expectedSha256: '',
      }),
    )
    await wrapper.find('[data-testid="check-updates-btn"]').trigger('click')
    await flushPromises()
    expect((wrapper.find('[data-testid="download-update-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((wrapper.find('[data-testid="open-release-page-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // 3. Up-to-date
    checkSpy.mockResolvedValueOnce({
      currentVersion: '0.6.0',
      latestVersion: '0.6.0',
      tagName: 'v0.6.0',
      hasUpdate: false,
      supportedAutoDownload: false,
      checkedAt: '2026-12-05T09:05:00Z',
    })
    await wrapper.find('[data-testid="check-updates-btn"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="update-up-to-date"]').text()).toContain('当前已是最新版本')

    // 4. No release yet
    checkSpy.mockResolvedValueOnce({
      currentVersion: '0.5.0-dev',
      hasUpdate: false,
      noReleaseYet: true,
      supportedAutoDownload: false,
      checkedAt: '2026-12-05T09:06:00Z',
    })
    await wrapper.find('[data-testid="check-updates-btn"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="update-no-release"]').text()).toContain('暂未发布正式版本')

    // 5. Manual check failure shows inline error and retry button works
    checkSpy.mockRejectedValueOnce({
      code: ErrorCode.ErrConnectionFailed,
      message: 'GitHub API 请求超时',
      detail: 'context deadline exceeded',
      retrySafe: true,
    })
    await wrapper.find('[data-testid="check-updates-btn"]').trigger('click')
    await flushPromises()
    const errorBox = wrapper.find('[data-testid="update-check-error"]')
    expect(errorBox.exists()).toBe(true)
    expect(errorBox.text()).toContain('GitHub API 请求超时')

    checkSpy.mockResolvedValueOnce(makeUpdateAvailable())
    await wrapper.find('[data-testid="retry-check-updates-btn"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="update-check-error"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="update-available-card"]').exists()).toBe(true)
  })

  it('shows TopBar update badge, opens SettingsModal on click, and hides badge when ignored', async () => {
    const uiStore = useUiStore()
    const updaterStore = useUpdaterStore()
    const settings = useSettingsStore()

    vi.spyOn(api, 'hasDesktopWindowControls').mockReturnValue(false)
    const topBar = mount(TopBar)
    expect(topBar.find('[data-testid="topbar-update-badge"]').exists()).toBe(false)

    updaterStore.checkResult = makeUpdateAvailable()
    await nextTick()

    const badge = topBar.find('[data-testid="topbar-update-badge"]')
    expect(badge.exists()).toBe(true)
    expect(badge.text()).toContain('更新 v0.6.0')

    await badge.trigger('click')
    expect(uiStore.settingsModalOpen).toBe(true)

    const modal = mount(SettingsModal)
    await modal.find('[data-testid="ignore-update-btn"]').trigger('click')
    await nextTick()

    expect(settings.ignoredUpdateVersion).toBe('0.6.0')
    expect(updaterStore.hasVisibleUpdate).toBe(false)
    expect(topBar.find('[data-testid="topbar-update-badge"]').exists()).toBe(false)

    // Un-ignoring restores the TopBar badge
    await modal.find('[data-testid="clear-ignored-update-btn"]').trigger('click')
    await nextTick()
    expect(settings.ignoredUpdateVersion).toBe('')
    expect(updaterStore.hasVisibleUpdate).toBe(true)
    expect(topBar.find('[data-testid="topbar-update-badge"]').exists()).toBe(true)

    // Ignoring 0.6.0 still surfaces a newer release 0.7.0
    updaterStore.ignoreCurrentUpdate()
    expect(updaterStore.hasVisibleUpdate).toBe(false)
    updaterStore.checkResult = makeUpdateAvailable({ latestVersion: '0.7.0', tagName: 'v0.7.0' })
    await nextTick()
    expect(updaterStore.hasVisibleUpdate).toBe(true)
    expect(topBar.find('[data-testid="topbar-update-badge"]').text()).toContain('更新 v0.7.0')
  })

  it('downloads update with live progress events, verifies SHA-256 completion, and copies saved path', async () => {
    const uiStore = useUiStore()
    const updaterStore = useUpdaterStore()
    updaterStore.appInfo = makeAppInfo()
    updaterStore.checkResult = makeUpdateAvailable()
    uiStore.openSettingsModal()

    const destPath = 'C:\\Downloads\\Hesper-0.6.0-windows-x86_64.zip'
    const pickSpy = vi.spyOn(api, 'pickUpdateSavePath').mockResolvedValueOnce(destPath)
    let resolveDownload!: (res: UpdateDownloadResult) => void
    const downloadSpy = vi.spyOn(api, 'downloadUpdate').mockImplementationOnce(
      () =>
        new Promise<UpdateDownloadResult>((resolve) => {
          resolveDownload = resolve
        }),
    )
    const copySpy = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)

    const wrapper = mount(SettingsModal)
    await wrapper.find('[data-testid="download-update-btn"]').trigger('click')
    await nextTick()

    expect(pickSpy).toHaveBeenCalledWith('Hesper-0.6.0-windows-x86_64.zip')
    expect(downloadSpy).toHaveBeenCalledTimes(1)
    const req = downloadSpy.mock.calls[0][0]
    expect(req).toMatchObject({
      assetUrl: 'https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0-windows-x86_64.zip',
      assetName: 'Hesper-0.6.0-windows-x86_64.zip',
      expectedSha256: SAMPLE_SHA256,
      expectedSize: 24 * 1024 * 1024,
      destPath,
    })
    expect(req.taskId).toBeTruthy()
    expect(updaterStore.downloading).toBe(true)
    expect(wrapper.find('[data-testid="update-download-progress"]').exists()).toBe(true)

    // Unrelated task progress event must be ignored
    updaterStore.applyDownloadProgress({
      taskId: 'some-other-task',
      status: UpdateDownloadStatus.UpdateDownloadRunning,
      bytesDownloaded: 999999,
      totalBytes: 1000000,
      percent: 99,
    })
    await nextTick()
    expect(updaterStore.downloadProgress.percent).toBe(0)

    // Matching running + verifying progress events update UI accurately
    updaterStore.applyDownloadProgress({
      taskId: req.taskId!,
      status: UpdateDownloadStatus.UpdateDownloadRunning,
      bytesDownloaded: 12 * 1024 * 1024,
      totalBytes: 24 * 1024 * 1024,
      percent: 50,
    })
    await nextTick()
    expect(wrapper.find('[data-testid="update-download-progress"]').text()).toContain('50%')
    expect(wrapper.find('[role="progressbar"]').attributes('aria-valuenow')).toBe('50')

    updaterStore.applyDownloadProgress({
      taskId: req.taskId!,
      status: UpdateDownloadStatus.UpdateDownloadVerifying,
      bytesDownloaded: 24 * 1024 * 1024,
      totalBytes: 24 * 1024 * 1024,
      percent: 100,
    })
    await nextTick()
    expect(wrapper.find('[data-testid="update-download-progress"]').text()).toContain('正在校验 SHA-256')

    // Resolve download with verified SHA-256
    resolveDownload({
      taskId: req.taskId!,
      savedPath: destPath,
      bytesWritten: 24 * 1024 * 1024,
      verifiedSha256: SAMPLE_SHA256,
    })
    await flushPromises()

    expect(updaterStore.downloading).toBe(false)
    const completeBox = wrapper.find('[data-testid="update-download-complete"]')
    expect(completeBox.exists()).toBe(true)
    expect(completeBox.text()).toContain('SHA-256 校验通过 · v0.6.0')
    expect(wrapper.find('[data-testid="update-saved-path"]').text()).toBe(destPath)

    await wrapper.find('[data-testid="copy-saved-path-btn"]').trigger('click')
    await flushPromises()
    expect(copySpy).toHaveBeenCalledWith(destPath)
  })

  it('handles canceled save dialog, active download cancellation, and SHA-256 mismatch error cleanly', async () => {
    const uiStore = useUiStore()
    const updaterStore = useUpdaterStore()
    updaterStore.appInfo = makeAppInfo()
    updaterStore.checkResult = makeUpdateAvailable()
    uiStore.openSettingsModal()

    const wrapper = mount(SettingsModal)

    // 1. User dismisses native save dialog -> silent no-op
    vi.spyOn(api, 'pickUpdateSavePath').mockResolvedValueOnce('')
    const downloadSpy = vi.spyOn(api, 'downloadUpdate')
    await wrapper.find('[data-testid="download-update-btn"]').trigger('click')
    await flushPromises()
    expect(downloadSpy).not.toHaveBeenCalled()
    expect(updaterStore.downloadError).toBeNull()

    // 2. Active download canceled via button
    vi.spyOn(api, 'pickUpdateSavePath').mockResolvedValueOnce('/tmp/Hesper.AppImage')
    let rejectDownload!: (err: unknown) => void
    downloadSpy.mockImplementationOnce(
      () =>
        new Promise<UpdateDownloadResult>((_resolve, reject) => {
          rejectDownload = reject
        }),
    )
    const cancelSpy = vi.spyOn(api, 'cancelUpdateDownload').mockResolvedValueOnce(true)

    await wrapper.find('[data-testid="download-update-btn"]').trigger('click')
    await nextTick()
    const activeTaskId = updaterStore.downloadTaskId
    expect(activeTaskId).toBeTruthy()

    await wrapper.find('[data-testid="cancel-download-btn"]').trigger('click')
    expect(cancelSpy).toHaveBeenCalledWith(activeTaskId)

    rejectDownload({
      code: ErrorCode.ErrStatementCanceled,
      message: '下载已取消',
      retrySafe: true,
    })
    await flushPromises()

    expect(updaterStore.downloading).toBe(false)
    expect(updaterStore.downloadStatus).toBe(UpdateDownloadStatus.UpdateDownloadCanceled)
    expect(updaterStore.downloadError).toBeNull()
    expect(wrapper.find('[data-testid="update-download-error"]').exists()).toBe(false)

    // 3. SHA-256 verification mismatch surfaces clear inline error without completion state
    vi.spyOn(api, 'pickUpdateSavePath').mockResolvedValueOnce('/tmp/Hesper.AppImage')
    downloadSpy.mockRejectedValueOnce({
      code: ErrorCode.ErrInternal,
      message: '安装包 SHA-256 校验失败，已自动删除损坏的临时文件',
      detail: 'expected aaaa..., got bbbb...',
      retrySafe: true,
    })

    await wrapper.find('[data-testid="download-update-btn"]').trigger('click')
    await flushPromises()

    expect(updaterStore.downloading).toBe(false)
    expect(updaterStore.downloadResult).toBeNull()
    const dlErrBox = wrapper.find('[data-testid="update-download-error"]')
    expect(dlErrBox.exists()).toBe(true)
    expect(dlErrBox.text()).toContain('SHA-256 校验失败')
    expect(wrapper.find('[data-testid="retry-download-btn"]').exists()).toBe(true)
  })

  it('opens GitHub release URL via backend allowlisted OpenReleaseURL and handles fallback or rejection', async () => {
    const uiStore = useUiStore()
    const updaterStore = useUpdaterStore()
    updaterStore.appInfo = makeAppInfo()
    updaterStore.checkResult = makeUpdateAvailable()

    const openSpy = vi.spyOn(api, 'openReleaseURL').mockResolvedValueOnce(undefined)
    await updaterStore.openReleasePage()
    expect(openSpy).toHaveBeenCalledWith('https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0')

    // Fallback to repoUrl/releases when no releaseUrl is loaded yet
    updaterStore.checkResult = null
    openSpy.mockResolvedValueOnce(undefined)
    await updaterStore.openReleasePage()
    expect(openSpy).toHaveBeenCalledWith('https://github.com/AlexMeiko/hesper/releases')

    // Rejection from allowlist check notifies user cleanly
    openSpy.mockRejectedValueOnce({
      code: ErrorCode.ErrInvalidArgument,
      message: '仅允许打开官方 GitHub 发布页链接',
      retrySafe: false,
    })
    await updaterStore.openReleasePage()
    expect(uiStore.toasts.some((t) => t.kind === 'error' && t.detail?.includes('仅允许打开官方 GitHub'))).toBe(true)
  })

  it('preserves exact save path with leading and trailing spaces without trimming', async () => {
    const updaterStore = useUpdaterStore()
    updaterStore.appInfo = makeAppInfo()
    updaterStore.checkResult = makeUpdateAvailable()

    const spacedPath = ' /tmp/release dir /Hesper-0.6.0-x86_64.AppImage '
    vi.spyOn(api, 'pickUpdateSavePath').mockResolvedValueOnce(spacedPath)
    const downloadSpy = vi.spyOn(api, 'downloadUpdate').mockResolvedValueOnce({
      taskId: 'task-spaced',
      savedPath: spacedPath,
      bytesWritten: 1024,
      verifiedSha256: SAMPLE_SHA256,
    })

    const res = await updaterStore.downloadLatestUpdate()
    expect(res?.savedPath).toBe(spacedPath)
    expect(downloadSpy).toHaveBeenCalledTimes(1)
    expect(downloadSpy.mock.calls[0][0].destPath).toBe(spacedPath)
  })

  it('restores cancel controls when cancelUpdateDownload returns false or rejects and surfaces terminal non-cancel errors', async () => {
    const uiStore = useUiStore()
    const updaterStore = useUpdaterStore()
    updaterStore.appInfo = makeAppInfo()
    updaterStore.checkResult = makeUpdateAvailable()
    uiStore.openSettingsModal()

    vi.spyOn(api, 'pickUpdateSavePath').mockResolvedValueOnce('/tmp/Hesper.AppImage')
    let rejectDownload!: (err: unknown) => void
    vi.spyOn(api, 'downloadUpdate').mockImplementationOnce(
      () =>
        new Promise<UpdateDownloadResult>((_resolve, reject) => {
          rejectDownload = reject
        }),
    )
    const cancelSpy = vi
      .spyOn(api, 'cancelUpdateDownload')
      .mockResolvedValueOnce(false)
      .mockRejectedValueOnce(new Error('ipc transient failure'))
      .mockResolvedValueOnce(true)

    const wrapper = mount(SettingsModal)
    await wrapper.find('[data-testid="download-update-btn"]').trigger('click')
    await nextTick()

    const cancelBtn = wrapper.find('[data-testid="cancel-download-btn"]')
    expect((cancelBtn.element as HTMLButtonElement).disabled).toBe(false)

    // 1. Backend returns false -> cancel button must be re-enabled
    await cancelBtn.trigger('click')
    await flushPromises()
    expect(cancelSpy).toHaveBeenCalledTimes(1)
    expect(updaterStore.cancelRequested).toBe(false)
    expect((wrapper.find('[data-testid="cancel-download-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // 2. Backend rejects -> cancel button must also be re-enabled
    await wrapper.find('[data-testid="cancel-download-btn"]').trigger('click')
    await flushPromises()
    expect(cancelSpy).toHaveBeenCalledTimes(2)
    expect(updaterStore.cancelRequested).toBe(false)
    expect((wrapper.find('[data-testid="cancel-download-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // 3. Even if cancel succeeds right before a real non-cancel terminal error, surface the real error
    await wrapper.find('[data-testid="cancel-download-btn"]').trigger('click')
    await flushPromises()
    expect(updaterStore.cancelRequested).toBe(true)

    rejectDownload({
      code: ErrorCode.ErrInternal,
      message: '磁盘空间不足，写入失败',
      retrySafe: true,
    })
    await flushPromises()

    expect(updaterStore.downloading).toBe(false)
    expect(updaterStore.downloadStatus).toBe(UpdateDownloadStatus.UpdateDownloadFailed)
    expect(updaterStore.downloadError?.message).toContain('磁盘空间不足')
    expect(wrapper.find('[data-testid="update-download-error"]').text()).toContain('磁盘空间不足')
  })

  it('labels completed download version unambiguously across check state changes and disables download while checking', async () => {
    const uiStore = useUiStore()
    const updaterStore = useUpdaterStore()
    updaterStore.appInfo = makeAppInfo()
    updaterStore.checkResult = makeUpdateAvailable({ latestVersion: '0.6.0', tagName: 'v0.6.0' })
    uiStore.openSettingsModal()

    vi.spyOn(api, 'pickUpdateSavePath').mockResolvedValueOnce('/tmp/Hesper-0.6.0.AppImage')
    let resolveDownload!: (res: UpdateDownloadResult) => void
    vi.spyOn(api, 'downloadUpdate').mockImplementationOnce(
      () =>
        new Promise<UpdateDownloadResult>((resolve) => {
          resolveDownload = resolve
        }),
    )

    const wrapper = mount(SettingsModal)
    await wrapper.find('[data-testid="download-update-btn"]').trigger('click')
    await nextTick()

    // Suppose a newer release replaces checkResult while the v0.6.0 download is still in flight
    updaterStore.checkResult = makeUpdateAvailable({ latestVersion: '0.7.0', tagName: 'v0.7.0' })
    await nextTick()

    resolveDownload({
      taskId: updaterStore.downloadTaskId,
      savedPath: '/tmp/Hesper-0.6.0.AppImage',
      bytesWritten: 24 * 1024 * 1024,
      verifiedSha256: SAMPLE_SHA256,
    })
    await flushPromises()

    // Completion card unambiguously identifies v0.6.0 even alongside v0.7.0 check state
    expect(updaterStore.downloadedReleaseLabel).toBe('v0.6.0')
    expect(wrapper.find('[data-testid="update-download-complete"]').text()).toContain('SHA-256 校验通过 · v0.6.0')
    expect(wrapper.find('[data-testid="update-available-card"]').text()).toContain('发现新版本 v0.7.0')

    // While a manual re-check is in flight, download button must be disabled
    let resolveCheck!: (res: UpdateCheckResult) => void
    vi.spyOn(api, 'checkForUpdates').mockImplementationOnce(
      () =>
        new Promise<UpdateCheckResult>((resolve) => {
          resolveCheck = resolve
        }),
    )
    const checkPromise = updaterStore.checkForUpdates()
    await nextTick()
    expect(updaterStore.checking).toBe(true)
    expect((wrapper.find('[data-testid="download-update-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // When subsequent idle check returns v0.7.0 (different from downloaded 0.6.0), stale completion is cleared
    resolveCheck(makeUpdateAvailable({ latestVersion: '0.7.0', tagName: 'v0.7.0' }))
    await checkPromise
    await flushPromises()
    expect(updaterStore.downloadResult).toBeNull()
    expect(updaterStore.downloadedReleaseLabel).toBe('')
    expect(wrapper.find('[data-testid="update-download-complete"]').exists()).toBe(false)
  })

  it('falls back to v0.0.0-dev when appInfo is unloaded and displays CI-derived dev versions', async () => {
    const uiStore = useUiStore()
    const updaterStore = useUpdaterStore()
    uiStore.openSettingsModal()

    const wrapper = mount(SettingsModal)
    expect(wrapper.find('[data-testid="current-app-version"]').text()).toBe('v0.0.0-dev')

    updaterStore.appInfo = makeAppInfo({ version: '0.1.1-dev.gabcdef0' })
    await nextTick()
    expect(wrapper.find('[data-testid="current-app-version"]').text()).toBe('v0.1.1-dev.gabcdef0')
  })
})
