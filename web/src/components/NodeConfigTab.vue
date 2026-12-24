<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ApiError, getNodeHCL } from '../api/client'
import type {
  GrantNodeWritablePathsResponse,
  LogUsage,
  NodeDetailResponse,
  NodeSessionDetail,
  SandboxMountSummary,
  WorkerConfigSummary
} from '../api/types'
import WritablePathsPanel from './WritablePathsPanel.vue'

const props = defineProps<{
  runId: string
  nodeAddr: string
  detail: NodeDetailResponse | null
}>()

const emit = defineEmits<{
  (e: 'writable-paths-granted', payload: GrantNodeWritablePathsResponse): void
}>()

const config = computed<WorkerConfigSummary | null>(() => props.detail?.worker_config ?? null)
const workerSession = computed<NodeSessionDetail | null>(() => props.detail?.worker_session ?? null)
const qcSession = computed<NodeSessionDetail | null>(() => props.detail?.qc_session ?? null)
const hasAnyConfig = computed(() => Boolean(config.value || workerSession.value))
const sourceKind = computed(() => config.value?.source ?? '')

const workerModel = computed(() => workerSession.value?.model || config.value?.model || '')
const workerProfile = computed(() => workerSession.value?.profile || config.value?.profile || '')
const workerReasoning = computed(
  () => workerSession.value?.reasoning_effort || config.value?.reasoning_effort || ''
)
const workerProvider = computed(
  () => workerSession.value?.model_provider || config.value?.model_provider?.address || ''
)
const workerHarness = computed(
  () => workerSession.value?.harness || config.value?.harness?.address || ''
)
const workerSandbox = computed(
  () => workerSession.value?.sandbox || config.value?.sandbox?.address || ''
)

const sandboxSummary = computed(() => {
  const sandbox = config.value?.sandbox
  if (!sandbox) return 'Sandbox'
  const parts = ['Sandbox', sandbox.runtime, sandbox.image].filter(Boolean)
  return parts.join(' · ')
})

const harnessSummary = computed(() => {
  const harness = config.value?.harness
  if (!harness) return 'Harness'
  const label = harness.name || harness.address || ''
  const version = harness.version ? `${label}@${harness.version}` : label
  return ['Harness', version].filter(Boolean).join(' · ')
})

const providerSummary = computed(() => {
  const provider = config.value?.model_provider
  if (!provider) return 'Model Provider'
  return ['Model Provider', provider.type || provider.address].filter(Boolean).join(' · ')
})

const hasExecution = computed(() => {
  const cfg = config.value
  if (!cfg) return false
  return Boolean(
    cfg.permission ||
      cfg.writable_paths?.length ||
      cfg.timeout ||
      cfg.checkpoint_rounds ||
      cfg.checkpoint_tool_calls ||
      cfg.checkpoint_interval ||
      cfg.max_protocol_attempts ||
      cfg.required_arch ||
      cfg.upstream_ref ||
      cfg.base_sha ||
      cfg.retry
  )
})

const hasTools = computed(() => {
  const cfg = config.value
  if (!cfg) return false
  return Boolean(
    cfg.tool_ids?.length ||
      cfg.mcp_tool_ids?.length ||
      cfg.mcp_resource_ids?.length ||
      cfg.terminate_tool_id ||
      cfg.allowed_tools?.length ||
      cfg.disallowed_tools?.length ||
      cfg.tool_call_quota ||
      cfg.skills?.length ||
      cfg.skill_directories?.length ||
      cfg.disabled_skills?.length ||
      cfg.artifacts?.length ||
      cfg.imports?.length
  )
})

const hasRetry = computed(() => {
  const retry = config.value?.retry
  return Boolean(
    retry &&
      (retry.lifecycle_retries !== undefined ||
        retry.model_call_retries !== undefined ||
        retry.interval ||
        retry.max_interval ||
        retry.error_message_regex?.length)
  )
})

