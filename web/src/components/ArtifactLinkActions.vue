<script setup lang="ts">
import { ref, watch } from 'vue'
import { mintPreviewUrl } from '../api/client'

const props = defineProps<{
  runId: string
  artifactId: string
  title?: string
}>()

const previewUrl = ref('')
const loading = ref(false)
const errorMessage = ref('')

let generation = 0

watch(
  () => [props.runId, props.artifactId],
  () => {
    generation += 1
    previewUrl.value = ''
    errorMessage.value = ''
    loading.value = false
  }
)

async function prepareLinks() {
  if (!props.runId || !props.artifactId) return
  const startedAt = ++generation
  loading.value = true
  errorMessage.value = ''
  try {
    const url = await mintPreviewUrl(props.runId, props.artifactId)
    if (startedAt !== generation) return
    previewUrl.value = url
  } catch (err) {
    if (startedAt !== generation) return
    errorMessage.value = err instanceof Error ? err.message : 'Failed to mint artifact links'
  } finally {
    if (startedAt === generation) loading.value = false
  }
}
</script>

<template>
  <span class="artifact-link-actions row" data-testid="artifact-link-actions">
    <button
      v-if="!previewUrl"
      type="button"
      :disabled="loading"
      data-testid="prepare-artifact-links"
      @click="prepareLinks"
    >
      {{ loading ? 'Preparing links...' : 'Get Download Links' }}
    </button>
    <template v-else>
      <a :href="previewUrl" download :title="title" data-testid="artifact-download">Download</a>
      <a
        :href="previewUrl"
        target="_blank"
        rel="noopener noreferrer"
        :title="title"
        data-testid="artifact-open"
        >Open in new tab</a
      >
    </template>
    <span v-if="errorMessage" class="error-text" data-testid="artifact-link-error">
      {{ errorMessage }}
    </span>
  </span>
</template>

<style scoped>
.artifact-link-actions {
  gap: 0.5rem;
  align-items: center;
}

.error-text {
  color: #fca5a5;
}
</style>
