export type Locale = 'zh-CN' | 'en-US'
export type LocalePreference = 'system' | Locale
export type MessageParams = Record<string, string | number | boolean | null | undefined>
export type MessageDict = Record<string, string>
export type LocaleModule = {
  readonly 'zh-CN': MessageDict
  readonly 'en-US': MessageDict
}

export const SUPPORTED_LOCALES: readonly Locale[] = ['zh-CN', 'en-US'] as const
export const VALID_LOCALE_PREFERENCES: readonly LocalePreference[] = ['system', 'zh-CN', 'en-US'] as const
export const LOCALE_STORAGE_KEY = 'sqlm:locale'

/**
 * Defines a strictly key-matched bilingual message dictionary while preserving
 * exact literal message keys for compile-time `t(key, params?)` validation.
 */
export function defineLocaleMessages<const T extends Record<string, string>>(messages: {
  readonly 'zh-CN': T
  readonly 'en-US': Record<keyof T, string>
}) {
  return messages
}
