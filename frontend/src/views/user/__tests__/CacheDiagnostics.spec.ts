import { mount, flushPromises } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import CacheDiagnostics from '../CacheDiagnostics.vue'
import { apiClient } from '@/api/client'

vi.mock('@/api/client', () => ({ apiClient: { get: vi.fn(), post: vi.fn() } }))
describe('user cache diagnostics', () => {
  it('loads only on demand, requires consent and gates the two body controls', async () => {
    const turn = { At: '2026-12-14T08:00:00Z', Stage: 'ws_first', Input: 281498, Cached: 277000 }
    const data = { Capturing: false, Pair: '', Events: [{
      ID: 'x', Key: 1, Code: 'PROMPT_CACHE_MISS', Before: turn, After: { ...turn, Cached: 0 },
      Diff: { Kind: 'changed', Path: 'input[1].content (text:2)' }
    }] }
    vi.mocked(apiClient.get).mockResolvedValue({ data })
    vi.mocked(apiClient.post).mockResolvedValue({ data: { ...data, Capturing: true, Pair: 'x', CaptureUntil: new Date(Date.now() + 600000).toISOString() } })
    const wrapper = mount(CacheDiagnostics)
    expect(apiClient.get).not.toHaveBeenCalled()
    const d = wrapper.get('details')
    Object.defineProperty(d.element, 'open', { value: true })
    await d.trigger('toggle')
    await flushPromises()
    expect(apiClient.get).toHaveBeenCalledWith('/usage/cache-diagnostics')
    expect(wrapper.text()).toContain('PROMPT_CACHE_MISS')
    expect(wrapper.text()).toContain('input[1].content (text:2)')
    expect(wrapper.text()).not.toContain('下载前次')
    const confirm = vi.spyOn(window, 'confirm').mockReturnValueOnce(false).mockReturnValue(true)
    await wrapper.findAll('button')[1].trigger('click')
    expect(apiClient.post).not.toHaveBeenCalled()
    await wrapper.findAll('button')[1].trigger('click')
    await flushPromises()
    expect(apiClient.post).toHaveBeenCalledWith('/usage/cache-diagnostics', { enabled: true })
    expect(wrapper.text()).toContain('下载前次')
    expect(wrapper.text()).toContain('下载本次')
    vi.mocked(apiClient.get).mockResolvedValue({ data: { slice: () => ({ text: async () => '<script>sample</script>' }) } })
    await wrapper.findAll('article button')[0].trigger('click')
    await flushPromises()
    expect(wrapper.find('pre').text()).toContain('<script>sample</script>')
    expect(wrapper.find('script').exists()).toBe(false)
    expect(apiClient.get).toHaveBeenCalledWith('/usage/cache-diagnostics/x/before', { responseType: 'blob', params: { preview: 0 } })
    wrapper.unmount()
    confirm.mockRestore()
  })
})
