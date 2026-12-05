import { defineStore } from 'pinia'
import { computed, ref, watch } from 'vue'
import {
  normalizeLocaleTag,
  readBrowserLocaleCandidates,
  resolveSystemLocaleDetail,
} from '@/i18n/detect'
import {
  LOCALE_STORAGE_KEY,
  VALID_LOCALE_PREFERENCES,
  type Locale,
  type LocalePreference,
} from '@/i18n/types'

export type { Locale, LocalePreference }
export type ThemeMode = 'light' | 'dark'
export type ThemePreference = 'system' | 'light' | 'dark'
export type FontScale = 'compact' | 'standard' | 'comfortable'
export type DraftInsertPosition = 'top' | 'bottom'
export type GridEditSurface = 'popover' | 'drawer'

export interface DensityMetrics {
  gridRowHeight: number
  treeConnHeight: number
  treeItemHeight: number
}

const VALID_THEME_PREFS: ThemePreference[] = ['system', 'light', 'dark']
const VALID_SCALES: FontScale[] = ['compact', 'standard', 'comfortable']
const VALID_DRAFT_POSITIONS: DraftInsertPosition[] = ['top', 'bottom']
const VALID_EDIT_SURFACES: GridEditSurface[] = ['popover', 'drawer']

// Single window-level listener shared across store instances to react to runtime
// OS/browser language changes without leaking listeners across test runs.
const browserLocaleTick = ref<number>(0)
if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('languagechange', () => {
    browserLocaleTick.value += 1
  })
}

function readStoredLocalePreference(): LocalePreference {
  try {
    const stored = localStorage.getItem(LOCALE_STORAGE_KEY) as LocalePreference | null
    return stored && VALID_LOCALE_PREFERENCES.includes(stored) ? stored : 'system'
  } catch {
    return 'system'
  }
}

function readSystemPrefersDark(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false
  }
  return window.matchMedia('(prefers-color-scheme: dark)').matches
}

function clampDrawerWidth(px: number): number {
  if (!Number.isFinite(px) || px <= 0) return 340
  return Math.max(260, Math.min(560, Math.round(px)))
}

