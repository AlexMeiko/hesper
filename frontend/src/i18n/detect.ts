import type { Locale } from './types'

const IGNORED_LOCALE_TAGS = new Set(['c', 'posix', 'und'])

/**
 * Normalizes OS/POSIX/BCP-47 locale tags into canonical hyphenated form
 * (e.g. `zh_CN.UTF-8` -> `zh-CN`, `en_GB@euro` -> `en-GB`).
 * Returns empty string for empty, `C`, `POSIX`, or `C.UTF-8` values.
 */
export function normalizeLocaleTag(raw?: string | null): string {
  if (!raw) return ''
  const trimmed = raw.trim()
  if (!trimmed) return ''

  // Strip POSIX encoding (.UTF-8) and modifier (@euro / @latin) suffixes.
  const withoutEncoding = trimmed.split('.')[0]?.split('@')[0]?.trim() ?? ''
  if (!withoutEncoding) return ''

  const hyphenated = withoutEncoding.replace(/_/g, '-').replace(/-+/g, '-').replace(/^-|-$/g, '')
  if (!hyphenated) return ''

  const parts = hyphenated.split('-').filter(Boolean)
  if (parts.length === 0) return ''

  const primary = parts[0].toLowerCase()
  if (IGNORED_LOCALE_TAGS.has(primary)) {
    return ''
  }

  return parts
    .map((part, idx) => {
      if (idx === 0) return part.toLowerCase()
      if (part.length === 4) return part[0].toUpperCase() + part.slice(1).toLowerCase()
      if (part.length === 2 || part.length === 3) return part.toUpperCase()
      return part
    })
    .join('-')
}

/**
 * Maps a raw locale tag to a supported Hesper UI locale.
 * Returns `null` when the input is empty or non-linguistic (e.g. `C`, `POSIX`, `C.UTF-8`),
 * allowing callers to fall through to subsequent locale candidates.
 */
export function matchSupportedLocale(raw?: string | null): Locale | null {
  const normalized = normalizeLocaleTag(raw)
  if (!normalized) return null

  const primary = normalized.split('-')[0]?.toLowerCase() ?? ''
  if (!primary) return null
  if (primary === 'zh') return 'zh-CN'
  return 'en-US'
}

/**
 * Collects browser/WebView locale candidates in priority order (`navigator.languages`,
 * followed by `navigator.language`), deduplicated while preserving order.
 */
export function readBrowserLocaleCandidates(
  nav?: Pick<Navigator, 'languages' | 'language'> | null,
): string[] {
  const target = nav ?? (typeof navigator !== 'undefined' ? navigator : null)
  if (!target) return []

  const seen = new Set<string>()
  const out: string[] = []
  const push = (val?: string | null) => {
    const trimmed = (val ?? '').trim()
    if (!trimmed || seen.has(trimmed)) return
    seen.add(trimmed)
    out.push(trimmed)
  }

  if (Array.isArray(target.languages)) {
    for (const lang of target.languages) {
      push(lang)
    }
  }
  push(target.language)
  return out
}

export interface ResolveSystemLocaleOptions {
  osSystemLocale?: string | null
  browserLanguages?: readonly (string | null | undefined)[]
  preferBrowser?: boolean
  fallback?: Locale
}

export interface ResolveSystemLocaleResult {
  locale: Locale
  matchedTag: string
}

/**
 * Resolves the effective system UI locale and the winning normalized BCP-47 tag
 * from OS-reported locale and browser/WebView language preferences.
 * Ignores `C` / `POSIX` / `C.UTF-8` / empty tags safely.
 */
export function resolveSystemLocaleDetail(options: ResolveSystemLocaleOptions = {}): ResolveSystemLocaleResult {
  const fallback: Locale = options.fallback ?? 'en-US'
  const browserCandidates = options.browserLanguages ?? readBrowserLocaleCandidates()
  const candidates: (string | null | undefined)[] = options.preferBrowser
    ? [...browserCandidates, options.osSystemLocale]
    : [options.osSystemLocale, ...browserCandidates]

  for (const candidate of candidates) {
    const normalized = normalizeLocaleTag(candidate)
    if (!normalized) continue
    const matched = matchSupportedLocale(normalized)
    if (matched) {
      return { locale: matched, matchedTag: normalized }
    }
  }
  return { locale: fallback, matchedTag: fallback }
}

/**
 * Resolves the effective system UI locale from OS-reported locale and browser/WebView
 * language preferences. Ignores `C` / `POSIX` / `C.UTF-8` / empty tags safely.
 */
export function resolveSystemLocale(options: ResolveSystemLocaleOptions = {}): Locale {
  return resolveSystemLocaleDetail(options).locale
}
