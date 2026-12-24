<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ApiError, grantNodeWritablePaths } from '../api/client'
import type { GrantNodeWritablePathsResponse, NodeDetailResponse } from '../api/types'
import {
  isTerminalNodeStatus,
  mergeWritablePaths,
  parseWritablePathInput,
  writablePathGrantEligibility,
  writableScopeKind
} from '../lib/writablePaths'

const props = defineProps<{
  runId: string
  nodeAddr: string
  detail: NodeDetailResponse | null
}>()

const emit = defineEmits<{
  (e: 'granted', payload: GrantNodeWritablePathsResponse): void
}>()

const grantedOverride = ref<string[] | null>(null)
const hasEffectiveOverride = ref(false)
const effectiveOverride = ref<string[] | null>(null)
const pathInput = ref('')
const reasonInput = ref('')
const submitting = ref(false)
const errorMessage = ref('')
const successMessage = ref('')

// A successful POST is only an interim projection until the parent supplies a newer authoritative
// node detail snapshot. Keep the selection/epoch fence separate from the detail revision so a
// same-node same-epoch refresh that overlaps an in-flight POST still reports the POST outcome and
// triggers a fresh authoritative read, while a true selection/epoch change discards it entirely.
let selectionFence = 0
let detailRevision = 0
let submitSeq = 0

const eligibility = computed(() => writablePathGrantEligibility(props.detail))
const isPending = computed(() => eligibility.value === 'pending')
const isNotApplicable = computed(() => eligibility.value === 'not-applicable')
const isScopeUnresolved = computed(() => isPending.value || isNotApplicable.value)
const isTerminal = computed(
  () => isTerminalNodeStatus(props.detail?.status) || eligibility.value === 'settled'
)
const initialPaths = computed(() => props.detail?.initial_writable_paths)
const initialScope = computed(() =>
  isScopeUnresolved.value ? 'pending' : writableScopeKind(initialPaths.value)
)
const grantedPaths = computed(
  () => grantedOverride.value ?? props.detail?.granted_writable_paths ?? []
)
const effectivePaths = computed(() =>
  hasEffectiveOverride.value ? effectiveOverride.value : props.detail?.effective_writable_paths
)
const effectiveScope = computed(() =>
  isScopeUnresolved.value ? 'pending' : writableScopeKind(effectivePaths.value)
)
const parsedPaths = computed(() => parseWritablePathInput(pathInput.value))
const canSubmit = computed(
  () => !submitting.value && eligibility.value === 'eligible' && parsedPaths.value.length > 0
)

function clearInterimProjection() {
  grantedOverride.value = null
  hasEffectiveOverride.value = false
  effectiveOverride.value = null
}

watch(
  () => [props.runId, props.nodeAddr],
  () => {
    selectionFence += 1
    detailRevision += 1
    clearInterimProjection()
    pathInput.value = ''
    reasonInput.value = ''
    errorMessage.value = ''
    successMessage.value = ''
  }
)

// Any authoritative detail refresh (same node rerun/epoch reset or a grant made elsewhere) replaces
// the temporary POST projection instead of letting it pin the displayed scopes.
watch(
  () => props.detail,
  () => {
    detailRevision += 1
    clearInterimProjection()
    errorMessage.value = ''
    successMessage.value = ''
  }
)

watch(
  () => props.detail?.current_epoch,
  () => {
    selectionFence += 1
    detailRevision += 1
    clearInterimProjection()
  }
)

async function submitGrant() {
  if (!canSubmit.value) return
  const toGrant = parsedPaths.value
  const requestSelectionFence = selectionFence
  const requestDetailRevision = detailRevision
  const requestSeq = ++submitSeq
  submitting.value = true
  errorMessage.value = ''
  successMessage.value = ''
  try {
    const response = await grantNodeWritablePaths(props.runId, props.nodeAddr, {
      paths: toGrant,
      reason: reasonInput.value.trim() || undefined
    })
    if (requestSelectionFence !== selectionFence) {
      // The selected node or worker epoch changed while the POST was in flight.
      return
    }
    const detailRefreshedDuringPost = requestDetailRevision !== detailRevision
    if (!detailRefreshedDuringPost) {
      grantedOverride.value = response?.granted_writable_paths
        ? [...response.granted_writable_paths]
        : mergeWritablePaths(grantedPaths.value, toGrant)
      if (response && 'effective_writable_paths' in response) {
        hasEffectiveOverride.value = true
        effectiveOverride.value = response.effective_writable_paths ?? null
      }
    }
    pathInput.value = ''
    reasonInput.value = ''
    successMessage.value = `Granted ${toGrant.join(', ')}`
    // Always emit so the parent performs a fresh authoritative read; when a same-epoch refresh
    // overlapped the POST, the panel skips the stale optimistic override above.
    emit('granted', response ?? {})
  } catch (err) {
    if (requestSelectionFence !== selectionFence) return
    errorMessage.value =
      err instanceof ApiError
        ? err.message
        : err instanceof Error
          ? err.message
          : 'Failed to grant writable paths'
  } finally {
    if (requestSeq === submitSeq) submitting.value = false
  }
}
</script>

