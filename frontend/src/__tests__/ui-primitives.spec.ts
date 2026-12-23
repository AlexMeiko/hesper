import { afterEach, describe, expect, it } from 'vitest'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import { AlertBanner, Badge, ProdConfirmGuard, ProgressBar } from '@/components/ui'

enableAutoUnmount(afterEach)

describe('Shared UI primitives (src/components/ui)', () => {
  it('AlertBanner applies semantic tones, ARIA roles, slots, and passes data-testid through', () => {
    const danger = mount(AlertBanner, {
      props: { tone: 'danger', title: 'Write failed' },
      attrs: { 'data-testid': 'my-danger-alert' },
      slots: {
        default: 'Connection dropped mid-commit',
        action: '<button type="button" class="btn">Reconnect</button>',
      },
    })
    expect(danger.attributes('data-testid')).toBe('my-danger-alert')
    expect(danger.attributes('role')).toBe('alert')
    expect(danger.classes()).toEqual(expect.arrayContaining(['border-danger', 'bg-danger-soft', 'text-danger']))
    expect(danger.text()).toContain('Write failed')
    expect(danger.text()).toContain('Connection dropped mid-commit')
    expect(danger.text()).toContain('Reconnect')

    const info = mount(AlertBanner, {
      props: { tone: 'info', compact: true },
      slots: { default: 'Read-only notice' },
    })
    expect(info.attributes('role')).toBe('status')
    expect(info.classes()).toEqual(expect.arrayContaining(['border-accent', 'bg-accent-soft', 'text-accent-text', 'px-3', 'py-2']))
  })

  it('Badge renders tones, sizes, shapes, bordered, and mono variants', () => {
    const pill = mount(Badge, {
      props: { tone: 'warning', size: 'sm', bordered: true, mono: true },
      attrs: { 'data-testid': 'status-badge' },
      slots: { default: 'NON-ATOMIC' },
    })
    expect(pill.attributes('data-testid')).toBe('status-badge')
    expect(pill.classes()).toEqual(
      expect.arrayContaining(['rounded-full', 'bg-warning-soft', 'text-warning', 'border', 'font-mono-tabular']),
    )

    const tag = mount(Badge, {
      props: { tone: 'accent', size: 'xs', shape: 'rounded' },
      slots: { default: 'PK' },
    })
    expect(tag.classes()).toEqual(expect.arrayContaining(['rounded', 'px-1.5', 'text-[10px]', 'bg-accent-soft', 'text-accent-text']))
  })

  it('ProgressBar clamps determinate values and supports indeterminate mode with accessible attributes', () => {
    const det = mount(ProgressBar, {
      props: { percent: 135, size: 'md', label: 'Downloading' },
    })
    expect(det.attributes('role')).toBe('progressbar')
    expect(det.attributes('aria-valuenow')).toBe('100')
    expect(det.attributes('aria-valuemin')).toBe('0')
    expect(det.attributes('aria-valuemax')).toBe('100')
    expect(det.attributes('aria-label')).toBe('Downloading')
    expect(det.classes()).toContain('h-2')
    expect(det.element.firstElementChild?.getAttribute('style')).toContain('width: 100%')

    const neg = mount(ProgressBar, { props: { percent: -12 } })
    expect(neg.attributes('aria-valuenow')).toBe('0')

    const ind = mount(ProgressBar, { props: { indeterminate: true } })
    expect(ind.attributes('role')).toBe('progressbar')
    expect(ind.attributes('aria-valuenow')).toBeUndefined()
    expect(ind.find('.animate-pulse').exists()).toBe(true)
  })

  it('ProdConfirmGuard enforces verbatim match before emitting submit on Enter in both box and modal variants', async () => {
    const box = mount(ProdConfirmGuard, {
      props: {
        modelValue: '',
        target: 'prod_db',
        title: 'Production confirm',
        promptPrefix: 'Type ',
        promptSuffix: ' to proceed',
        targetTestId: 'box-target',
        inputTestId: 'box-input',
      },
      attrs: { 'data-testid': 'box-guard' },
    })
    expect(box.attributes('data-testid')).toBe('box-guard')
    expect(box.get('[data-testid="box-target"]').text()).toBe('prod_db')

    const input = box.get('[data-testid="box-input"]')
    await input.setValue('wrong')
    expect(box.emitted('update:modelValue')?.[0]).toEqual(['wrong'])
    await input.trigger('keydown', { key: 'Enter' })
    expect(box.emitted('submit')).toBeUndefined()

    await box.setProps({ modelValue: 'prod_db' })
    await input.trigger('keydown', { key: 'Enter' })
    expect(box.emitted('submit')).toHaveLength(1)

    // Modal variant respects disabled guard
    const modal = mount(ProdConfirmGuard, {
      props: {
        variant: 'modal',
        modelValue: 'prod/app/users',
        target: 'prod/app/users',
        title: 'Production DDL',
        description: 'High risk operation',
        disabled: true,
        targetTestId: 'modal-target',
        inputTestId: 'modal-input',
      },
    })
    expect(modal.get('[data-testid="modal-target"]').text()).toBe('prod/app/users')
    await modal.get('[data-testid="modal-input"]').trigger('keydown', { key: 'Enter' })
    expect(modal.emitted('submit')).toBeUndefined()

    // IME composition must neither publish intermediate candidates nor submit on Enter
    const ime = mount(ProdConfirmGuard, {
      props: {
        variant: 'modal',
        modelValue: '',
        target: '订单',
        targetTestId: 'ime-target',
        inputTestId: 'ime-input',
      },
    })
    const imeInput = ime.get('[data-testid="ime-input"]')
    await imeInput.trigger('compositionstart')
    ;(imeInput.element as HTMLInputElement).value = '订单'
    await imeInput.trigger('input')
    expect(ime.emitted('update:modelValue')).toBeUndefined()

    const composingEnter = new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, cancelable: true })
    imeInput.element.dispatchEvent(composingEnter)
    expect(composingEnter.defaultPrevented).toBe(false)
    expect(ime.emitted('submit')).toBeUndefined()

    await imeInput.trigger('compositionend')
    expect(ime.emitted('update:modelValue')?.at(-1)).toEqual(['订单'])
    await ime.setProps({ modelValue: '订单' })

    const finalEnter = new KeyboardEvent('keydown', { key: 'Enter', isComposing: false, cancelable: true })
    imeInput.element.dispatchEvent(finalEnter)
    expect(finalEnter.defaultPrevented).toBe(true)
    expect(ime.emitted('submit')).toHaveLength(1)
  })
})
