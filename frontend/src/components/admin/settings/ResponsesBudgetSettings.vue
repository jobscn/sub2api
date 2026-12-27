<template>
  <section class="card overflow-hidden" aria-labelledby="responses-budget-title">
    <div class="flex flex-wrap items-center justify-between gap-3 border-b border-gray-100 px-4 py-4 sm:px-6 dark:border-dark-700">
      <div class="min-w-0 flex-1">
        <h2 id="responses-budget-title" class="text-lg font-semibold text-gray-900 dark:text-white">
          {{ t('admin.settings.responsesBudget.title') }}
        </h2>
        <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.settings.responsesBudget.description') }}</p>
      </div>
      <button type="button" class="btn btn-secondary" data-testid="budget-refresh" :disabled="busy" @click="refresh">
        {{ loading ? t('common.loading') : t('admin.settings.responsesBudget.refresh') }}
      </button>
    </div>
    <div class="space-y-5 p-4 sm:p-6">
      <p v-if="error" role="alert" class="text-sm text-red-600 dark:text-red-400">{{ error }}</p>
      <template v-if="state">
        <div class="grid grid-cols-2 gap-4 xl:grid-cols-4">
          <div v-for="item in metrics" :key="item.name" class="min-w-0">
            <div class="text-xs text-gray-500 dark:text-gray-400">{{ item.name }}</div>
            <div class="mt-1 break-words text-base font-semibold tabular-nums text-gray-900 dark:text-white">{{ item.value }}</div>
            <div class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ item.hint }}</div>
          </div>
        </div>
        <p v-if="state.rejected > 0" class="text-sm text-amber-700 dark:text-amber-300" data-testid="budget-rejections">
          {{ t('admin.settings.responsesBudget.rejections', { minutes: state.window_minutes, full: state.queue_full, timeout: state.timed_out, buffer: state.rejected - state.queue_full - state.timed_out }) }}
        </p>
        <p v-if="state.retiring_reserve_mib > 0" class="text-sm text-amber-700 dark:text-amber-300" role="status">
          {{ t('admin.settings.responsesBudget.retiring', { value: state.retiring_reserve_mib }) }}
        </p>
        <div class="flex flex-wrap items-center justify-between gap-3 rounded-lg bg-primary-50 p-4 dark:bg-primary-900/20">
          <div class="min-w-0 flex-1 basis-64">
            <div class="font-semibold text-primary-800 dark:text-primary-200" data-testid="budget-recommendation">
              {{ state.recommended_mib > 0 ? t('admin.settings.responsesBudget.suggested', { value: state.recommended_mib }) : t('admin.settings.responsesBudget.unavailable') }}
            </div>
            <p class="mt-1 text-sm text-gray-700 dark:text-gray-300">{{ t('admin.settings.responsesBudget.reason.' + state.recommendation) }}</p>
          </div>
          <button v-if="state.recommended_mib > 0" type="button" class="btn btn-secondary" data-testid="budget-use" :disabled="busy" @click="useSuggested">
            {{ t('admin.settings.responsesBudget.use') }}
          </button>
        </div>
        <div>
          <label for="responses-weight" class="block text-sm font-medium text-gray-900 dark:text-white">
            {{ t('admin.settings.responsesBudget.weight') }}
          </label>
          <div class="mt-2 flex flex-wrap items-center gap-3">
            <input id="responses-weight" v-model="budget" type="number" min="8" max="4096" step="1" class="input max-w-xs" @keydown.enter.prevent="save" :disabled="busy" :placeholder="placeholder(state.default_mib)" aria-describedby="responses-weight-help" />
            <button type="button" class="btn btn-secondary" :disabled="busy || budget === ''" @click="budget = ''">{{ t('admin.settings.responsesBudget.inherit') }}</button>
          </div>
          <p id="responses-weight-help" class="mt-2 text-xs text-gray-500 dark:text-gray-400">
            {{ t('admin.settings.responsesBudget.weightHint', { seconds: state.wait_seconds }) }}
          </p>
          <p v-if="state.recommended_mib && Number(budget) > state.recommended_mib" class="mt-1 text-xs text-amber-700 dark:text-amber-300">{{ t('admin.settings.responsesBudget.above') }}</p>
        </div>
        <details class="space-y-3 text-sm text-gray-600 dark:text-gray-300" :open="bufferInvalid || undefined">
          <summary class="cursor-pointer font-medium text-gray-800 dark:text-gray-200">{{ t('admin.settings.responsesBudget.advanced') }} · {{ mib(bytesToMiB(state.buffer_limit_bytes)) }}</summary>
          <p>{{ t('admin.settings.responsesBudget.rule') }}</p>
          <label for="responses-buffer" class="block font-medium">{{ t('admin.settings.responsesBudget.buffer') }}</label>
          <div class="flex flex-wrap items-center gap-3">
            <input id="responses-buffer" v-model="buffer" type="number" min="16" max="32768" step="1" class="input max-w-xs" @keydown.enter.prevent="save" :disabled="busy" :placeholder="placeholder(bytesToMiB(state.default_buffer_bytes))" aria-describedby="responses-buffer-help" />
            <button type="button" class="btn btn-secondary" :disabled="busy || buffer === ''" @click="buffer = ''">{{ t('admin.settings.responsesBudget.inherit') }}</button>
          </div>
          <p id="responses-buffer-help" class="text-xs text-gray-500 dark:text-gray-400">
            {{ t('admin.settings.responsesBudget.bufferHint', { used: bytesToMiB(state.buffer_used_bytes) }) }}
          </p>
        </details>
        <p v-if="invalid" role="alert" class="text-sm text-red-600 dark:text-red-400">{{ t('admin.settings.responsesBudget.invalid') }}</p>
        <div class="flex flex-wrap items-center justify-between gap-3 border-t border-gray-100 pt-4 dark:border-dark-700">
          <div class="min-w-0 flex-1 basis-52 text-xs text-gray-500 dark:text-gray-400">
            <p>{{ t('admin.settings.responsesBudget.scope') }}</p>
            <p v-if="saved && !dirty" role="status" class="mt-1 text-emerald-700 dark:text-emerald-300">{{ t('admin.settings.responsesBudget.saved') }}</p>
          </div>
          <button type="button" data-testid="budget-save" class="btn btn-primary" :disabled="busy || invalid || !dirty" @click="save">
            {{ saving ? t('common.saving') : t('admin.settings.responsesBudget.save') }}
          </button>
        </div>
      </template>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { getResponsesBudget, updateResponsesBudget, type ResponsesBudgetState } from '@/api/admin/settings'

