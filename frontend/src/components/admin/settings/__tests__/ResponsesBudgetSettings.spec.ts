import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createI18n } from 'vue-i18n'
import zhSettings from '@/i18n/locales/zh/admin/settings'
import enSettings from '@/i18n/locales/en/admin/settings'
import ResponsesBudgetSettings from '../ResponsesBudgetSettings.vue'

const mocks = vi.hoisted(() => ({ getResponsesBudget: vi.fn(), updateResponsesBudget: vi.fn() }))
vi.mock('@/api/admin/settings', () => mocks)

const initial = {
  budget_mib: 0, buffer_mib: 0, default_mib: 128, effective_mib: 128, used_mib: 46,
  small_used_mib: 0.25, small_reserve_mib: 8, default_buffer_bytes: 1073741824,
  buffer_limit_bytes: 1073741824, buffer_used_bytes: 16777216, wait_seconds: 30,
  pending: 2, capacity_mib: 1931, available_mib: 680, window_minutes: 10,
  requests: 180, queued: 3, rejected: 1, queue_full: 1, timed_out: 0, retiring_reserve_mib: 0, p95_weight_mib: 34, max_wait_ms: 1823,
  low_mib: 389, recommended_mib: 88, recommendation: 'available'
}
const field = '#responses-weight'
const raw = '#responses-buffer'
const save = '[data-testid="budget-save"]'
const refresh = '[data-testid="budget-refresh"]'
const fill = '[data-testid="budget-use"]'
function render(locale = 'zh') {
  const common = { loading: 'Loading', saving: 'Saving' }
  const i18n = createI18n({ legacy: false, locale, messages: {
    zh: { common, admin: zhSettings },
    en: { common, admin: enSettings }
  } })
  return mount(ResponsesBudgetSettings, { global: { plugins: [i18n] } })
}
beforeEach(() => {
  vi.resetAllMocks()
  mocks.getResponsesBudget.mockResolvedValue({ ...initial })
  mocks.updateResponsesBudget.mockImplementation(async (v) => ({ ...initial, ...v, effective_mib: v.budget_mib || 128 }))
})
describe('Responses budget controls', () => {
  it('explains the recommendation and saves only on explicit apply', async () => {
    const w = render()
    await flushPromises()
    expect(w.text()).toContain('46 / 128 MiB')
    expect(w.text()).toContain('180 / 3')
    expect(w.get('[data-testid=budget-rejections]').text()).toContain('队满 1')
    expect(w.text()).toContain('1.82')
    expect(w.text()).toContain('88 MiB')
    expect(w.get(save).attributes('disabled')).toBeDefined()
    await w.get(fill).trigger('click')
    expect((w.get(field).element as HTMLInputElement).value).toBe('88')
    expect(mocks.updateResponsesBudget).not.toHaveBeenCalled()
    await w.get(save).trigger('click')
    await flushPromises()
    expect(mocks.updateResponsesBudget).toHaveBeenCalledWith({ budget_mib: 88, buffer_mib: 0 })
    expect(w.get('[role="status"]').text()).toContain('已保存')
    expect(w.text()).toContain('46 / 88 MiB')
  })

  it('restores inherited values and avoids sending the placeholder', async () => {
    mocks.getResponsesBudget.mockResolvedValueOnce({ ...initial, budget_mib: 80, buffer_mib: 512 })
    const w = render('en')
    await flushPromises()
    expect(w.text()).toContain('Request body memory budget')
    await w.get(field).setValue('')
    await w.get(raw).setValue('')
    await w.get(save).trigger('click')
    await flushPromises()
    expect(mocks.updateResponsesBudget).toHaveBeenCalledWith({ budget_mib: 0, buffer_mib: 0 })
  })

  it.each([[field, '7'], [field, '8.2'], [field, '4097'], [raw, '0'], [raw, '15'], [raw, '32769']])('validates %s = %s', async (selector, bad) => {
    const w = render()
    await flushPromises()
    await w.get(selector).setValue(bad)
    expect(w.get('[role="alert"]').exists()).toBe(true)
    expect(w.get(save).attributes('disabled')).toBeDefined()
    expect(mocks.updateResponsesBudget).not.toHaveBeenCalled()
  })

  it('retains drafts across refresh and keeps the last confirmed settings on save failure', async () => {
    const w = render()
    await flushPromises()
    await w.get(field).setValue(104)
    mocks.getResponsesBudget.mockResolvedValueOnce({ ...initial, available_mib: 712, buffer_mib: 768 })
    await w.get(refresh).trigger('click')
    await flushPromises()
    expect(w.text()).toContain('712 MiB')
    expect((w.get(field).element as HTMLInputElement).value).toBe('104')
    expect((w.get(raw).element as HTMLInputElement).value).toBe('768')
    mocks.updateResponsesBudget.mockRejectedValueOnce(new Error('unavailable'))
    await w.get(save).trigger('click')
    await flushPromises()
    expect(w.get('[role="alert"]').text()).toContain('未能保存')
    expect(w.text()).toContain('46 / 128 MiB')
    expect(w.get(save).attributes('disabled')).toBeUndefined()
  })

  it('retries loading and withholds suggestions when memory is unknown', async () => {
    mocks.getResponsesBudget.mockRejectedValueOnce(new Error('offline'))
    const w = render()
    await flushPromises()
    expect(w.find(save).exists()).toBe(false)
    mocks.getResponsesBudget.mockResolvedValueOnce({ ...initial, recommended_mib: 0, recommendation: 'unknown', available_mib: null })
    await w.get(refresh).trigger('click')
    await flushPromises()
    expect(w.find(fill).exists()).toBe(false)
    expect(w.text()).toContain('缺少可用内存数据')
  })
})
