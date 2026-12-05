import { beforeEach } from 'vitest'
import { LOCALE_STORAGE_KEY } from '@/i18n/types'

// Keep existing Chinese-text Vitest specs deterministic across Windows and Ubuntu CI
// (where happy-dom's default navigator.language is 'en-US').
// i18n.spec.ts explicitly clears localStorage and overrides navigator.language(s)
// to test first-launch OS/browser locale auto-detection across locales.
beforeEach(() => {
  if (typeof window !== 'undefined' && typeof window.navigator !== 'undefined') {
    Object.defineProperty(window.navigator, 'language', {
      value: 'zh-CN',
      configurable: true,
    })
    Object.defineProperty(window.navigator, 'languages', {
      value: ['zh-CN'],
      configurable: true,
    })
  }
  if (typeof localStorage !== 'undefined') {
    localStorage.setItem(LOCALE_STORAGE_KEY, 'zh-CN')
  }
})
