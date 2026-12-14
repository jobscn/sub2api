<template>
  <details class="card p-4 text-sm" @toggle="onToggle">
    <summary class="cursor-pointer font-semibold">缓存失效诊断 · OpenAI Responses</summary>
    <div class="mt-3 space-y-3">
      <p>仅比较同一密钥、明确会话标识下的相邻成功请求。缓存读量骤降记为诊断错误，不重试、不改计费。仅显示最近一小时。</p>
      <div class="flex flex-wrap items-center gap-3">
        <button type="button" class="btn btn-secondary" :disabled="busy" @click="load()">刷新诊断</button>
        <button v-if="state" type="button" class="btn btn-secondary" :disabled="busy" @click="toggle">
          {{ state.Capturing ? '关闭并清除原文' : '临时保留前后原文（10 分钟）' }}
        </button>
        <span v-if="state?.Capturing">原文到期：{{ time(state.CaptureUntil) }}，到期后请刷新</span>
      </div>
      <p class="text-gray-500">默认不保存原文。开启后仅保留本账号下一组可捕获的异常，单条 ≤64 MiB，累计写入 ≤512 MiB。仅记录网关看到的请求体，并非上游最终输入。下载文件可能含私密内容。</p>
      <p v-if="issue" role="alert">{{ issue }}</p>
      <p v-if="state?.Notice">未保留部分原文：{{ notices[state.Notice] || '暂不可用' }}</p>
      <p v-if="state && !state.Events.length">暂无符合条件的缓存失效记录。</p>
      <article v-for="event in state?.Events" :key="event.ID" class="space-y-2 border-t pt-3">
        <h4 class="font-medium text-amber-600">缓存失效 · {{ event.Code }} · 密钥 #{{ event.Key }}</h4>
        <div class="grid gap-2 md:grid-cols-2">
          <div v-for="side in sides" :key="side" class="min-w-0 rounded-lg bg-gray-50 p-3 dark:bg-gray-800">
            {{ side === 'Before' ? '前次' : '本次' }} · {{ time(event[side].At) }} · {{ stages[event[side].Stage] }}
            <p>命中 {{ event[side].Cached.toLocaleString() }} / 总输入 {{ event[side].Input.toLocaleString() }} tokens</p>
            <button v-if="state?.Pair === event.ID" class="mr-3 text-primary-600 underline" type="button" :disabled="busy" @click="preview(event, side)">{{ previews[side] ? '收起原文' : '查看原文' }}</button>
            <button v-if="state?.Pair === event.ID" class="text-primary-600 underline" type="button" :disabled="busy" @click="download(event.ID, side)">下载{{ side === 'Before' ? '前次' : '本次' }}原始 JSON</button>
            <div v-if="state?.Pair === event.ID && previews[side]" class="mt-2">
              <p>局部预览 · 从第 {{ previews[side]?.offset }} 字节起，最多 16 KiB（边界可能截断字符）。完整内容请下载。</p>
              <pre class="max-h-64 overflow-auto whitespace-pre-wrap break-all text-xs">{{ previews[side]?.text }}</pre>
            </div>
          </div>
        </div>
        <p v-if="event.Before.Stage !== event.After.Stage" class="text-amber-600">前后采集阶段不同，观察到的差异不代表客户端修改或上游失效原因。</p>
        <p>{{ reasons[event.Diff.Kind] }} <code class="break-all">{{ event.Diff.Path }}</code></p>
        <p v-if="event.Diff.BeforeLine">原始 JSON（从 1 起）：前次第 {{ event.Diff.BeforeLine }} 行，字节 {{ event.Diff.BeforeByte }}
          <span v-if="event.Diff.AfterLine"> → 本次第 {{ event.Diff.AfterLine }} 行，字节 {{ event.Diff.AfterByte }}</span>
        </p>
        <p class="text-gray-500">
          {{ event.ModelChanged ? '模型变化。' : '' }}{{ event.AccountChanged ? '上游账号变化。' : '' }}{{ event.RouteChanged ? '上游路径变化。' : '' }}
          {{ Math.round((Date.parse(event.After.At) - Date.parse(event.Before.At)) / 1000) }} 秒间隔。上游是否过期、驱逐或重新路由无法判定。
        </p>
      </article>
    </div>
  </details>
