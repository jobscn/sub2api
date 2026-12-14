<template>
  <section class="card" aria-labelledby="release-source-title">
    <div class="border-b border-gray-100 px-6 py-4 dark:border-dark-700">
      <h2 id="release-source-title" class="text-lg font-semibold text-gray-900 dark:text-white">
        {{ text('版本更新', 'Version updates') }}
      </h2>
      <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">
        {{ text('选择版本提示、发布历史和回滚列表使用的 GitHub 仓库。切换来源不会安装更新。', 'Choose the GitHub repository for update checks, release history, and rollback candidates. Changing the source does not install an update.') }}
      </p>
    </div>
    <div class="space-y-3 p-6">
      <label for="update-repository" class="block text-sm font-medium text-gray-700 dark:text-gray-300">{{ text('更新来源', 'Update source') }}</label>
      <div class="flex flex-wrap items-center gap-3">
        <select id="update-repository" v-model="selected" class="input max-w-md" :disabled="loading || saving || saved === null">
          <option :value="DEFAULT_UPDATE_REPOSITORY">{{ text('我的 fork', 'My fork') }} ({{ DEFAULT_UPDATE_REPOSITORY }})</option>
          <option :value="OFFICIAL_UPDATE_REPOSITORY">{{ text('官方', 'Official') }} ({{ OFFICIAL_UPDATE_REPOSITORY }})</option>
        </select>
        <button type="button" class="btn btn-primary" :disabled="loading || saving || saved === null || selected === saved" @click="save">
          {{ saving ? text('保存中…', 'Saving…') : text('保存更新来源', 'Save update source') }}
        </button>
        <a v-if="saved" :href="`https://github.com/${saved}/releases`" target="_blank" rel="noopener noreferrer" class="text-sm text-primary-600 dark:text-primary-400">
          {{ text('版本历史', 'Release history') }}
        </a>
      </div>
      <p v-if="error" role="alert" class="text-sm text-red-600 dark:text-red-400">{{ error }}</p>
      <p v-if="savedMessage" role="status" class="text-sm text-green-700 dark:text-green-400">{{ savedMessage }}</p>
      <p class="text-xs text-gray-500 dark:text-gray-400">
        {{ text('Docker 部署：请通过现有部署流程更新 Sub2API 镜像。此设置只切换版本来源，不会修改容器或数据。', 'For Docker deployments, update the Sub2API image using your existing deployment workflow. This setting only changes the release source; it does not modify containers or data.') }}
      </p>
    </div>
  </section>
</template>

<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import {
  DEFAULT_UPDATE_REPOSITORY,
  OFFICIAL_UPDATE_REPOSITORY,
  getUpdateRepository,
  setUpdateRepository,
  type UpdateRepository
} from '@/api/admin/system'
import { useAppStore } from '@/stores'

const { locale } = useI18n()
const text = (zh: string, en: string) => locale.value.startsWith('zh') ? zh : en
const appStore = useAppStore()
const selected = ref<UpdateRepository>(DEFAULT_UPDATE_REPOSITORY)
const saved = ref<UpdateRepository | null>(null)
const loading = ref(true)
const saving = ref(false)
const error = ref('')
const savedMessage = ref('')

onMounted(async () => {
  try {
    const data = await getUpdateRepository()
    selected.value = saved.value = data.repository
  } catch {
    error.value = text('读取更新来源失败，请刷新重试。', 'Could not load the update source. Refresh and try again.')
  } finally {
    loading.value = false
  }
})

async function save() {
  if (loading.value || saving.value || saved.value === null || selected.value === saved.value) return
  saving.value = true
  error.value = ''
  savedMessage.value = ''
  try {
    const data = await setUpdateRepository(selected.value)
    selected.value = saved.value = data.repository
    savedMessage.value = text('已保存，无需重启。', 'Saved. No restart needed.')
    appStore.clearVersionCache(data.repository)
    void appStore.fetchVersion(true)
  } catch {
    error.value = text('保存更新来源失败，请重试。', 'Could not save the update source. Try again.')
  } finally {
    saving.value = false
  }
}
</script>