const showQC = computed(() => Boolean(qcSession.value || config.value?.qc))
const fallbacks = computed(() => config.value?.fallbacks ?? [])
const prompts = computed(() => {
  const cfg = config.value
  if (!cfg) return []
  const rows: Array<{ label: string; value: string; masked: boolean; deferred: boolean }> = []
  if (cfg.system_prompt || cfg.system_prompt_masked || cfg.system_prompt_deferred) {
    rows.push({
      label: 'System Prompt',
      value: cfg.system_prompt ?? '',
      masked: cfg.system_prompt_masked === true,
      deferred: cfg.system_prompt_deferred === true
    })
  }
  if (cfg.prompt || cfg.prompt_masked || cfg.prompt_deferred) {
    rows.push({
      label: 'Prompt',
      value: cfg.prompt ?? '',
      masked: cfg.prompt_masked === true,
      deferred: cfg.prompt_deferred === true
    })
  }
  return rows
})

function formatTokenCount(value?: number): string {
  if (typeof value !== 'number' || !Number.isFinite(value)) return '0'
  return Math.trunc(value)
    .toString()
    .replace(/\B(?=(\d{3})+(?!\d))/g, ',')
}

function usageLine(usage?: LogUsage): string {
  if (!usage) return ''
  return [
    `input ${formatTokenCount(usage.input_tokens)}`,
    `output ${formatTokenCount(usage.output_tokens)}`,
    `reasoning ${formatTokenCount(usage.reasoning_tokens)}`,
    `cache read ${formatTokenCount(usage.cache_read_tokens)}`
  ].join(' · ')
}

function mountLabel(mount: SandboxMountSummary): string {
  return `${mount.source} → ${mount.target}${mount.read_only ? ' (ro)' : ''}`
}

function quotaLine(quota?: Record<string, number>): string {
  if (!quota) return ''
  return Object.keys(quota)
    .sort()
    .map((key) => `${key}=${quota[key]}`)
    .join(', ')
}

const hclDisclosure = ref<HTMLDetailsElement | null>(null)
const hclGen = ref(0)
const hclText = ref('')
const hclError = ref('')
const hclLoaded = ref(false)
const hclLoading = ref(false)
const hclCopied = ref(false)

function resetHcl() {
  hclGen.value += 1
  hclText.value = ''
  hclError.value = ''
  hclLoaded.value = false
  hclLoading.value = false
  hclCopied.value = false
  if (hclDisclosure.value) hclDisclosure.value.open = false
}

watch(
  () => [props.runId, props.nodeAddr],
  () => resetHcl()
)

async function onToggleHcl(event: Event) {
  const target = event.target as HTMLDetailsElement | null
  if (!target?.open || hclLoaded.value || hclLoading.value) return
  const gen = hclGen.value
  hclLoading.value = true
  try {
    const response = await getNodeHCL(props.runId, props.nodeAddr)
    if (gen !== hclGen.value) return
    hclText.value = response?.hcl ?? ''
    hclLoaded.value = true
  } catch (error) {
    if (gen !== hclGen.value) return
    hclError.value =
      error instanceof ApiError && error.status === 422
        ? 'No editable HCL is available for this node.'
        : 'Failed to load HCL for this node.'
    hclLoaded.value = true
  } finally {
    if (gen === hclGen.value) hclLoading.value = false
  }
}

async function copyHcl() {
  if (!hclText.value) return
  try {
    await navigator.clipboard?.writeText(hclText.value)
    hclCopied.value = true
  } catch {
    hclCopied.value = false
  }
}
</script>

