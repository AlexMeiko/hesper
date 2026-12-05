import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import { api } from '@/api/client'
import type { AppInfo } from '@/api/types'
import CommandPalette from '@/components/CommandPalette.vue'
import ConfirmDialog from '@/components/ConfirmDialog.vue'
import ConnectionModal from '@/components/ConnectionModal.vue'
import SettingsModal from '@/components/SettingsModal.vue'
import SSHSecretModal from '@/components/SSHSecretModal.vue'
import TopBar from '@/components/TopBar.vue'
import {
  LOCALE_STORAGE_KEY,
  allMessages,
  extractPlaceholders,
  formatMessage,
  getActiveLocale,
  getAllLocaleKeys,
  localeModules,
  matchSupportedLocale,
  normalizeLocaleTag,
  resolveSystemLocale,
  t,
  translate,
} from '@/i18n'
import { useSettingsStore } from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { useUpdaterStore } from '@/stores/updater'

enableAutoUnmount(afterEach)

function setNavigatorLocales(language: string, languages: string[] = language ? [language] : []) {
  Object.defineProperty(window.navigator, 'language', {
    value: language,
    configurable: true,
  })
  Object.defineProperty(window.navigator, 'languages', {
    value: languages,
    configurable: true,
  })
}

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

describe('i18n locale normalization and first-launch auto-detection', () => {
  beforeEach(() => {
    localStorage.clear()
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('normalizes BCP-47 and POSIX locale tags while safely ignoring C / POSIX', () => {
    expect(normalizeLocaleTag('zh_CN.UTF-8')).toBe('zh-CN')
    expect(normalizeLocaleTag('zh_TW.utf8')).toBe('zh-TW')
    expect(normalizeLocaleTag('zh-Hans')).toBe('zh-Hans')
    expect(normalizeLocaleTag('en_GB@euro')).toBe('en-GB')
    expect(normalizeLocaleTag('fr_FR.ISO-8859-1')).toBe('fr-FR')
    expect(normalizeLocaleTag('ja_JP.UTF-8')).toBe('ja-JP')
    expect(normalizeLocaleTag('C')).toBe('')
    expect(normalizeLocaleTag('POSIX')).toBe('')
    expect(normalizeLocaleTag('C.UTF-8')).toBe('')
    expect(normalizeLocaleTag('   ')).toBe('')
  })

  it.each([
    ['zh-CN', 'zh-CN'],
    ['zh-TW', 'zh-CN'],
    ['zh-Hans', 'zh-CN'],
    ['zh_CN.UTF-8', 'zh-CN'],
    ['en-US', 'en-US'],
    ['en-GB', 'en-US'],
    ['fr-FR', 'en-US'],
    ['ja-JP', 'en-US'],
  ] as const)('auto-detects first-launch browser locale %s -> %s when localStorage is empty', (raw, expected) => {
    localStorage.clear()
    setNavigatorLocales(raw, [raw])
    setActivePinia(createPinia())

    const settings = useSettingsStore()
    expect(settings.localePreference).toBe('system')
    expect(settings.detectedSystemLocale).toBe(expected)
    expect(settings.locale).toBe(expected)
    expect(document.documentElement.lang).toBe(expected)
  })

  it('handles C.UTF-8 / POSIX safely without crashing and falls through to valid candidates or en-US', () => {
    expect(matchSupportedLocale('C.UTF-8')).toBeNull()
    expect(matchSupportedLocale('POSIX')).toBeNull()
    expect(resolveSystemLocale({ osSystemLocale: 'C.UTF-8', browserLanguages: ['zh-TW'] })).toBe('zh-CN')
    expect(resolveSystemLocale({ osSystemLocale: 'POSIX', browserLanguages: ['C.UTF-8'] })).toBe('en-US')

    localStorage.clear()
    setNavigatorLocales('C.UTF-8', ['C.UTF-8', 'POSIX'])
    setActivePinia(createPinia())

    const settings = useSettingsStore()
    expect(settings.localePreference).toBe('system')
    expect(settings.locale).toBe('en-US')
    expect(document.documentElement.lang).toBe('en-US')
  })

  it('updates active locale reactively when Go AppInfo.systemLocale arrives in system mode', async () => {
    localStorage.clear()
    setNavigatorLocales('en-US', ['en-US'])
    setActivePinia(createPinia())

    const settings = useSettingsStore()
    const updater = useUpdaterStore()
    expect(settings.localePreference).toBe('system')
    expect(settings.locale).toBe('en-US')

    vi.spyOn(api, 'getAppInfo').mockResolvedValue(makeAppInfo({ systemLocale: 'zh-CN' }))
    await updater.loadAppInfo()

    expect(settings.osSystemLocale).toBe('zh-CN')
    expect(settings.detectedSystemLocale).toBe('zh-CN')
    expect(settings.locale).toBe('zh-CN')
    expect(document.documentElement.lang).toBe('zh-CN')

    // C.UTF-8 from OS is ignored and falls back cleanly to browser locale
    settings.setOsSystemLocale('C.UTF-8')
    expect(settings.osSystemLocale).toBe('')
    expect(settings.locale).toBe('en-US')
  })

  it('reacts to window languagechange events in system mode and preserves manual override', () => {
    localStorage.clear()
    setNavigatorLocales('zh-CN', ['zh-CN'])
    setActivePinia(createPinia())

    const settings = useSettingsStore()
    expect(settings.localePreference).toBe('system')
    expect(settings.locale).toBe('zh-CN')
    expect(document.documentElement.lang).toBe('zh-CN')

    // Even if startup Go OS locale was set, a runtime languagechange event updates system detection
    settings.setOsSystemLocale('zh-CN')
    setNavigatorLocales('en-GB', ['en-GB'])
    window.dispatchEvent(new Event('languagechange'))

    expect(settings.detectedSystemLocale).toBe('en-US')
    expect(settings.locale).toBe('en-US')
    expect(document.documentElement.lang).toBe('en-US')

    // Switch to manual zh-CN; subsequent languagechange updates detectedSystemLocale only
    settings.setLocalePreference('zh-CN')
    setNavigatorLocales('fr-FR', ['fr-FR'])
    window.dispatchEvent(new Event('languagechange'))

    expect(settings.detectedSystemLocale).toBe('en-US')
    expect(settings.locale).toBe('zh-CN')
    expect(document.documentElement.lang).toBe('zh-CN')
  })

  it('falls back safely to system when localStorage contains an invalid locale preference', () => {
    localStorage.setItem(LOCALE_STORAGE_KEY, 'invalid-xx')
    setNavigatorLocales('ja-JP', ['ja-JP'])
    setActivePinia(createPinia())

    const settings = useSettingsStore()
    expect(settings.localePreference).toBe('system')
    expect(settings.locale).toBe('en-US')
  })

  it('falls back safely to system locale when localStorage throws outside Pinia or during store init', () => {
    localStorage.setItem(LOCALE_STORAGE_KEY, 'zh-CN')
    setNavigatorLocales('fr-FR', ['fr-FR'])
    const origGetItem = localStorage.getItem.bind(localStorage)
    const getItemSpy = vi.spyOn(localStorage, 'getItem').mockImplementation((key: string) => {
      if (key === LOCALE_STORAGE_KEY) {
        throw new DOMException('SecurityError')
      }
      return origGetItem(key)
    })

    // Outside active Pinia: resolveFallbackActiveLocale catches storage error and falls back to resolveSystemLocale()
    setActivePinia(undefined)
    expect(getActiveLocale()).toBe('en-US')
    expect(t('core.topbar.quickJump')).toBe('Quick Jump')
    expect(getItemSpy).toHaveBeenCalledWith(LOCALE_STORAGE_KEY)

    // Inside Pinia init: readStoredLocalePreference catches storage error and defaults to 'system'
    getItemSpy.mockClear()
    setActivePinia(createPinia())
    const settings = useSettingsStore()
    expect(getItemSpy).toHaveBeenCalledWith(LOCALE_STORAGE_KEY)
    expect(settings.localePreference).toBe('system')
    expect(settings.locale).toBe('en-US')
  })

  it('keeps runtime languagechange precedence over an in-flight startup loadAppInfo() response', async () => {
    localStorage.clear()
    setNavigatorLocales('zh-CN', ['zh-CN'])
    setActivePinia(createPinia())

    const settings = useSettingsStore()
    const updater = useUpdaterStore()
    expect(settings.locale).toBe('zh-CN')

    let resolveAppInfo!: (info: AppInfo) => void
    vi.spyOn(api, 'getAppInfo').mockImplementation(
      () =>
        new Promise<AppInfo>((resolve) => {
          resolveAppInfo = resolve
        }),
    )

    const pending = updater.loadAppInfo()

    // While getAppInfo() is in-flight, the runtime dispatches a languagechange to en-GB
    setNavigatorLocales('en-GB', ['en-GB'])
    window.dispatchEvent(new Event('languagechange'))
    expect(settings.detectedSystemLocale).toBe('en-US')
    expect(settings.detectedSystemLocaleTag).toBe('en-GB')
    expect(settings.locale).toBe('en-US')

    // Stale startup OS locale resolves afterward and must NOT override the newer languagechange
    resolveAppInfo(makeAppInfo({ systemLocale: 'zh-CN' }))
    await pending

    expect(settings.detectedSystemLocale).toBe('en-US')
    expect(settings.detectedSystemLocaleTag).toBe('en-GB')
    expect(settings.locale).toBe('en-US')
    expect(document.documentElement.lang).toBe('en-US')
  })
})

describe('SettingsModal language selector and localStorage persistence', () => {
  beforeEach(() => {
    localStorage.clear()
    setNavigatorLocales('zh-CN', ['zh-CN'])
    setActivePinia(createPinia())
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('switches system <-> en-US <-> zh-CN, persists to localStorage, and updates <html lang> and UI reactively', async () => {
    vi.spyOn(api, 'isWailsRuntime').mockReturnValue(false)
    const settings = useSettingsStore()
    const uiStore = useUiStore()
    settings.setOsSystemLocale('zh-CN')
    uiStore.openSettingsModal()

    const wrapper = mount(SettingsModal)
    await nextTick()

    expect(wrapper.find('[data-testid="settings-language-section"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="detected-system-locale"]').text()).toContain('zh-CN')
    expect(wrapper.text()).toContain('偏好设置')
    expect(wrapper.text()).toContain('跟随系统 (自动)')

    // Switch to English
    await wrapper.find('[data-testid="locale-option-en-US"]').trigger('click')
    await nextTick()

    expect(settings.localePreference).toBe('en-US')
    expect(settings.locale).toBe('en-US')
    expect(localStorage.getItem(LOCALE_STORAGE_KEY)).toBe('en-US')
    expect(document.documentElement.lang).toBe('en-US')
    expect(wrapper.text()).toContain('Preferences')
    expect(wrapper.text()).toContain('Appearance Theme')
    expect(wrapper.text()).toContain('Follow System (Auto)')
    expect(wrapper.text()).toContain('Check for Updates')
    expect(wrapper.text()).toContain('Done')

    // Recreate Pinia store to confirm reload persistence
    setActivePinia(createPinia())
    const reloaded = useSettingsStore()
    expect(reloaded.localePreference).toBe('en-US')
    expect(reloaded.locale).toBe('en-US')
    expect(document.documentElement.lang).toBe('en-US')

    // Switch back to original Pinia on mounted wrapper and toggle en-US -> zh-CN -> system
    wrapper.unmount()
    const pinia2 = createPinia()
    setActivePinia(pinia2)
    const settings2 = useSettingsStore()
    const ui2 = useUiStore()
    ui2.openSettingsModal()
    const wrapper2 = mount(SettingsModal, { global: { plugins: [pinia2] } })
    await nextTick()
    expect(wrapper2.text()).toContain('Preferences')

    await wrapper2.find('[data-testid="locale-option-zh-CN"]').trigger('click')
    await nextTick()
    expect(settings2.localePreference).toBe('zh-CN')
    expect(settings2.locale).toBe('zh-CN')
    expect(localStorage.getItem(LOCALE_STORAGE_KEY)).toBe('zh-CN')
    expect(document.documentElement.lang).toBe('zh-CN')
    expect(wrapper2.text()).toContain('偏好设置')
    expect(wrapper2.text()).toContain('完成')

    await wrapper2.find('[data-testid="locale-option-system"]').trigger('click')
    await nextTick()
    expect(settings2.localePreference).toBe('system')
    expect(localStorage.getItem(LOCALE_STORAGE_KEY)).toBe('system')
    expect(settings2.locale).toBe('zh-CN')
  })

  it('keeps SettingsModal detected-system-locale tag consistent after startup OS locale + runtime languagechange', async () => {
    vi.spyOn(api, 'isWailsRuntime').mockReturnValue(false)
    const settings = useSettingsStore()
    const uiStore = useUiStore()
    settings.setOsSystemLocale('zh-CN')
    uiStore.openSettingsModal()

    const wrapper = mount(SettingsModal)
    await nextTick()
    expect(settings.detectedSystemLocale).toBe('zh-CN')
    expect(settings.detectedSystemLocaleTag).toBe('zh-CN')
    expect(wrapper.find('[data-testid="detected-system-locale"]').text()).toContain('简体中文 (zh-CN)')

    // Runtime languagechange switches browser to en-GB: displayed tag must update to en-GB, never stale zh-CN
    setNavigatorLocales('en-GB', ['en-GB'])
    window.dispatchEvent(new Event('languagechange'))
    await nextTick()

    expect(settings.detectedSystemLocale).toBe('en-US')
    expect(settings.detectedSystemLocaleTag).toBe('en-GB')
    const badgeText = wrapper.find('[data-testid="detected-system-locale"]').text()
    expect(badgeText).toContain('English (en-GB)')
    expect(badgeText).not.toContain('zh-CN')
  })

  it('shows inline session-only warning in SettingsModal when localStorage.setItem throws and clears it on recovery', async () => {
    vi.spyOn(api, 'isWailsRuntime').mockReturnValue(false)
    const settings = useSettingsStore()
    const uiStore = useUiStore()
    uiStore.openSettingsModal()

    const wrapper = mount(SettingsModal)
    await nextTick()
    expect(wrapper.find('[data-testid="locale-storage-warning"]').exists()).toBe(false)

    const setItemSpy = vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
      throw new DOMException('QuotaExceededError')
    })

    await wrapper.find('[data-testid="locale-option-en-US"]').trigger('click')
    await nextTick()

    expect(setItemSpy).toHaveBeenCalledWith(LOCALE_STORAGE_KEY, 'en-US')
    expect(settings.localePreference).toBe('en-US')
    expect(settings.locale).toBe('en-US')
    expect(settings.localeStorageFailed).toBe(true)
    const warning = wrapper.find('[data-testid="locale-storage-warning"]')
    expect(warning.exists()).toBe(true)
    expect(warning.text()).toContain('current session only')

    // Subsequent successful save clears the warning banner
    setItemSpy.mockRestore()
    await wrapper.find('[data-testid="locale-option-zh-CN"]').trigger('click')
    await nextTick()

    expect(settings.localePreference).toBe('zh-CN')
    expect(settings.localeStorageFailed).toBe(false)
    expect(localStorage.getItem(LOCALE_STORAGE_KEY)).toBe('zh-CN')
    expect(wrapper.find('[data-testid="locale-storage-warning"]').exists()).toBe(false)
  })
})

describe('i18n dictionary integrity, key & placeholder parity across all namespaces', () => {
  it('enforces 100% key parity, placeholder parity, namespace prefixing, zero CJK in en-US, and zero full-width parens', () => {
    const expectedPrefix: Record<keyof typeof localeModules, string> = {
      core: 'core.',
      workbench: 'wb.',
      tools: 'tools.',
    }

    const cjkRegex = /[\u4e00-\u9fff]/
    const fullWidthParenRegex = /[\uFF08\uFF09]/
    let moduleKeyTotal = 0

    for (const [modName, mod] of Object.entries(localeModules) as [
      keyof typeof localeModules,
      (typeof localeModules)[keyof typeof localeModules],
    ][]) {
      const zhDict: Record<string, string> = mod['zh-CN']
      const enDict: Record<string, string> = mod['en-US']
      const zhKeys = Object.keys(zhDict).sort()
      const enKeys = Object.keys(enDict).sort()

      expect(enKeys, `Key mismatch in locale module "${modName}"`).toEqual(zhKeys)
      moduleKeyTotal += zhKeys.length

      const prefix = expectedPrefix[modName]
      for (const key of zhKeys) {
        expect(key.startsWith(prefix), `Key "${key}" in module "${modName}" must start with "${prefix}"`).toBe(true)

        const zhVal = zhDict[key]
        const enVal = enDict[key]
        expect(zhVal.trim().length, `Empty zh-CN value for "${key}"`).toBeGreaterThan(0)
        expect(enVal.trim().length, `Empty en-US value for "${key}"`).toBeGreaterThan(0)

        expect(
          extractPlaceholders(enVal),
          `Placeholder mismatch between zh-CN and en-US for "${key}"`,
        ).toEqual(extractPlaceholders(zhVal))

        expect(cjkRegex.test(enVal), `Untranslated CJK characters found in en-US key "${key}": ${enVal}`).toBe(false)
        expect(fullWidthParenRegex.test(zhVal), `Full-width parens found in zh-CN key "${key}"`).toBe(false)
        expect(fullWidthParenRegex.test(enVal), `Full-width parens found in en-US key "${key}"`).toBe(false)
      }
    }

    const mergedKeys = getAllLocaleKeys()
    expect(mergedKeys.length).toBe(moduleKeyTotal)
    expect(Object.keys(allMessages['en-US']).length).toBe(moduleKeyTotal)
    expect(mergedKeys.length).toBeGreaterThan(50)
  })

  it('formats template parameters accurately including 0, false, empty string, and missing params', () => {
    expect(formatMessage('Loaded {count} rows ({ok})', { count: 0, ok: false })).toBe('Loaded 0 rows (false)')
    expect(formatMessage('Prefix:{val}:Suffix', { val: '' })).toBe('Prefix::Suffix')
    expect(formatMessage('Keep {missing} token', {})).toBe('Keep {missing} token')

    expect(translate('zh-CN', 'core.topbar.updateBadge', { version: 'v0.6.0' })).toBe('更新 v0.6.0')
    expect(translate('en-US', 'core.topbar.updateBadge', { version: 'v0.6.0' })).toBe('Update v0.6.0')
  })
})

describe('Reactive English rendering across core shell and modal components', () => {
  beforeEach(() => {
    localStorage.setItem(LOCALE_STORAGE_KEY, 'en-US')
    setActivePinia(createPinia())
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('renders TopBar in English and switches live back to Chinese', async () => {
    vi.spyOn(api, 'hasDesktopWindowControls').mockReturnValue(false)
    const settings = useSettingsStore()
    const updater = useUpdaterStore()
    updater.checkResult = {
      currentVersion: '0.5.0',
      latestVersion: '0.6.0',
      tagName: 'v0.6.0',
      hasUpdate: true,
      supportedAutoDownload: true,
      checkedAt: '2026-12-05T10:00:00Z',
    }

    const wrapper = mount(TopBar)
    await nextTick()

    expect(wrapper.text()).toContain('New Connection')
    expect(wrapper.text()).toContain('New Query')
    expect(wrapper.text()).toContain('Quick Jump')
    expect(wrapper.text()).toContain('Update v0.6.0')
    expect(t('core.topbar.quickJump')).toBe('Quick Jump')

    settings.setLocalePreference('zh-CN')
    await nextTick()

    expect(wrapper.text()).toContain('新建连接')
    expect(wrapper.text()).toContain('新建查询')
    expect(wrapper.text()).toContain('快速跳转')
    expect(wrapper.text()).toContain('更新 v0.6.0')
  })

  it('renders CommandPalette, ConnectionModal, ConfirmDialog, and SSHSecretModal in English', async () => {
    const uiStore = useUiStore()

    uiStore.openCommandPalette()
    const palette = mount(CommandPalette)
    await nextTick()
    expect(palette.text()).toContain('New Database Connection')
    expect(palette.text()).toContain('Schema Diff')
    expect(palette.text()).toContain('ER Diagram')
    expect(palette.text()).toContain('Open Preferences')
    palette.unmount()
    uiStore.closeCommandPalette()

    uiStore.openNewConnectionModal()
    const connModal = mount(ConnectionModal)
    await nextTick()
    expect(connModal.text()).toContain('New Database Connection')
    expect(connModal.text()).toContain('Host')
    expect(connModal.text()).toContain('Port')
    expect(connModal.text()).toContain('Test Connection')
    expect(connModal.text()).toContain('Save & Connect')
    connModal.unmount()
    uiStore.closeConnectionModal()

    const confirmPromise = uiStore.requestConfirm({
      title: 'Confirm Action',
      message: 'Proceed with batch?',
      contextInfo: {
        database: 'app_db',
        showSchema: true,
        schema: 'public',
        schemaKnown: true,
        isBatch: true,
        batchTotalCount: 2,
      },
      batchStatements: [
        { index: 0, sql: 'DELETE FROM t', highRisk: true },
        { index: 1, sql: 'SELECT 1', highRisk: false },
      ],
    })
    const confirmDlg = mount(ConfirmDialog)
    await nextTick()
    expect(confirmDlg.text()).toContain('Confirm')
    expect(confirmDlg.text()).toContain('Cancel')
    expect(confirmDlg.text()).toContain('Database at batch start')
    expect(confirmDlg.text()).toContain('High Risk')
    uiStore.resolveConfirm(false)
    await confirmPromise
    confirmDlg.unmount()

    const sshPromise = uiStore.requestSSHSecret({
      hostPort: 'bastion:22',
      username: 'ubuntu',
      authMethod: 'password',
      needPassphrase: false,
      reason: '',
    })
    const sshModal = mount(SSHSecretModal)
    await nextTick()
    expect(sshModal.text()).toContain('Enter SSH Password')
    expect(sshModal.text()).toContain('Confirm & Continue')
    expect(sshModal.text()).toContain('Cancel')
    uiStore.resolveSSHSecret(null)
    await sshPromise
    sshModal.unmount()
  })
})
