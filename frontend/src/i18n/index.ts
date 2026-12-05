import { computed, type ComputedRef } from 'vue'
import { useSettingsStore } from '@/stores/settings'
import { resolveSystemLocale } from './detect'
import { coreMessages } from './locales/core'
import { toolsMessages } from './locales/tools'
import { workbenchMessages } from './locales/workbench'
import {
  LOCALE_STORAGE_KEY,
  SUPPORTED_LOCALES,
  VALID_LOCALE_PREFERENCES,
  defineLocaleMessages,
  type Locale,
  type LocaleModule,
  type LocalePreference,
  type MessageDict,
  type MessageParams,
} from './types'

export {
  LOCALE_STORAGE_KEY,
  SUPPORTED_LOCALES,
  VALID_LOCALE_PREFERENCES,
  defineLocaleMessages,
  type Locale,
  type LocaleModule,
  type LocalePreference,
  type MessageDict,
  type MessageParams,
}
export {
  matchSupportedLocale,
  normalizeLocaleTag,
  readBrowserLocaleCandidates,
  resolveSystemLocale,
  resolveSystemLocaleDetail,
  type ResolveSystemLocaleResult,
} from './detect'

export const localeModules = {
  core: coreMessages,
  workbench: workbenchMessages,
  tools: toolsMessages,
} as const

export const allMessages = {
  'zh-CN': {
    ...coreMessages['zh-CN'],
    ...workbenchMessages['zh-CN'],
    ...toolsMessages['zh-CN'],
  },
  'en-US': {
    ...coreMessages['en-US'],
    ...workbenchMessages['en-US'],
    ...toolsMessages['en-US'],
  },
} as const

export type MessageKey = keyof (typeof allMessages)['zh-CN'] & keyof (typeof allMessages)['en-US']

const PLACEHOLDER_RE = /\{([a-zA-Z0-9_]+)\}/g

/**
 * Extracts sorted unique `{param}` placeholder names from a translation template.
 */
export function extractPlaceholders(template: string): string[] {
  const names = new Set<string>()
  for (const match of template.matchAll(PLACEHOLDER_RE)) {
    if (match[1]) names.add(match[1])
  }
  return Array.from(names).sort()
}

/**
 * Interpolates `{param}` placeholders in a translation template string.
 */
export function formatMessage(template: string, params?: MessageParams): string {
  if (!params) return template
  return template.replace(PLACEHOLDER_RE, (token, name: string) => {
    const value = params[name]
    if (value === undefined || value === null) return token
    return String(value)
  })
}

function resolveFallbackActiveLocale(): Locale {
  if (typeof localStorage !== 'undefined') {
    try {
      const stored = localStorage.getItem(LOCALE_STORAGE_KEY)
      if (stored === 'zh-CN' || stored === 'en-US') {
        return stored
      }
    } catch {
      // Storage access may throw in restricted/private environments; fall through to system detection.
    }
  }
  return resolveSystemLocale()
}

/**
 * Returns the active UI locale reactively when Pinia is active, or falls back
 * gracefully to `localStorage` / system locale outside a Pinia context.
 * Uses `useSettingsStore()` directly (which calls `inject(piniaSymbol, null)`)
 * instead of `getActivePinia()` so component renders in tests never emit Vue
 * missing-injection warnings on stderr.
 */
export function getActiveLocale(): Locale {
  try {
    return useSettingsStore().locale
  } catch {
    return resolveFallbackActiveLocale()
  }
}

/**
 * Translates a message key for an explicit locale without reading store state.
 */
export function translate(locale: Locale, key: MessageKey, params?: MessageParams): string {
  const dict: MessageDict = allMessages[locale]
  const fallbackDict: MessageDict = allMessages['zh-CN']
  const template = dict[key] ?? fallbackDict[key] ?? String(key)
  return formatMessage(template, params)
}

/**
 * Translates a typed message key using the active reactive locale.
 * Safe to call inside Vue templates, `computed(...)`, Pinia stores, and helpers.
 */
export function t(key: MessageKey, params?: MessageParams): string {
  return translate(getActiveLocale(), key, params)
}

/**
 * Returns all registered message keys across `core`, `workbench`, and `tools`.
 */
export function getAllLocaleKeys(): MessageKey[] {
  return Object.keys(allMessages['zh-CN']) as MessageKey[]
}

export interface UseI18nReturn {
  t: (key: MessageKey, params?: MessageParams) => string
  locale: ComputedRef<Locale>
  localePreference: ComputedRef<LocalePreference>
  detectedSystemLocale: ComputedRef<Locale>
  setLocalePreference: (pref: LocalePreference) => void
}

/**
 * Vue composable exposing reactive translation helper `t` and locale state/actions.
 */
export function useI18n(): UseI18nReturn {
  const settings = useSettingsStore()
  return {
    t: (key: MessageKey, params?: MessageParams) => translate(settings.locale, key, params),
    locale: computed(() => settings.locale),
    localePreference: computed(() => settings.localePreference),
    detectedSystemLocale: computed(() => settings.detectedSystemLocale),
    setLocalePreference: (pref: LocalePreference) => settings.setLocalePreference(pref),
  }
}