<template>
  <div class="node-config-tab" data-testid="node-config-tab">
    <span
      v-if="sourceKind === 'plan'"
      class="config-source-badge plan"
      data-testid="config-source-plan"
    >
      Static plan · not dispatched yet
    </span>
    <span
      v-else-if="sourceKind === 'dispatch'"
      class="config-source-badge dispatch"
      data-testid="config-source-dispatch"
    >
      Effective dispatch
    </span>

    <WritablePathsPanel
      :run-id="runId"
      :node-addr="nodeAddr"
      :detail="detail"
      @granted="emit('writable-paths-granted', $event)"
    />

    <p v-if="!hasAnyConfig" class="config-empty" data-testid="config-empty-state">
      No worker configuration for this node kind.
    </p>

    <template v-else>
      <section class="config-card" data-testid="inline-worker-session-card">
        <h4>Worker Session</h4>
        <div class="config-grid">
          <div>
            <div class="muted">Model</div>
            <code class="mono">{{ workerModel || '—' }}</code>
          </div>
          <div>
            <div class="muted">Profile</div>
            <code class="mono">{{ workerProfile || '—' }}</code>
          </div>
          <div>
            <div class="muted">Reasoning Effort</div>
            <code class="mono">{{ workerReasoning || '—' }}</code>
          </div>
          <div>
            <div class="muted">Model Provider</div>
            <code class="mono">{{ workerProvider || '—' }}</code>
          </div>
          <div>
            <div class="muted">Harness</div>
            <code class="mono">{{ workerHarness || '—' }}</code>
          </div>
          <div>
            <div class="muted">Sandbox</div>
            <code class="mono">{{ workerSandbox || '—' }}</code>
          </div>
          <div v-if="workerSession?.runtime?.active_phase || detail?.active_phase">
            <div class="muted">Active Phase</div>
            <span class="badge mono">{{ workerSession?.runtime?.active_phase || detail?.active_phase }}</span>
          </div>
          <div v-if="workerSession?.runtime?.session_id">
            <div class="muted">Session ID</div>
            <code class="mono">{{ workerSession.runtime.session_id }}</code>
          </div>
          <div v-if="workerSession?.runtime?.round">
            <div class="muted">Round</div>
            <span class="badge mono">#{{ workerSession.runtime.round }}</span>
          </div>
        </div>
        <div
          v-if="workerSession?.runtime?.usage"
          class="config-usage mono"
          data-testid="worker-session-usage"
        >
          {{ usageLine(workerSession.runtime.usage) }}
        </div>
      </section>

      <details
        v-if="config?.sandbox"
        class="config-details"
        data-testid="config-sandbox-details"
      >
        <summary>{{ sandboxSummary }}</summary>
        <dl class="config-dl">
          <dt>runtime</dt>
          <dd class="mono">{{ config.sandbox.runtime || '—' }}</dd>
          <dt>image</dt>
          <dd class="mono">{{ config.sandbox.image || '—' }}</dd>
          <dt>network</dt>
          <dd class="mono">{{ config.sandbox.network || '—' }}</dd>
          <dt>cpus</dt>
          <dd class="mono">{{ config.sandbox.resources?.cpus || '—' }}</dd>
          <dt>memory</dt>
          <dd class="mono">{{ config.sandbox.resources?.memory || '—' }}</dd>
          <dt v-if="config.sandbox.resources?.devices?.length">devices</dt>
          <dd v-if="config.sandbox.resources?.devices?.length" class="mono">
            {{ config.sandbox.resources.devices.map((d) => `${d.name}×${d.count}`).join(', ') }}
          </dd>
          <dt v-if="config.sandbox.constraints?.length">constraints</dt>
          <dd v-if="config.sandbox.constraints?.length" class="mono">
            {{ config.sandbox.constraints.map((c) => `${c.attribute}${c.operator || ''}${c.value || ''}`).join(', ') }}
          </dd>
          <dt v-if="config.sandbox.affinities?.length">affinities</dt>
          <dd v-if="config.sandbox.affinities?.length" class="mono">
            {{ config.sandbox.affinities.map((a) => `${a.attribute}${a.operator || ''}${a.value || ''}(${a.weight})`).join(', ') }}
          </dd>
          <dt v-if="config.sandbox.mounts?.length">mounts</dt>
          <dd v-if="config.sandbox.mounts?.length" class="mono">
            <div v-for="mount in config.sandbox.mounts" :key="`${mount.source}:${mount.target}`">
              {{ mountLabel(mount) }}
            </div>
          </dd>
          <dt v-if="config.sandbox.container_nesting">container_nesting</dt>
          <dd v-if="config.sandbox.container_nesting" class="mono">
            {{ config.sandbox.container_nesting.runtime || '—' }} ·
            {{ config.sandbox.container_nesting.image || '—' }}
            <span v-if="config.sandbox.container_nesting.privileged"> · privileged</span>
          </dd>
        </dl>
      </details>

      <details
        v-if="config?.harness"
        class="config-details"
        data-testid="config-harness-details"
      >
        <summary>{{ harnessSummary }}</summary>
        <dl class="config-dl">
          <dt>name</dt>
          <dd class="mono">{{ config.harness.name || '—' }}</dd>
          <dt v-if="config.harness.source">source</dt>
          <dd v-if="config.harness.source" class="mono">{{ config.harness.source }}</dd>
          <dt v-if="config.harness.version">version</dt>
          <dd v-if="config.harness.version" class="mono">{{ config.harness.version }}</dd>
          <dt v-if="config.harness.signature">signature</dt>
          <dd v-if="config.harness.signature" class="mono">{{ config.harness.signature }}</dd>
          <dt v-if="config.harness.env_refs">env_refs</dt>
          <dd v-if="config.harness.env_refs" class="mono">
            <div v-for="(value, key) in config.harness.env_refs" :key="key">
              {{ key }} → {{ value }}
            </div>
          </dd>
          <dt v-if="config.harness.options">options</dt>
          <dd v-if="config.harness.options">
            <pre class="config-code">{{ JSON.stringify(config.harness.options, null, 2) }}</pre>
          </dd>
        </dl>
      </details>

      <details
        v-if="config?.model_provider"
        class="config-details"
        data-testid="config-provider-details"
      >
        <summary>{{ providerSummary }}</summary>
        <dl class="config-dl">
          <dt>type</dt>
          <dd class="mono">{{ config.model_provider.type || '—' }}</dd>
          <dt v-if="config.model_provider.endpoint">endpoint</dt>
          <dd v-if="config.model_provider.endpoint" class="mono">
            {{ config.model_provider.endpoint }}
          </dd>
          <dt v-if="config.model_provider.wire_api">wire_api</dt>
          <dd v-if="config.model_provider.wire_api" class="mono">
            {{ config.model_provider.wire_api }}
          </dd>
          <dt v-if="config.model_provider.transport">transport</dt>
          <dd v-if="config.model_provider.transport" class="mono">
            {{ config.model_provider.transport }}
          </dd>
          <dt v-if="config.model_provider.api_key_ref">api_key_ref</dt>
          <dd v-if="config.model_provider.api_key_ref" class="mono">
            {{ config.model_provider.api_key_ref }}
          </dd>
          <dt v-if="config.model_provider.bearer_token_ref">bearer_token_ref</dt>
          <dd v-if="config.model_provider.bearer_token_ref" class="mono">
            {{ config.model_provider.bearer_token_ref }}
          </dd>
          <dt v-if="config.model_provider.has_inline_api_key">api key</dt>
          <dd v-if="config.model_provider.has_inline_api_key" class="mono">
            inline secret configured
          </dd>
          <dt v-if="config.model_provider.has_inline_bearer_token">bearer token</dt>
          <dd v-if="config.model_provider.has_inline_bearer_token" class="mono">
            inline secret configured
          </dd>
          <dt v-if="config.model_provider.header_keys?.length">header_keys</dt>
          <dd v-if="config.model_provider.header_keys?.length" class="mono">
            {{ config.model_provider.header_keys.join(', ') }}
          </dd>
          <dt v-if="config.model_provider.retry">retry</dt>
          <dd v-if="config.model_provider.retry" class="mono">
            lifecycle={{ config.model_provider.retry.lifecycle_retries ?? '—' }}
            <span v-if="config.model_provider.retry.interval">
              · interval {{ config.model_provider.retry.interval }}
            </span>
          </dd>
        </dl>
      </details>

      <section v-if="hasExecution" class="config-card" data-testid="config-execution">
        <h4>Execution</h4>
        <dl class="config-dl">
          <template v-if="config?.permission">
            <dt>permission</dt>
            <dd class="mono">{{ config.permission }}</dd>
          </template>
          <template v-if="config?.writable_paths?.length">
            <dt>writable_paths</dt>
            <dd class="mono">{{ config.writable_paths.join(', ') }}</dd>
          </template>
          <template v-if="config?.timeout">
            <dt>timeout</dt>
            <dd class="mono">{{ config.timeout }}</dd>
          </template>
          <template v-if="config?.checkpoint_rounds">
            <dt>checkpoint_rounds</dt>
            <dd class="mono">{{ config.checkpoint_rounds }}</dd>
          </template>
          <template v-if="config?.checkpoint_tool_calls">
            <dt>checkpoint_tool_calls</dt>
            <dd class="mono">{{ config.checkpoint_tool_calls }}</dd>
          </template>
          <template v-if="config?.checkpoint_interval">
            <dt>checkpoint_interval</dt>
            <dd class="mono">{{ config.checkpoint_interval }}</dd>
          </template>
          <template v-if="config?.max_protocol_attempts">
            <dt>max_protocol_attempts</dt>
            <dd class="mono">{{ config.max_protocol_attempts }}</dd>
          </template>
          <template v-if="config?.required_arch">
            <dt>required_arch</dt>
            <dd class="mono">{{ config.required_arch }}</dd>
          </template>
          <template v-if="config?.upstream_ref">
            <dt>upstream_ref</dt>
            <dd class="mono">{{ config.upstream_ref }}</dd>
          </template>
          <template v-if="config?.base_sha">
            <dt>base_sha</dt>
            <dd class="mono">{{ config.base_sha }}</dd>
          </template>
          <template v-if="hasRetry">
            <dt>retry</dt>
            <dd class="mono">
              lifecycle={{ config?.retry?.lifecycle_retries ?? '—' }}
              <span v-if="config?.retry?.interval"> · interval {{ config.retry.interval }}</span>
            </dd>
          </template>
        </dl>
      </section>

      <section v-if="hasTools" class="config-card" data-testid="config-tools">
        <h4>Tools &amp; Skills</h4>
        <dl class="config-dl">
          <template v-if="config?.tool_ids?.length">
            <dt>tool_ids</dt>
            <dd class="mono">{{ config.tool_ids.join(', ') }}</dd>
          </template>
          <template v-if="config?.mcp_tool_ids?.length">
            <dt>mcp_tool_ids</dt>
            <dd class="mono">{{ config.mcp_tool_ids.join(', ') }}</dd>
          </template>
          <template v-if="config?.mcp_resource_ids?.length">
            <dt>mcp_resource_ids</dt>
            <dd class="mono">{{ config.mcp_resource_ids.join(', ') }}</dd>
          </template>
          <template v-if="config?.terminate_tool_id">
            <dt>terminate_tool_id</dt>
            <dd class="mono">{{ config.terminate_tool_id }}</dd>
          </template>
          <template v-if="config?.allowed_tools?.length">
            <dt>allowed_tools</dt>
            <dd class="mono">{{ config.allowed_tools.join(', ') }}</dd>
          </template>
          <template v-if="config?.disallowed_tools?.length">
            <dt>disallowed_tools</dt>
            <dd class="mono">{{ config.disallowed_tools.join(', ') }}</dd>
          </template>
          <template v-if="config?.tool_call_quota">
            <dt>tool_call_quota</dt>
            <dd class="mono">{{ quotaLine(config.tool_call_quota) }}</dd>
          </template>
          <template v-if="config?.skills?.length">
            <dt>skills</dt>
            <dd class="mono">{{ config.skills.join(', ') }}</dd>
          </template>
          <template v-if="config?.skill_directories?.length">
            <dt>skill_directories</dt>
            <dd class="mono">{{ config.skill_directories.join(', ') }}</dd>
          </template>
          <template v-if="config?.disabled_skills?.length">
            <dt>disabled_skills</dt>
            <dd class="mono">{{ config.disabled_skills.join(', ') }}</dd>
          </template>
          <template v-if="config?.artifacts?.length">
            <dt>artifacts</dt>
            <dd class="mono">
              {{ config.artifacts.map((a) => (a.type ? `${a.name} (${a.type})` : a.name)).join(', ') }}
            </dd>
          </template>
          <template v-if="config?.imports?.length">
            <dt>imports</dt>
            <dd class="mono">
              {{ config.imports.map((i) => (i.desc ? `${i.name} — ${i.desc}` : i.name)).join(', ') }}
            </dd>
          </template>
        </dl>
      </section>

      <details
        v-if="prompts.length"
        class="config-details"
        data-testid="config-prompts-disclosure"
      >
        <summary>Prompts</summary>
        <div v-for="row in prompts" :key="row.label" class="config-prompt">
          <div class="config-prompt-head">
            <strong>{{ row.label }}</strong>
            <span v-if="row.masked" class="badge masked">Masked (sensitive)</span>
            <span v-if="row.deferred" class="badge deferred">Deferred until upstream completes</span>
          </div>
          <pre v-if="!row.masked && !row.deferred && row.value" class="config-code">{{ row.value }}</pre>
        </div>
      </details>

      <section v-if="showQC" class="config-card" data-testid="inline-qc-session-card">
        <h4>QC &amp; Gatekeepers</h4>
        <div class="config-grid">
          <div>
            <div class="muted">Model</div>
            <code class="mono">{{ qcSession?.model || config?.qc?.model || '—' }}</code>
          </div>
          <div>
            <div class="muted">Profile</div>
            <code class="mono">{{ qcSession?.profile || config?.qc?.profile || '—' }}</code>
          </div>
          <div>
            <div class="muted">Reasoning Effort</div>
            <code class="mono">{{ qcSession?.reasoning_effort || config?.qc?.reasoning_effort || '—' }}</code>
          </div>
          <div>
            <div class="muted">Model Provider</div>
            <code class="mono">{{ qcSession?.model_provider || config?.qc?.model_provider || '—' }}</code>
          </div>
          <div>
            <div class="muted">Harness</div>
            <code class="mono">{{ qcSession?.harness || config?.qc?.harness || '—' }}</code>
          </div>
          <div>
            <div class="muted">Sandbox</div>
            <code class="mono">{{ qcSession?.sandbox || config?.qc?.sandbox || '—' }}</code>
          </div>
          <div v-if="config?.qc?.permission">
            <div class="muted">Permission</div>
            <code class="mono">{{ config.qc.permission }}</code>
          </div>
          <div v-if="qcSession?.max_qc_rounds || config?.qc?.max_qc_rounds">
            <div class="muted">Max QC Rounds</div>
            <span class="badge mono">{{ qcSession?.max_qc_rounds || config?.qc?.max_qc_rounds }}</span>
          </div>
          <div v-if="config?.qc?.max_qc_negotiation_rounds">
            <div class="muted">Max Negotiation Rounds</div>
            <span class="badge mono">{{ config.qc.max_qc_negotiation_rounds }}</span>
          </div>
          <div v-if="config?.qc?.max_gatekeeper_reworks">
            <div class="muted">Max Gatekeeper Reworks</div>
            <span class="badge mono">{{ config.qc.max_gatekeeper_reworks }}</span>
          </div>
          <div v-if="qcSession?.runtime?.session_id">
            <div class="muted">Session ID</div>
            <code class="mono">{{ qcSession.runtime.session_id }}</code>
          </div>
          <div v-if="qcSession?.runtime?.round">
            <div class="muted">Round</div>
            <span class="badge mono">#{{ qcSession.runtime.round }}</span>
          </div>
        </div>
        <div v-if="qcSession?.runtime?.usage" class="config-usage mono" data-testid="qc-session-usage">
          {{ usageLine(qcSession.runtime.usage) }}
        </div>

        <div v-if="config?.qc?.criteria" class="config-subsection">
          <div class="config-prompt-head">
            <strong>Criteria</strong>
            <span v-if="config.qc.criteria_masked" class="badge masked">Masked (sensitive)</span>
            <span v-if="config.qc.criteria_deferred" class="badge deferred">
              Deferred until upstream completes
            </span>
          </div>
          <dl class="config-dl">
            <template v-for="(value, key) in config.qc.criteria" :key="key">
              <dt>{{ key }}</dt>
              <dd class="mono">{{ value }}</dd>
            </template>
          </dl>
        </div>

        <div v-if="config?.qc?.gatekeepers?.length" class="config-subsection">
          <strong>Gatekeepers</strong>
          <div
            v-for="gatekeeper in config.qc.gatekeepers"
            :key="gatekeeper.name"
            class="config-gatekeeper"
            data-testid="config-gatekeeper"
          >
            <div class="mono">{{ gatekeeper.name }}</div>
            <div class="mono muted">{{ (gatekeeper.command ?? []).join(' ') }}</div>
            <div class="mono muted">
              <span v-if="gatekeeper.working_dir">dir {{ gatekeeper.working_dir }} · </span>
              <span v-if="gatekeeper.timeout">timeout {{ gatekeeper.timeout }} · </span>
              <span v-if="gatekeeper.expect_exit_code">exit {{ gatekeeper.expect_exit_code }} · </span>
              <span v-if="gatekeeper.require_clean_worktree">clean worktree</span>
            </div>
          </div>
        </div>
      </section>

      <section v-if="fallbacks.length" class="config-card" data-testid="config-fallbacks">
        <h4>Fallbacks</h4>
        <div
          v-for="fallback in fallbacks"
          :key="fallback.name"
          class="config-fallback"
          data-testid="config-fallback"
        >
          <div class="config-prompt-head">
            <strong class="mono">{{ fallback.name }}</strong>
            <span v-for="trigger in fallback.on ?? []" :key="trigger" class="badge">{{ trigger }}</span>
          </div>
          <div class="mono muted">
            target {{ fallback.target || '—' }} · max reworks {{ fallback.max_reworks ?? '—' }}
            <span v-if="fallback.artifacts?.length"> · {{ fallback.artifacts.join(', ') }}</span>
          </div>
        </div>
      </section>
    </template>

    <details
      ref="hclDisclosure"
      class="config-details config-hcl"
      data-testid="inline-raw-hcl-disclosure"
      @toggle="onToggleHcl"
    >
      <summary>Effective HCL</summary>
      <p v-if="hclLoading" class="muted" data-testid="inline-raw-hcl-loading">Loading HCL…</p>
      <p v-else-if="hclError" class="config-notice" data-testid="inline-raw-hcl-notice">
        {{ hclError }}
      </p>
      <template v-else-if="hclText">
        <div class="config-hcl-toolbar">
          <button type="button" class="inline-tool-btn" data-testid="inline-raw-hcl-copy" @click="copyHcl">
            {{ hclCopied ? 'Copied' : 'Copy HCL' }}
          </button>
        </div>
        <pre class="hcl-code" data-testid="inline-raw-hcl-code">{{ hclText }}</pre>
      </template>
    </details>
  </div>
