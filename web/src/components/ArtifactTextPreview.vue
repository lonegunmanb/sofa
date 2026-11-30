<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { apiRequest, mintPreviewUrl } from '../api/client'

const props = defineProps<{
  runId: string
  artifactId: string
  title?: string
}>()

const MAX_PREVIEW_BYTES = 200 * 1024

const previewUrl = ref('')
const content = ref('')
const truncated = ref(false)
const loading = ref(false)
const errorMessage = ref('')

let generation = 0
let unmounted = false

const lowerTitle = computed(() => (props.title || props.artifactId).toLowerCase())
const isJson = computed(() => lowerTitle.value.endsWith('.json'))
const isMarkdown = computed(
  () => lowerTitle.value.endsWith('.md') || lowerTitle.value.endsWith('.markdown')
)

function formatText(raw: string): string {
  if (!isJson.value) return raw
  try {
    return JSON.stringify(JSON.parse(raw), null, 2)
  } catch {
    return raw
  }
}

// Cut on a UTF-8 character boundary so a truncated preview never ends with a
// partial multi-byte sequence (which would surface as U+FFFD).
function truncateToUtf8Bytes(text: string, maxBytes: number): { text: string; truncated: boolean } {
  const bytes = new TextEncoder().encode(text)
  if (bytes.length <= maxBytes) return { text, truncated: false }
  const strict = new TextDecoder('utf-8', { fatal: true })
  let end = maxBytes
  while (end > 0) {
    try {
      return { text: strict.decode(bytes.subarray(0, end)), truncated: true }
    } catch {
      end -= 1
    }
  }
  return { text: '', truncated: true }
}

function resetPreview() {
  previewUrl.value = ''
  content.value = ''
  truncated.value = false
  errorMessage.value = ''
}

async function loadPreview() {
  if (!props.runId || !props.artifactId) {
    resetPreview()
    return
  }
  const startedAt = ++generation
  loading.value = true
  errorMessage.value = ''
  truncated.value = false
  content.value = ''
  try {
    const url = await mintPreviewUrl(props.runId, props.artifactId)
    if (unmounted || startedAt !== generation) return
    previewUrl.value = url
    const resp = await apiRequest(url)
    const raw = await resp.text()
    if (unmounted || startedAt !== generation) return
    const capped = truncateToUtf8Bytes(formatText(raw), MAX_PREVIEW_BYTES)
    content.value = capped.text
    truncated.value = capped.truncated
  } catch (err) {
    if (unmounted || startedAt !== generation) return
    errorMessage.value = err instanceof Error ? err.message : 'Failed to load artifact preview'
  } finally {
    if (!unmounted && startedAt === generation) loading.value = false
  }
}

watch(
  () => [props.runId, props.artifactId],
  () => {
    resetPreview()
    void loadPreview()
  },
  { immediate: true }
)

onUnmounted(() => {
  unmounted = true
  generation += 1
})
</script>

<template>
  <div class="artifact-text-preview" data-testid="artifact-text-preview">
    <div class="text-preview-header row">
      <span class="mono">{{ title || artifactId }}</span>
      <span class="badge">escaped-text</span>
      <a
        v-if="previewUrl"
        :href="previewUrl"
        download
        :title="title"
        data-testid="artifact-download"
        >Download</a
      >
      <a
        v-if="previewUrl"
        :href="previewUrl"
        target="_blank"
        rel="noopener noreferrer"
        data-testid="artifact-open"
        >Open in new tab</a
      >
      <button type="button" @click="loadPreview" :disabled="loading">Refresh Ticket</button>
    </div>

    <p v-if="loading" class="muted">Fetching artifact preview...</p>
    <p v-else-if="errorMessage" class="error-text">{{ errorMessage }}</p>
    <p v-if="truncated" class="truncation-note" data-testid="artifact-truncated">
      Preview truncated to the first 200 KB (UTF-8 bytes) — download the artifact for the full
      content.
    </p>
    <pre v-if="content" class="artifact-text mono" :class="{ markdown: isMarkdown }">{{ content }}</pre>
  </div>
</template>

<style scoped>
.artifact-text-preview {
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
}

.text-preview-header {
  justify-content: space-between;
  gap: 0.5rem;
  flex-wrap: wrap;
}

.artifact-text {
  background: #020617;
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 0.75rem;
  max-height: 320px;
  overflow: auto;
  white-space: pre-wrap;
  word-break: break-word;
  font-size: 0.8rem;
  margin: 0;
}

.truncation-note {
  color: #fbbf24;
  margin: 0;
  font-size: 0.8rem;
}

.error-text {
  color: #fca5a5;
  margin: 0;
}
</style>
