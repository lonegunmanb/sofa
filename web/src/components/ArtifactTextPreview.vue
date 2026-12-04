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

// A truncated document is never parsed: only a complete, small JSON file is pretty-printed.
function formatText(raw: string, allowJson: boolean): string {
  if (!allowJson || !isJson.value) return raw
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

function decodeCappedBytes(bytes: Uint8Array, truncated: boolean): string {
  if (!truncated) return new TextDecoder('utf-8').decode(bytes)
  const strict = new TextDecoder('utf-8', { fatal: true })
  for (let end = bytes.length; end > Math.max(0, bytes.length - 4); end -= 1) {
    try {
      return strict.decode(bytes.subarray(0, end))
    } catch {
      // A multi-byte sequence was split by the byte cap: back off one byte and retry.
    }
  }
  return new TextDecoder('utf-8').decode(bytes)
}

/**
 * Stream the artifact body and stop at `MAX_PREVIEW_BYTES`: a multi-megabyte download is cancelled
 * instead of buffered, so the main thread never parses an unbounded string.
 */
async function readCappedBody(resp: Response): Promise<{ raw: string; truncated: boolean }> {
  const body = resp.body
  if (!body || typeof body.getReader !== 'function') {
    const capped = truncateToUtf8Bytes(await resp.text(), MAX_PREVIEW_BYTES)
    return { raw: capped.text, truncated: capped.truncated }
  }

  const reader = body.getReader()
  const chunks: Uint8Array[] = []
  let total = 0
  let truncated = false
  try {
    for (;;) {
      const { done, value } = await reader.read()
      if (done) break
      if (!value) continue
      if (total + value.byteLength > MAX_PREVIEW_BYTES) {
        const remaining = MAX_PREVIEW_BYTES - total
        if (remaining > 0) {
          chunks.push(value.subarray(0, remaining))
          total += remaining
        }
        truncated = true
        await reader.cancel()
        break
      }
      chunks.push(value)
      total += value.byteLength
    }
  } finally {
    try {
      reader.releaseLock()
    } catch {
      // The reader may already be released by `cancel()`; nothing else to do.
    }
  }

  const merged = new Uint8Array(total)
  let offset = 0
  for (const chunk of chunks) {
    merged.set(chunk, offset)
    offset += chunk.byteLength
  }
  return { raw: decodeCappedBytes(merged, truncated), truncated }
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
    const capped = await readCappedBody(resp)
    if (unmounted || startedAt !== generation) return
    // Pretty-printing expands the payload (indentation), so a complete JSON document is capped
    // again on the rendered bytes; a body truncated mid-stream is never parsed at all.
    const rendered = capped.truncated
      ? { text: capped.raw, truncated: true }
      : truncateToUtf8Bytes(formatText(capped.raw, true), MAX_PREVIEW_BYTES)
    content.value = rendered.text
    truncated.value = rendered.truncated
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