</template>

<style scoped>
.node-config-tab {
  display: flex;
  flex-direction: column;
  gap: 0.55rem;
  min-width: 0;
}

.config-source-badge {
  align-self: flex-start;
  display: inline-flex;
  padding: 1px 8px;
  border-radius: 999px;
  border: 1px solid var(--border, #1f2937);
  color: var(--text-2, #94a3b8);
  font-size: 0.7rem;
  white-space: nowrap;
}

.config-source-badge.plan {
  border-color: var(--accent, #38bdf8);
  color: var(--accent, #38bdf8);
}

.config-empty {
  margin: 0;
  color: var(--text-2, #94a3b8);
  font-size: 0.78rem;
}

.config-card {
  border: 1px solid var(--border, #1f2937);
  border-radius: 8px;
  padding: 0.5rem 0.6rem;
  min-width: 0;
}

.config-card h4 {
  margin: 0 0 0.4rem;
  font-size: 0.78rem;
}

.config-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 0.35rem 0.6rem;
  font-size: 0.74rem;
}

.config-grid > div {
  min-width: 0;
  overflow: hidden;
}

.config-grid code {
  display: block;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.config-usage {
  margin-top: 0.4rem;
  font-size: 0.72rem;
  color: var(--text-2, #94a3b8);
}

.config-details {
  border: 1px solid var(--border, #1f2937);
  border-radius: 8px;
  padding: 0.35rem 0.5rem;
  min-width: 0;
}

.config-details > summary {
  cursor: pointer;
  font-size: 0.76rem;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.config-dl {
  display: grid;
  grid-template-columns: minmax(72px, max-content) minmax(0, 1fr);
  gap: 0.2rem 0.5rem;
  margin: 0.45rem 0 0;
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

.mono {
  font-family: var(--mono, ui-monospace, SFMono-Regular, Menlo, monospace);
}

.muted {
  color: var(--text-2, #94a3b8);
}

.badge {
  display: inline-flex;
  padding: 0 6px;
  border-radius: 999px;
  border: 1px solid var(--border, #1f2937);
  font-size: 0.66rem;
  white-space: nowrap;
}

.badge.masked {
  border-color: var(--amber, #f59e0b);
  color: var(--amber, #f59e0b);
}

.badge.deferred {
  border-color: var(--accent, #38bdf8);
  color: var(--accent, #38bdf8);
}

.config-code {
  margin: 0.4rem 0 0;
  padding: 0.4rem 0.5rem;
  border-radius: 6px;
  background: #0d1524;
  font-family: var(--mono, ui-monospace, SFMono-Regular, Menlo, monospace);
  font-size: 0.7rem;
  white-space: pre-wrap;
  word-break: break-word;
  max-height: 220px;
  overflow: auto;
}

.config-prompt + .config-prompt {
  margin-top: 0.5rem;
}

.config-prompt-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.35rem;
  font-size: 0.74rem;
}

.config-subsection {
  margin-top: 0.5rem;
  font-size: 0.74rem;
}

.config-gatekeeper,
.config-fallback {
  margin-top: 0.35rem;
  font-size: 0.72rem;
}

.config-notice {
  margin: 0.45rem 0 0;
  color: var(--text-2, #94a3b8);
  font-size: 0.74rem;
}

.config-hcl-toolbar {
  display: flex;
  justify-content: flex-end;
  margin-top: 0.4rem;
}

.inline-tool-btn {
  font-size: 0.68rem;
  padding: 0.12rem 0.42rem;
  border-radius: 5px;
  background: #16233a;
  border: 1px solid #263449;
  color: #cbd5f5;
}

.hcl-code {
  margin: 0.4rem 0 0;
  padding: 0.4rem 0.5rem;
  border-radius: 6px;
  background: #0d1524;
  font-family: var(--mono, ui-monospace, SFMono-Regular, Menlo, monospace);
  font-size: 0.7rem;
  white-space: pre-wrap;
  word-break: break-word;
  max-height: 240px;
  overflow: auto;
}
</style>