<template>
  <section class="config-card writable-paths-panel" data-testid="writable-paths-panel">
    <h4>Writable Paths</h4>
    <dl class="config-dl">
      <dt>Initial</dt>
      <dd class="mono" data-testid="initial-writable-paths">
        <template v-if="isNotApplicable">
          Not applicable — writable paths are scoped on executable worker nodes
        </template>
        <template v-else-if="initialScope === 'pending'">
          Pending — resolves on first dispatch
        </template>
        <template v-else-if="initialScope === 'unrestricted'">
          Unrestricted (whole workspace writable)
        </template>
        <template v-else-if="initialScope === 'read-only'">
          Read-only (no writable paths)
        </template>
        <template v-else>
          <span
            v-for="path in initialPaths ?? []"
            :key="path"
            class="badge mono writable-path-badge"
            :data-testid="`initial-writable-path-${path}`"
          >
            {{ path }}
          </span>
        </template>
      </dd>

      <dt>Temporary granted</dt>
      <dd class="mono" data-testid="granted-writable-paths">
        <template v-if="grantedPaths.length">
          <span
            v-for="path in grantedPaths"
            :key="path"
            class="badge mono writable-path-badge"
            :data-testid="`granted-writable-path-${path}`"
          >
            {{ path }}
          </span>
        </template>
        <template v-else>None</template>
      </dd>

      <dt>Effective</dt>
      <dd class="mono" data-testid="effective-writable-paths">
        <template v-if="isNotApplicable">
          Not applicable — writable paths are scoped on executable worker nodes
        </template>
        <template v-else-if="effectiveScope === 'pending'">
          Pending — resolves on first dispatch
        </template>
        <template v-else-if="effectiveScope === 'unrestricted'">
          Unrestricted (whole workspace writable)
        </template>
        <template v-else-if="effectiveScope === 'read-only'">
          Read-only (no writable paths)
        </template>
        <template v-else>
          <span
            v-for="path in effectivePaths ?? []"
            :key="path"
            class="badge mono writable-path-badge"
            :data-testid="`effective-writable-path-${path}`"
          >
            {{ path }}
          </span>
        </template>
      </dd>
    </dl>

    <div
      v-if="eligibility === 'eligible'"
      class="ad-hoc-grant"
      data-testid="ad-hoc-writable-grant-form"
    >
      <div class="muted ad-hoc-grant-label">Grant temporary writable paths</div>
      <textarea
        v-model="pathInput"
        rows="2"
        class="ad-hoc-grant-paths"
        placeholder="One path or glob per line, e.g.&#10;src/generated/**&#10;docs/**"
        data-testid="ad-hoc-writable-path-input"
      />
      <span class="muted ad-hoc-grant-help">
        One path or glob per line. Commas are preserved as part of the path/glob.
      </span>
      <input
        v-model="reasonInput"
        type="text"
        placeholder="Reason (optional)"
        data-testid="ad-hoc-writable-path-reason"
      />
      <button
        type="button"
        class="primary"
        :disabled="!canSubmit"
        data-testid="ad-hoc-writable-grant-submit"
        @click="submitGrant"
      >
        {{ submitting ? 'Granting…' : 'Grant writable paths' }}
      </button>
      <p v-if="errorMessage" class="error-text" data-testid="ad-hoc-writable-grant-error">
        {{ errorMessage }}
      </p>
      <p v-if="successMessage" class="success-text" data-testid="ad-hoc-writable-grant-success">
        {{ successMessage }}
      </p>
    </div>
    <p
      v-else-if="eligibility === 'pending'"
      class="muted"
      data-testid="ad-hoc-writable-grant-pending"
    >
      Writable paths scope is pending until this node is dispatched.
    </p>
    <p
      v-else-if="eligibility === 'not-applicable'"
      class="muted"
      data-testid="ad-hoc-writable-grant-not-applicable"
    >
      Writable paths can only be granted on executable worker nodes.
    </p>
    <p
      v-else
      class="muted"
      data-testid="ad-hoc-writable-grant-terminal"
    >
      Node is terminal or fallback-settled; writable paths can no longer be granted.
    </p>
  </section>
</template>

<style scoped>
.writable-paths-panel {
  border: 1px solid var(--border, #1f2937);
  border-radius: 8px;
  padding: 0.5rem 0.6rem;
  min-width: 0;
}

.writable-paths-panel h4 {
  margin: 0 0 0.4rem;
  font-size: 0.78rem;
}

.config-dl {
  display: grid;
  grid-template-columns: minmax(96px, max-content) minmax(0, 1fr);
  gap: 0.2rem 0.5rem;
  margin: 0;
  font-size: 0.72rem;
}

.config-dl dt {
  color: var(--text-2, #94a3b8);
}

.config-dl dd {
  margin: 0;
  min-width: 0;
  overflow-wrap: anywhere;
}

.writable-path-badge {
  display: inline-flex;
  margin: 0 0.25rem 0.25rem 0;
  padding: 0 6px;
  border-radius: 999px;
  border: 1px solid var(--border, #1f2937);
  font-size: 0.66rem;
}

.mono {
  font-family: var(--mono, ui-monospace, SFMono-Regular, Menlo, monospace);
}

.muted {
  color: var(--text-2, #94a3b8);
}

.ad-hoc-grant {
  display: flex;
  flex-direction: column;
  gap: 0.35rem;
  margin-top: 0.5rem;
  font-size: 0.72rem;
}

.ad-hoc-grant input,
.ad-hoc-grant textarea {
  font-size: 0.72rem;
  padding: 0.25rem 0.4rem;
  border-radius: 5px;
  border: 1px solid var(--border, #1f2937);
  background: #0d1524;
  color: inherit;
  font-family: var(--mono, ui-monospace, SFMono-Regular, Menlo, monospace);
}

.ad-hoc-grant-help {
  font-size: 0.66rem;
}

.ad-hoc-grant button {
  align-self: flex-start;
  font-size: 0.7rem;
  padding: 0.2rem 0.5rem;
  border-radius: 5px;
}

.error-text {
  color: #fca5a5;
  margin: 0;
}

.success-text {
  color: #86efac;
  margin: 0;
}
</style>