export const useSettingsStore = defineStore('settings', () => {
  const storedTheme = localStorage.getItem('sqlm:theme') as ThemePreference | null
  const themePreference = ref<ThemePreference>(
    storedTheme && VALID_THEME_PREFS.includes(storedTheme) ? storedTheme : 'system',
  )
  const systemPrefersDark = ref<boolean>(readSystemPrefersDark())

  const localePreference = ref<LocalePreference>(readStoredLocalePreference())
  const localeStorageFailed = ref<boolean>(false)
  const osSystemLocale = ref<string>('')
  const osLocaleAtTick = ref<number>(-1)

  const storedScale = localStorage.getItem('sqlm:fontScale') as FontScale | null
  const fontScale = ref<FontScale>(storedScale && VALID_SCALES.includes(storedScale) ? storedScale : 'standard')

  const storedDraftPos = localStorage.getItem('sqlm:draftInsertPosition') as DraftInsertPosition | null
  const draftInsertPosition = ref<DraftInsertPosition>(
    storedDraftPos && VALID_DRAFT_POSITIONS.includes(storedDraftPos) ? storedDraftPos : 'top',
  )

  const storedEditSurface = localStorage.getItem('sqlm:gridEditSurface') as GridEditSurface | null
  const gridEditSurface = ref<GridEditSurface>(
    storedEditSurface && VALID_EDIT_SURFACES.includes(storedEditSurface) ? storedEditSurface : 'popover',
  )

  const cellDrawerWidth = ref<number>(clampDrawerWidth(Number(localStorage.getItem('sqlm:cellDrawerWidth'))))
  const sidebarWidth = ref<number>(Number(localStorage.getItem('sqlm:sidebarWidth')) || 288)
  const defaultPageSize = ref<number>(Number(localStorage.getItem('sqlm:pageSize')) || 200)
  const showWhitespace = ref<boolean>(localStorage.getItem('sqlm:showWhitespace') === 'true')
  const storedAutoCheckUpdates = localStorage.getItem('sqlm:autoCheckUpdates')
  const autoCheckUpdates = ref<boolean>(
    storedAutoCheckUpdates === null ? true : storedAutoCheckUpdates !== 'false',
  )
  const ignoredUpdateVersion = ref<string>((localStorage.getItem('sqlm:ignoredUpdateVersion') ?? '').trim())

  // Listen to OS color-scheme changes while in 'system' mode
  if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
    const mq = window.matchMedia('(prefers-color-scheme: dark)')
    const onSchemeChange = (ev: MediaQueryListEvent) => {
      systemPrefersDark.value = ev.matches
    }
    if (typeof mq.addEventListener === 'function') {
      mq.addEventListener('change', onSchemeChange)
    } else if (typeof mq.addListener === 'function') {
      mq.addListener(onSchemeChange)
    }
  }

  // Resolved effective light/dark theme consumed by DOM, CodeMirror, etc.
  const theme = computed<ThemeMode>(() => {
    if (themePreference.value === 'system') {
      return systemPrefersDark.value ? 'dark' : 'light'
    }
    return themePreference.value
  })

  // Effective OS/browser system locale and winning matched tag, updated reactively
  // when Go AppInfo.systemLocale arrives or when the runtime dispatches `languagechange`.
  const detectedSystemLocaleDetail = computed(() => {
    const tick = browserLocaleTick.value
    const preferBrowser = osLocaleAtTick.value >= 0 && tick > osLocaleAtTick.value
    return resolveSystemLocaleDetail({
      osSystemLocale: osSystemLocale.value,
      browserLanguages: readBrowserLocaleCandidates(),
      preferBrowser,
    })
  })

  const detectedSystemLocale = computed<Locale>(() => detectedSystemLocaleDetail.value.locale)
  const detectedSystemLocaleTag = computed<string>(() => detectedSystemLocaleDetail.value.matchedTag)

  // Active UI locale consumed by i18n `t(...)`, DOM `<html lang>`, and components.
  const locale = computed<Locale>(() => {
    if (localePreference.value === 'system') {
      return detectedSystemLocale.value
    }
    return localePreference.value
  })

  // Centralized row/node heights per fontScale consumed by DataGrid and ExplorerSidebar
  const densityMetrics = computed<DensityMetrics>(() => {
    switch (fontScale.value) {
      case 'compact':
        return { gridRowHeight: 28, treeConnHeight: 42, treeItemHeight: 26 }
      case 'comfortable':
        return { gridRowHeight: 34, treeConnHeight: 50, treeItemHeight: 32 }
      default:
        return { gridRowHeight: 31, treeConnHeight: 46, treeItemHeight: 29 }
    }
  })

  function applyTheme(mode: ThemeMode) {
    document.documentElement.setAttribute('data-theme', mode)
  }

  function applyLocale(resolved: Locale) {
    if (typeof document !== 'undefined') {
      document.documentElement.lang = resolved
    }
  }

  function getBrowserLocaleTick(): number {
    return browserLocaleTick.value
  }

  function setLocalePreference(pref: LocalePreference) {
    if (!VALID_LOCALE_PREFERENCES.includes(pref)) return
    localePreference.value = pref
    try {
      localStorage.setItem(LOCALE_STORAGE_KEY, pref)
      localeStorageFailed.value = false
    } catch {
      localeStorageFailed.value = true
    }
  }

  function setOsSystemLocale(raw?: string | null, observedTick?: number) {
    const effectiveTick =
      typeof observedTick === 'number' && Number.isFinite(observedTick)
        ? observedTick
        : browserLocaleTick.value
    const normalized = normalizeLocaleTag(raw)
    if (!normalized) {
      if (effectiveTick >= osLocaleAtTick.value) {
        osSystemLocale.value = ''
        osLocaleAtTick.value = -1
      }
      return
    }
    if (effectiveTick < osLocaleAtTick.value) {
      return
    }
    osSystemLocale.value = normalized
    osLocaleAtTick.value = effectiveTick
  }

  function applyFontScale(scale: FontScale) {
    document.documentElement.setAttribute('data-font-scale', scale)
  }

  function setThemePreference(pref: ThemePreference) {
    themePreference.value = pref
  }

  function toggleTheme() {
    themePreference.value = theme.value === 'dark' ? 'light' : 'dark'
  }

  function setFontScale(scale: FontScale) {
    fontScale.value = scale
  }

  function setDraftInsertPosition(pos: DraftInsertPosition) {
    draftInsertPosition.value = pos
  }

  function setGridEditSurface(surface: GridEditSurface) {
    gridEditSurface.value = surface
  }

  function setCellDrawerWidth(px: number) {
    const clamped = clampDrawerWidth(px)
    cellDrawerWidth.value = clamped
    localStorage.setItem('sqlm:cellDrawerWidth', String(clamped))
  }

  function toggleWhitespace() {
    showWhitespace.value = !showWhitespace.value
  }

  function setSidebarWidth(px: number) {
    const clamped = Math.max(220, Math.min(480, Math.round(px)))
    sidebarWidth.value = clamped
    localStorage.setItem('sqlm:sidebarWidth', String(clamped))
  }

  function setAutoCheckUpdates(enabled: boolean) {
    autoCheckUpdates.value = Boolean(enabled)
    localStorage.setItem('sqlm:autoCheckUpdates', String(autoCheckUpdates.value))
  }

  function setIgnoredUpdateVersion(version: string) {
    const normalized = version.trim()
    ignoredUpdateVersion.value = normalized
    if (normalized) {
      localStorage.setItem('sqlm:ignoredUpdateVersion', normalized)
    } else {
      localStorage.removeItem('sqlm:ignoredUpdateVersion')
    }
  }

  function clearIgnoredUpdateVersion() {
    setIgnoredUpdateVersion('')
  }

  watch(
    themePreference,
    (val) => {
      localStorage.setItem('sqlm:theme', val)
    },
    { immediate: true },
  )

  watch(
    theme,
    (resolved) => {
      applyTheme(resolved)
    },
    { immediate: true },
  )

  watch(
    locale,
    (resolved) => {
      applyLocale(resolved)
    },
    { immediate: true, flush: 'sync' },
  )

  watch(
    fontScale,
    (val) => {
      localStorage.setItem('sqlm:fontScale', val)
      applyFontScale(val)
    },
    { immediate: true },
  )

  watch(
    draftInsertPosition,
    (val) => {
      localStorage.setItem('sqlm:draftInsertPosition', val)
    },
    { immediate: true },
  )

  watch(
    gridEditSurface,
    (val) => {
      localStorage.setItem('sqlm:gridEditSurface', val)
    },
    { immediate: true },
  )

  watch(showWhitespace, (val) => {
    localStorage.setItem('sqlm:showWhitespace', String(val))
  })

  watch(autoCheckUpdates, (val) => {
    localStorage.setItem('sqlm:autoCheckUpdates', String(val))
  })

  watch(ignoredUpdateVersion, (val) => {
    const normalized = val.trim()
    if (normalized) {
      localStorage.setItem('sqlm:ignoredUpdateVersion', normalized)
    } else {
      localStorage.removeItem('sqlm:ignoredUpdateVersion')
    }
  })

  return {
    theme,
    themePreference,
    systemPrefersDark,
    locale,
    localePreference,
    localeStorageFailed,
    osSystemLocale,
    detectedSystemLocale,
    detectedSystemLocaleTag,
    fontScale,
    draftInsertPosition,
    gridEditSurface,
    cellDrawerWidth,
    densityMetrics,
    sidebarWidth,
    defaultPageSize,
    showWhitespace,
    autoCheckUpdates,
    ignoredUpdateVersion,
    setThemePreference,
    toggleTheme,
    getBrowserLocaleTick,
    setLocalePreference,
    setOsSystemLocale,
    setFontScale,
    setDraftInsertPosition,
    setGridEditSurface,
    setCellDrawerWidth,
    toggleWhitespace,
    setSidebarWidth,
    setAutoCheckUpdates,
    setIgnoredUpdateVersion,
    clearIgnoredUpdateVersion,
  }
})