</template>
<script setup lang="ts">
import { onUnmounted, ref } from 'vue'
import { apiClient } from '@/api/client'

type Turn = { At: string; Stage: string; Input: number; Cached: number }
type Diagnostic = {
  ID: string; Code: string; Key: number; Before: Turn; After: Turn
  ModelChanged: boolean; AccountChanged: boolean; RouteChanged: boolean
  Diff: { Kind: string; Path: string; BeforeLine: number; BeforeByte: number; AfterLine: number; AfterByte: number }
}
type State = { Events: Diagnostic[]; Pair: string; Capturing: boolean; CaptureUntil: string; Notice: string }
const url = '/usage/cache-diagnostics'
const sides = ['Before', 'After'] as const
const reasons: Record<string, string> = {
  changed: '已有输入首次观察到差异（text 为字段内行号）：',
  removed: '已有输入缺失：',
  field_changed: '请求设置变化：',
  unavailable: '增量请求或缺少完整上下文，无法判定差异。',
  limited: '达到比较上限，无法判断其余历史。',
  same_observed_prefix: '已检查的历史前缀未发现变化。'
}
const stages: Record<string, string> = { ws_first: 'WS 首帧', ws_before_request: 'WS 请求钩子', http_inbound: 'HTTP 入站' }
const notices: Record<string, string> = { busy: '并发暂存已占用，本轮仅记录诊断', io: '暂存失败', sensitive: '可能包含敏感字段或无法安全解析', quota: '超出容量限制' }
const state = ref<State>()
const busy = ref(false)
const issue = ref('')
type Side = typeof sides[number]
const previews = ref<Partial<Record<Side, { text: string; offset: number }>>>({})
let version = 0
let clearTimer: ReturnType<typeof setTimeout>
function resetPreviews() {
  version++
  previews.value = {}
  clearTimeout(clearTimer)
}
onUnmounted(resetPreviews)
async function preview(event: Diagnostic, side: Side) {
  if (previews.value[side]) { delete previews.value[side]; return }
  const offset = Math.max(0, (side === 'Before' ? event.Diff.BeforeByte : event.Diff.AfterByte) - 1025 || 0)
  const generation = version
  busy.value = true
  issue.value = ''
  try {
    const { data } = await apiClient.get<Blob>(url + '/' + encodeURIComponent(event.ID) + '/' + side.toLowerCase(), { responseType: 'blob', params: { preview: offset } })
    const text = await data.slice(0, 16384).text()
    if (generation !== version || !state.value) return
    previews.value[side] = { offset: offset + 1, text }
    clearTimeout(clearTimer)
    clearTimer = setTimeout(resetPreviews, Math.min(60000, Math.max(0, Date.parse(state.value.CaptureUntil) - Date.now())))
  } catch { issue.value = '原文暂不可用，请刷新诊断。' }
  finally { busy.value = false }
}
const time = (at: string) => new Date(at).toLocaleTimeString()
function onToggle(e: Event) {
  if ((e.target as HTMLDetailsElement).open) void load()
  else resetPreviews()
}
async function load(enabled?: boolean) {
  resetPreviews()
  busy.value = true
  issue.value = ''
  try {
    state.value = (enabled === undefined ? await apiClient.get<State>(url) : await apiClient.post<State>(url, { enabled })).data
  } catch {
    issue.value = '缓存诊断暂不可用，请稍后刷新。'
  } finally { busy.value = false }
}
function toggle() {
  if (!state.value?.Capturing && !window.confirm('接下来 10 分钟将临时加密保存本账号各密钥的请求体，包括文字、图片和工具内容，可能含隐私。仅在你有权记录且无敏感信息时开启。确认开启？')) return
  void load(!state.value?.Capturing)
}
async function download(id: string, side: typeof sides[number]) {
  busy.value = true
  issue.value = ''
  try {
    const { data } = await apiClient.get<Blob>(url + '/' + encodeURIComponent(id) + '/' + side.toLowerCase(), { responseType: 'blob', timeout: 120000 })
    const link = document.createElement('a')
    link.href = URL.createObjectURL(data)
    link.download = 'observed-' + id + '-' + side + '.json'
    link.click()
    setTimeout(() => URL.revokeObjectURL(link.href), 30000)
  } catch { issue.value = '下载失败，原文可能已过期或已被删除。' }
  finally { busy.value = false }
}
</script>
