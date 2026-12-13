import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import ReleaseSourceSettings from '../ReleaseSourceSettings.vue'

const mocks = vi.hoisted(() => ({
  getUpdateRepository: vi.fn(),
  setUpdateRepository: vi.fn(),
  clearVersionCache: vi.fn(),
  fetchVersion: vi.fn()
}))

vi.mock('@/api/admin/system', () => ({
  DEFAULT_UPDATE_REPOSITORY: 'jobscn/sub2api',
  OFFICIAL_UPDATE_REPOSITORY: 'Wei-Shaw/sub2api',
  getUpdateRepository: mocks.getUpdateRepository,
  setUpdateRepository: mocks.setUpdateRepository
}))
vi.mock('@/stores', () => ({
  useAppStore: () => ({ clearVersionCache: mocks.clearVersionCache, fetchVersion: mocks.fetchVersion })
}))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ locale: { value: 'zh' } }) }))

let wrapper: ReturnType<typeof mount> | undefined

beforeEach(() => {
  vi.resetAllMocks()
  mocks.getUpdateRepository.mockResolvedValue({ repository: 'jobscn/sub2api' })
  mocks.setUpdateRepository.mockResolvedValue({ repository: 'Wei-Shaw/sub2api' })
})

afterEach(() => wrapper?.unmount())

describe('ReleaseSourceSettings', () => {
  it('only offers the two repositories and refreshes version history and status after saving', async () => {
    wrapper = mount(ReleaseSourceSettings)
    await flushPromises()

    expect(wrapper.findAll('option').map(option => option.attributes('value'))).toEqual([
      'jobscn/sub2api', 'Wei-Shaw/sub2api'
    ])
    expect(wrapper.get('a').attributes('href')).toBe('https://github.com/jobscn/sub2api/releases')

    await wrapper.get('select').setValue('Wei-Shaw/sub2api')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    expect(mocks.setUpdateRepository).toHaveBeenCalledWith('Wei-Shaw/sub2api')
    expect(wrapper.get('a').attributes('href')).toBe('https://github.com/Wei-Shaw/sub2api/releases')
    expect(wrapper.get('[role="status"]').text()).toContain('无需重启')
    expect(mocks.clearVersionCache).toHaveBeenCalledWith('Wei-Shaw/sub2api')
    expect(mocks.fetchVersion).toHaveBeenCalledWith(true)
  })

  it('keeps the active history link unchanged if saving fails', async () => {
    mocks.setUpdateRepository.mockRejectedValue(new Error('unavailable'))
    wrapper = mount(ReleaseSourceSettings)
    await flushPromises()
    await wrapper.get('select').setValue('Wei-Shaw/sub2api')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    expect(wrapper.get('a').attributes('href')).toBe('https://github.com/jobscn/sub2api/releases')
    expect(wrapper.get('[role="alert"]').exists()).toBe(true)
    expect(mocks.fetchVersion).not.toHaveBeenCalled()
  })
})