const { t } = useI18n()
const state = ref<ResponsesBudgetState | null>(null)
const budget = ref<number | string>('')
const buffer = ref<number | string>('')
const loading = ref(false)
const saving = ref(false)
const saved = ref(false)
const error = ref('')
const busy = computed(() => loading.value || saving.value)
const form = computed(() => ({ budget_mib: Number(budget.value), buffer_mib: Number(buffer.value) }))
const dirty = computed(() => !!state.value && (form.value.budget_mib !== state.value.budget_mib || form.value.buffer_mib !== state.value.buffer_mib))
const bad = (v: string | number, lo: number, hi: number) =>
  v !== '' && (!Number.isInteger(Number(v)) || Number(v) < lo || Number(v) > hi)
const bufferInvalid = computed(() => bad(buffer.value, 16, 32768))
const invalid = computed(() => bad(budget.value, 8, 4096) || bufferInvalid.value)
const bytesToMiB = (bytes: number) => Math.round(bytes / 1048576 * 10) / 10
const mib = (n: number) => n ? n + ' MiB' : t('admin.settings.responsesBudget.off')
const placeholder = (n: number) => t('admin.settings.responsesBudget.fromConfig', { value: mib(n) })
const metrics = computed(() => {
  const s = state.value
  if (!s) return []
  const free = (n: number | null) => n === null ? '—' : n + ' MiB'
  return [
    {
      name: t('admin.settings.responsesBudget.inUse'),
      value: s.effective_mib ? s.used_mib + ' / ' + s.effective_mib + ' MiB' : mib(0),
      hint: t('admin.settings.responsesBudget.small', { used: s.small_used_mib, limit: s.small_reserve_mib }),
    },
    {
      name: t('admin.settings.responsesBudget.headroom'),
      value: free(s.available_mib),
      hint: t('admin.settings.responsesBudget.low', { minutes: s.window_minutes, value: free(s.low_mib) }),
    },
    {
      name: t('admin.settings.responsesBudget.traffic', { minutes: s.window_minutes }),
      value: t('admin.settings.responsesBudget.counts', { total: s.requests, queued: s.queued }),
      hint: t('admin.settings.responsesBudget.weight95', { value: s.p95_weight_mib ? (s.p95_weight_mib > 256 ? '>256' : s.p95_weight_mib) + ' MiB' : '—' }),
    },
    {
      name: t('admin.settings.responsesBudget.pressure'),
      value: t('admin.settings.responsesBudget.waits', { pending: s.pending, rejected: s.rejected }),
      hint: t('admin.settings.responsesBudget.waitMax', { minutes: s.window_minutes, value: (s.max_wait_ms / 1000).toFixed(2) }),
    },
  ]
})
function apply(next: ResponsesBudgetState) {
  state.value = next
  budget.value = next.budget_mib || ''
  buffer.value = next.buffer_mib || ''
}
function useSuggested() {
  if (state.value?.recommended_mib) budget.value = state.value.recommended_mib
  saved.value = false
}
async function refresh() {
  if (busy.value) return
  loading.value = true
  saved.value = false
  error.value = ''
  try {
    const next = await getResponsesBudget()
    if (dirty.value && state.value) {
      // Preserve edits, but refresh untouched fields if another admin changed them.
      if (form.value.budget_mib === state.value.budget_mib) budget.value = next.budget_mib || ''
      if (form.value.buffer_mib === state.value.buffer_mib) buffer.value = next.buffer_mib || ''
      state.value = next
    } else apply(next)
  } catch {
    error.value = t('admin.settings.responsesBudget.loadFailed')
  } finally {
    loading.value = false
  }
}
async function save() {
  if (busy.value || invalid.value || !dirty.value) return
  saving.value = true
  saved.value = false
  error.value = ''
  try {
    apply(await updateResponsesBudget(form.value))
    saved.value = true
  } catch {
    error.value = t('admin.settings.responsesBudget.saveFailed')
  } finally {
    saving.value = false
  }
}
onMounted(refresh)
</script>
