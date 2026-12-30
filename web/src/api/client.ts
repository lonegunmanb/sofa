import type {
  BoardConversationResponse,
  BoardMessagePayload,
  BoardMessageResponse,
  ConfigScope,
  DecisionCard,
  DecisionCardStatus,
  DecisionCategory,
  DeleteRunResponse,
  DivergeRunRequest,
  DivergeRunResponse,
  EnvEntry,
  ForceSucceedNodeOptions,
  ForceSucceedNodeResponse,
  ForkRunPayload,
  ForkRunResponse,
  GrantNodeWritablePathsPayload,
  GrantNodeWritablePathsResponse,
  LogEvent,
  NodeDetailResponse,
  NodeHCLResponse,
  RespondDecisionPayload,
  RespondDecisionResponse,
  ResumeNodeOptions,
  ResumeNodeResponse,
  RunDetailResponse,
  RunStatus,
  RunSummary,
  RunVariablesResponse,
  SecretMeta,
  SystemPauseState,
  VarEntryView,
  VarScope,
  VarUpsertEntry,
  WSEvent,
  WorkerTaintsResponse,
  WorkersResponse
} from './types'

const TOKEN_STORAGE_KEY = 'sofa_api_token'

export class ApiError extends Error {
  status: number
  /** JSON-parsed error body when the response carried one. Undefined for non-JSON bodies. */
  payload?: unknown
  constructor(status: number, message: string, payload?: unknown) {
    super(message)
    this.status = status
    this.payload = payload
  }
}

export function getApiToken(): string {
  try {
    return window.sessionStorage.getItem(TOKEN_STORAGE_KEY) ?? ''
  } catch {
    return ''
  }
}

export function setApiToken(token: string): void {
  const trimmed = token.trim()
  if (!trimmed) {
    clearApiToken()
    return
  }
  window.sessionStorage.setItem(TOKEN_STORAGE_KEY, trimmed)
}

export function clearApiToken(): void {
  window.sessionStorage.removeItem(TOKEN_STORAGE_KEY)
}

export function base64UrlEncode(input: string): string {
  const bytes = new TextEncoder().encode(input)
  let binary = ''
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i])
  }
  return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '')
}

export async function apiRequest(path: string, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers ?? {})
  const token = getApiToken()
  if (token) {
    headers.set('Authorization', `Bearer ${token}`)
  }
  if (init.body && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json')
  }
  const resp = await fetch(path, {
    ...init,
    headers
  })
  if (!resp.ok) {
    let msg = `HTTP ${resp.status}`
    let payload: unknown
    try {
      const parsed = (await resp.json()) as { error?: string }
      payload = parsed
      if (parsed?.error) {
        msg = parsed.error
      }
    } catch {
      // ignore parse failure — the body simply is not JSON
    }
    throw new ApiError(resp.status, msg, payload)
  }
  return resp
}

async function apiJSON<T>(path: string, init: RequestInit = {}): Promise<T> {
  const resp = await apiRequest(path, init)
  return (await resp.json()) as T
}

export async function listRuns(params?: {
  namespace?: string
  status?: RunStatus | ''
}): Promise<RunSummary[]> {
  const q = new URLSearchParams()
  if (params?.namespace?.trim()) {
    q.set('namespace', params.namespace.trim())
  }
  if (params?.status) {
    q.set('status', params.status)
  }
  const qs = q.toString()
  const data = await apiJSON<{ runs: RunSummary[] }>(`/api/v1/runs${qs ? `?${qs}` : ''}`)
  return data.runs ?? []
}

export async function getRun(runId: string, revealSensitive = false): Promise<RunDetailResponse> {
  const q = revealSensitive ? '?reveal_sensitive=true' : ''
  return apiJSON<RunDetailResponse>(`/api/v1/runs/${encodeURIComponent(runId)}${q}`)
}

/** Cooperative pause by default; `immediate` upgrades it to a forced termination. */
export async function pauseRun(
  runId: string,
  options?: { graceSeconds?: number; immediate?: boolean }
): Promise<void> {
  const body: Record<string, number | boolean> = {}
  if (options?.graceSeconds !== undefined) {
    body.grace_seconds = options.graceSeconds
  }
  if (options?.immediate !== undefined) {
    body.immediate = options.immediate
  }
  await apiJSON(`/api/v1/runs/${encodeURIComponent(runId)}/pause`, {
    method: 'POST',
    body: JSON.stringify(body)
  })
}

export async function getSystemPause(): Promise<SystemPauseState> {
  return apiJSON<SystemPauseState>('/api/v1/system/pause')
}

/** Global brake: cooperatively pauses every non-manual active run and freezes scheduling. */
export async function systemPause(options?: {
  graceSeconds?: number
  immediate?: boolean
  reason?: string
}): Promise<SystemPauseState> {
  const body: Record<string, number | boolean | string> = {}
  if (options?.graceSeconds !== undefined) {
    body.grace_seconds = options.graceSeconds
  }
  if (options?.immediate !== undefined) {
    body.immediate = options.immediate
  }
  if (options?.reason?.trim()) {
    body.reason = options.reason.trim()
  }
  return apiJSON<SystemPauseState>('/api/v1/system/pause', {
    method: 'POST',
    body: JSON.stringify(body)
  })
}

/** Resumes only globally paused runs; individually manually paused runs stay paused. */
export async function systemResume(): Promise<SystemPauseState> {
  return apiJSON<SystemPauseState>('/api/v1/system/resume', { method: 'POST' })
}

/**
 * Emergency Stop: immediately force-kills all worker workloads harness-first without checkpointing
 * and latches a durable global E-Stop lock until explicit `systemResume()`.
 */
export async function systemEmergencyStop(reason?: string): Promise<SystemPauseState> {
  const body: Record<string, string> = {}
  if (reason?.trim()) {
    body.reason = reason.trim()
  }
  return apiJSON<SystemPauseState>('/api/v1/system/emergency-stop', {
    method: 'POST',
    body: JSON.stringify(body)
  })
}

/** `queued` means the run is still `PAUSING` and will resume once it settles. */
export async function resumeRun(runId: string): Promise<{ queued: boolean }> {
  const resp = await apiJSON<{ queued?: boolean }>(
    `/api/v1/runs/${encodeURIComponent(runId)}/resume`,
    { method: 'POST' }
  )
  return { queued: resp?.queued === true }
}

/**
 * Async delete: marks the run `DELETING` and returns immediately while branch/blob cleanup keeps
 * running in the background (same contract as `sofa delete --no-wait` and the MCP `no_wait` flag).
 * The synchronous form blocks for the whole cleanup and is what made the UI look frozen.
 */
export async function deleteRun(runId: string): Promise<DeleteRunResponse> {
  return apiJSON<DeleteRunResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}?no_wait=true`,
    { method: 'DELETE' }
  )
}

/** Fetch the HCL that produced one node. Rejects with `ApiError(404)` when the node has no
 * persisted HCL, which callers must treat as a graceful "editor unavailable" state. */
export async function listWorkers(includeDead = false): Promise<WorkersResponse> {
  const q = includeDead ? '?include_dead=true' : ''
  const data = await apiJSON<Partial<WorkersResponse>>(`/api/v1/workers${q}`)
  return {
    workers: data?.workers ?? [],
    pending_queue_depth: data?.pending_queue_depth ?? 0,
    pending_claims: data?.pending_claims ?? [],
    active_drain: data?.active_drain
  }
}

/** Add and/or remove taints atomically on one worker. An empty patch is a server-side no-op. */
export async function patchWorkerTaints(
  processId: string,
  patch: { add?: string[]; remove?: string[] }
): Promise<WorkerTaintsResponse> {
  return apiJSON<WorkerTaintsResponse>(
    `/api/v1/workers/${encodeURIComponent(processId)}/taints`,
    {
      method: 'PATCH',
      body: JSON.stringify(patch)
    }
  )
}

/** Replace the whole taint set; `[]` clears every taint on the worker. */
export async function putWorkerTaints(
  processId: string,
  taints: string[]
): Promise<WorkerTaintsResponse> {
  return apiJSON<WorkerTaintsResponse>(
    `/api/v1/workers/${encodeURIComponent(processId)}/taints`,
    {
      method: 'PUT',
      body: JSON.stringify({ taints })
    }
  )
}

export async function getNodeHCL(
  runId: string,
  nodeAddr: string,
  signal?: AbortSignal
): Promise<NodeHCLResponse> {
  return apiJSON<NodeHCLResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}/hcl`,
    { signal }
  )
}

/** Create a diverged run from one node of `runId`. A `422` rejects with `ApiError` whose
 * `payload` carries the `diagnostics` array used for inline editor highlighting. */
export async function divergeNode(
  runId: string,
  nodeAddr: string,
  body: DivergeRunRequest
): Promise<DivergeRunResponse> {
  return apiJSON<DivergeRunResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}/diverge`,
    {
      method: 'POST',
      body: JSON.stringify(body)
    }
  )
}

/**
 * `projection: 'board'` asks for the conversation/card view only. That projection never reads the
 * current epoch's log archive, so refreshing a board on every streamed frame stays cheap.
 */
export async function getNode(
  runId: string,
  nodeAddr: string,
  opts: { projection?: 'board' } = {}
): Promise<NodeDetailResponse> {
  const q = new URLSearchParams()
  if (opts.projection) q.set('projection', opts.projection)
  const qs = q.toString()
  return apiJSON<NodeDetailResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}${qs ? `?${qs}` : ''}`
  )
}

/** Issue #167: persist a temporary writable_paths grant for a node (ad-hoc or decision approval). */
export async function grantNodeWritablePaths(
  runId: string,
  nodeAddr: string,
  payload: GrantNodeWritablePathsPayload
): Promise<GrantNodeWritablePathsResponse> {
  return apiJSON<GrantNodeWritablePathsResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}/writable-paths`,
    {
      method: 'POST',
      body: JSON.stringify(payload)
    }
  )
}

export async function getNodeLogs(
  runId: string,
  nodeAddr: string,
  opts: { epoch?: number; tailLines?: number } = {}
): Promise<LogEvent[]> {
  const q = new URLSearchParams()
  if (opts.epoch && opts.epoch > 0) {
    q.set('epoch', String(opts.epoch))
  }
  if (opts.tailLines && opts.tailLines > 0) {
    q.set('tail_lines', String(opts.tailLines))
  }
  const qs = q.toString()
  try {
    const resp = await apiRequest(
      `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}/logs${qs ? `?${qs}` : ''}`
    )
    return parseNDJSON(await resp.text())
  } catch (err) {
    if (err instanceof ApiError && err.status === 404) {
      return []
    }
    throw err
  }
}

export function parseNDJSON(raw: string): LogEvent[] {
  const events: LogEvent[] = []
  for (const line of raw.split('\n')) {
    const trimmed = line.trim()
    if (!trimmed) continue
    try {
      events.push(JSON.parse(trimmed) as LogEvent)
    } catch {
      // skip malformed line
    }
  }
  return events
}

export async function rerunNode(
  runId: string,
  nodeAddr: string,
  opts: { reason?: string; clearConversation?: boolean } = {}
): Promise<void> {
  const body: { reason?: string; clear_conversation?: boolean } = {}
  if (opts.reason) body.reason = opts.reason
  if (opts.clearConversation) body.clear_conversation = true
  await apiJSON(
    `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}/rerun`,
    {
      method: 'POST',
      body: JSON.stringify(body)
    }
  )
}

export async function resumeNode(
  runId: string,
  nodeAddr: string,
  opts: ResumeNodeOptions = {}
): Promise<ResumeNodeResponse> {
  const body: Record<string, unknown> = {}
  if (opts.resetQcRounds !== undefined) body.reset_qc_rounds = opts.resetQcRounds
  if (opts.extraQcRounds !== undefined && opts.extraQcRounds > 0) {
    body.extra_qc_rounds = opts.extraQcRounds
  }
  if (opts.message && opts.message.trim() !== '') body.message = opts.message.trim()
  return apiJSON<ResumeNodeResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}/resume`,
    {
      method: 'POST',
      body: JSON.stringify(body)
    }
  )
}

export async function forceSucceedNode(
  runId: string,
  nodeAddr: string,
  opts: ForceSucceedNodeOptions
): Promise<ForceSucceedNodeResponse> {
  const body: Record<string, unknown> = { reason: opts.reason.trim() }
  if (opts.allowUnverifiedGatekeeper === true) body.allow_unverified_gatekeeper = true
  if (opts.expectedCheckpointSha) body.expected_checkpoint_sha = opts.expectedCheckpointSha
  return apiJSON<ForceSucceedNodeResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}/force-succeed`,
    {
      method: 'POST',
      body: JSON.stringify(body)
    }
  )
}

export async function getNodeMessages(
  runId: string,
  nodeAddr: string
): Promise<BoardConversationResponse> {
  const data = await apiJSON<BoardConversationResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}/messages`
  )
  return {
    conversation: data.conversation ?? [],
    pending_unreplied_human_count: data.pending_unreplied_human_count ?? 0
  }
}

export async function postBoardMessage(
  runId: string,
  nodeAddr: string,
  message: string,
  waitForConfirmation = false,
  target: string = 'worker'
): Promise<BoardMessageResponse> {
  const payload: BoardMessagePayload = {
    message,
    wait_for_confirmation: waitForConfirmation
  }
  // `worker` is the server-side default, so a plain Worker interjection keeps the pre-target wire
  // body and only an explicit QC / both delivery names its role.
  const normalizedTarget = (target || 'worker').trim().toLowerCase()
  if (normalizedTarget && normalizedTarget !== 'worker') {
    payload.target = normalizedTarget
  }
  return apiJSON<BoardMessageResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}/messages`,
    {
      method: 'POST',
      body: JSON.stringify(payload)
    }
  )
}

/** Backwards-compatible alias of {@link postBoardMessage} on the legacy `diary-messages` route. */
export async function postDiaryMessage(
  runId: string,
  nodeAddr: string,
  message: string,
  waitForConfirmation: boolean
): Promise<void> {
  await apiJSON(
    `/api/v1/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeAddr)}/diary-messages`,
    {
      method: 'POST',
      body: JSON.stringify({
        message,
        wait_for_confirmation: waitForConfirmation
      })
    }
  )
}

export async function mintPreviewUrl(runId: string, artifactId: string): Promise<string> {
  const data = await apiJSON<{ ticket?: string; preview_url?: string }>(
    `/api/v1/runs/${encodeURIComponent(runId)}/artifacts/${encodeURIComponent(artifactId)}/preview-ticket`,
    { method: 'POST' }
  )
  if (data.preview_url) {
    return data.preview_url
  }
  if (!data.ticket) {
    throw new Error('Server did not return a preview ticket')
  }
  return `/api/v1/runs/${encodeURIComponent(runId)}/artifacts/${encodeURIComponent(artifactId)}/content?ticket=${encodeURIComponent(data.ticket)}`
}

export async function listDecisions(params?: {
  run_id?: string
  status?: DecisionCardStatus | ''
  namespace?: string
  category?: DecisionCategory | ''
  tag?: string
  priority?: string
  /** Strip `widget_html` from the list payload; the preview loads through a ticket instead. */
  excludeWidgets?: boolean
}): Promise<DecisionCard[]> {
  const q = new URLSearchParams()
  if (params?.run_id?.trim()) {
    q.set('run_id', params.run_id.trim())
  }
  if (params?.status) {
    q.set('status', params.status)
  }
  if (params?.namespace?.trim()) {
    q.set('namespace', params.namespace.trim())
  }
  if (params?.category) {
    q.set('category', params.category)
  }
  if (params?.tag?.trim()) {
    q.set('tag', params.tag.trim())
  }
  if (params?.priority?.trim()) {
    q.set('priority', params.priority.trim())
  }
  if (params?.excludeWidgets) {
    q.set('exclude_widgets', 'true')
  }
  const qs = q.toString()
  const data = await apiJSON<{ decisions: DecisionCard[] }>(
    `/api/v1/decisions${qs ? `?${qs}` : ''}`
  )
  return data.decisions ?? []
}

/** Response of the short-lived decision-widget ticket mint (`080b`). */
export interface DecisionWidgetTicket {
  ticket: string
  expires_at: string
}

/**
 * O(1) single-card deep link. The `run`/`node` aliases are exactly what
 * `handleGetDecision` accepts, and they let the server skip the full run sweep.
 */
export async function getDecision(
  id: string,
  opts: { runId?: string; nodeAddr?: string } = {}
): Promise<DecisionCard> {
  const q = new URLSearchParams()
  if (opts.runId?.trim()) {
    q.set('run', opts.runId.trim())
  }
  if (opts.nodeAddr?.trim()) {
    q.set('node', opts.nodeAddr.trim())
  }
  const qs = q.toString()
  return apiJSON<DecisionCard>(
    `/api/v1/decisions/${encodeURIComponent(id)}${qs ? `?${qs}` : ''}`
  )
}

/** Mint a ticket scoped to exactly `(run_id, card_id)` for the ticketed widget content route. */
export async function mintDecisionWidgetTicket(
  runId: string,
  cardId: string,
  nodeAddr?: string
): Promise<DecisionWidgetTicket> {
  const q = new URLSearchParams()
  if (nodeAddr?.trim()) {
    q.set('node_addr', nodeAddr.trim())
  }
  const qs = q.toString()
  return apiJSON<DecisionWidgetTicket>(
    `/api/v1/runs/${encodeURIComponent(runId)}/decisions/${encodeURIComponent(cardId)}/widget-ticket${
      qs ? `?${qs}` : ''
    }`,
    { method: 'POST' }
  )
}

/** Relative content URL for the sandboxed iframe; never hard-codes a host. */
export function buildDecisionWidgetUrl(runId: string, cardId: string, ticket?: string): string {
  const base = `/api/v1/runs/${encodeURIComponent(runId)}/decisions/${encodeURIComponent(cardId)}/widget`
  return ticket ? `${base}?ticket=${encodeURIComponent(ticket)}` : base
}

/**
 * Badge-only decision counter. The primary call asks the server to aggregate
 * (`count_only=true`) so no card payload — and never a `widget_html` blob — is transferred just to
 * render a number. A deployment that predates `count_only` is served by one compatibility call that
 * omits widgets instead of downloading them.
 */
export async function getPendingDecisionCount(): Promise<number> {
  let counted: number | null = null
  let primaryError: unknown = null
  try {
    const data = await apiJSON<{ count?: unknown; decisions?: unknown }>(
      '/api/v1/decisions?status=PENDING&count_only=true'
    )
    const count = Number(data?.count)
    if (data?.count !== undefined && Number.isFinite(count)) {
      counted = count
    } else if (Array.isArray(data?.decisions)) {
      // Older servers ignore `count_only` but still answer the filtered list.
      counted = data.decisions.length
    }
  } catch (err) {
    primaryError = err
  }
  if (counted !== null) return counted
  if (primaryError instanceof ApiError && (primaryError.status === 401 || primaryError.status === 403)) {
    throw primaryError
  }
  const fallback = await apiJSON<{ decisions?: unknown }>(
    '/api/v1/decisions?status=PENDING&exclude_widgets=true'
  )
  return Array.isArray(fallback?.decisions) ? fallback.decisions.length : 0
}

export async function respondDecision(
  cardId: string,
  payload: RespondDecisionPayload
): Promise<RespondDecisionResponse> {
  return apiJSON<RespondDecisionResponse>(
    `/api/v1/decisions/${encodeURIComponent(cardId)}/respond`,
    {
      method: 'POST',
      body: JSON.stringify(payload)
    }
  )
}

function buildScopeQuery(scope: ConfigScope, namespace?: string): string {
  const q = new URLSearchParams()
  q.set('scope', scope)
  if (scope === 'namespace') {
    q.set('namespace', namespace?.trim() || 'default')
  }
  return q.toString()
}

export async function listEnvs(scope: ConfigScope, namespace?: string): Promise<EnvEntry[]> {
  const data = await apiJSON<{ envs: EnvEntry[] }>(
    `/api/v1/envs?${buildScopeQuery(scope, namespace)}`
  )
  return data.envs ?? []
}

export async function upsertEnv(
  scope: ConfigScope,
  namespace: string | undefined,
  name: string,
  value: string
): Promise<void> {
  await apiJSON('/api/v1/envs', {
    method: 'PUT',
    body: JSON.stringify({
      scope,
      namespace: scope === 'namespace' ? namespace?.trim() || 'default' : undefined,
      name,
      value
    })
  })
}

export async function deleteEnv(
  scope: ConfigScope,
  namespace: string | undefined,
  name: string
): Promise<void> {
  await apiJSON(`/api/v1/envs/${encodeURIComponent(name)}?${buildScopeQuery(scope, namespace)}`, {
    method: 'DELETE'
  })
}

export async function listSecrets(scope: ConfigScope, namespace?: string): Promise<SecretMeta[]> {
  const data = await apiJSON<{ secrets: SecretMeta[] }>(
    `/api/v1/secrets?${buildScopeQuery(scope, namespace)}`
  )
  return data.secrets ?? []
}

export async function upsertSecret(
  scope: ConfigScope,
  namespace: string | undefined,
  name: string,
  value: string
): Promise<void> {
  await apiJSON('/api/v1/secrets', {
    method: 'PUT',
    body: JSON.stringify({
      scope,
      namespace: scope === 'namespace' ? namespace?.trim() || 'default' : undefined,
      name,
      value
    })
  })
}

export async function deleteSecret(
  scope: ConfigScope,
  namespace: string | undefined,
  name: string
): Promise<void> {
  await apiJSON(
    `/api/v1/secrets/${encodeURIComponent(name)}?${buildScopeQuery(scope, namespace)}`,
    { method: 'DELETE' }
  )
}

export async function getRunVars(runId: string): Promise<RunVariablesResponse> {
  const data = await apiJSON<RunVariablesResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/vars`
  )
  return { run_id: data.run_id, namespace: data.namespace, vars: data.vars ?? [] }
}

function buildVarsScopeQuery(scope: VarScope, opts?: { namespace?: string; runId?: string }): string {
  const q = new URLSearchParams()
  q.set('scope', scope)
  if (scope === 'namespace') {
    q.set('namespace', opts?.namespace?.trim() || 'default')
  }
  if (scope === 'run' || opts?.runId?.trim()) {
    q.set('run_id', opts?.runId?.trim() || '')
  }
  return q.toString()
}

export async function listVars(
  scope: VarScope,
  opts: { namespace?: string; runId?: string } = {}
): Promise<VarEntryView[]> {
  const data = await apiJSON<{ vars?: VarEntryView[] }>(
    `/api/v1/vars?${buildVarsScopeQuery(scope, opts)}`
  )
  return data.vars ?? []
}

export async function upsertVars(
  scope: VarScope,
  entries: VarUpsertEntry[],
  opts: { namespace?: string; runId?: string } = {}
): Promise<void> {
  const body: {
    scope: VarScope
    namespace?: string
    run_id?: string
    entries: VarUpsertEntry[]
  } = { scope, entries }
  if (scope === 'namespace') {
    body.namespace = opts.namespace?.trim() || 'default'
  }
  if (scope === 'run' && opts.runId?.trim()) {
    body.run_id = opts.runId.trim()
  }
  await apiJSON('/api/v1/vars', {
    method: 'PUT',
    body: JSON.stringify(body)
  })
}

export async function deleteVar(
  name: string,
  scope: VarScope,
  opts: { namespace?: string; runId?: string } = {}
): Promise<void> {
  await apiJSON(`/api/v1/vars/${encodeURIComponent(name)}?${buildVarsScopeQuery(scope, opts)}`, {
    method: 'DELETE'
  })
}

export async function forkRun(runId: string, payload: ForkRunPayload): Promise<ForkRunResponse> {
  return apiJSON<ForkRunResponse>(`/api/v1/runs/${encodeURIComponent(runId)}/fork`, {
    method: 'POST',
    body: JSON.stringify(payload)
  })
}

export interface WSConnectionHandle {
  close: () => void
}

export function buildWSProtocols(token: string): string[] {
  const trimmed = token.trim()
  if (!trimmed) {
    return ['sofa.v1']
  }
  return ['sofa.v1', `sofa.bearer.${base64UrlEncode(trimmed)}`]
}

export type WSStatus = 'connecting' | 'open' | 'closed' | 'error'

export interface WSCallbacks {
  onEvent: (event: WSEvent) => void
  onStatusChange?: (status: WSStatus) => void
}

export interface ConnectWSOptions {
  /**
   * Server-side topic allow-list (`?topics=a,b`). Omitted keeps the legacy all-topic socket, which
   * is what a run workspace needs for its `sofa-events` log deltas.
   */
  topics?: string[]
  /** Defaults to `true`; an explicit `close()` always wins over this flag. */
  autoReconnect?: boolean
  /**
   * Connection lifecycle callback for callers that pass a plain event handler as the second
   * argument. Ignored when the callbacks object already supplies `onStatusChange`.
   */
  onStatusChange?: (status: WSStatus) => void
}

const WS_RECONNECT_BACKOFF_MS = [500, 1000, 2000, 5000] as const

export function buildWSUrl(runId: string | undefined, topics?: string[]): string {
  const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
  const host = window.location.host || '127.0.0.1:8080'
  const params: string[] = []
  if (runId) {
    params.push(`run_id=${encodeURIComponent(runId)}`)
  }
  const wanted = (topics ?? []).map((topic) => topic.trim()).filter(Boolean)
  if (wanted.length) {
    // Commas are percent-encoded so a topic name can never smuggle in a second topic.
    params.push(`topics=${encodeURIComponent(wanted.join(','))}`)
  }
  return `${proto}//${host}/api/v1/ws${params.length ? `?${params.join('&')}` : ''}`
}

export function connectWS(
  runId: string | undefined,
  handler: WSCallbacks | ((event: WSEvent) => void),
  opts: ConnectWSOptions = {}
): WSConnectionHandle {
  const callbacks: WSCallbacks = typeof handler === 'function' ? { onEvent: handler } : handler
  const notifyStatus = callbacks.onStatusChange ?? opts.onStatusChange
  const autoReconnect = opts.autoReconnect !== false
  let attempts = 0
  let closedByUser = false
  let retryTimer: ReturnType<typeof setTimeout> | null = null
  let socket: WebSocket | null = null

  function clearRetryTimer() {
    if (retryTimer === null) return
    clearTimeout(retryTimer)
    retryTimer = null
  }

  function scheduleReconnect() {
    if (closedByUser || !autoReconnect) return
    clearRetryTimer()
    const delay = WS_RECONNECT_BACKOFF_MS[Math.min(attempts, WS_RECONNECT_BACKOFF_MS.length - 1)]
    attempts += 1
    retryTimer = setTimeout(() => {
      retryTimer = null
      if (closedByUser) return
      open()
    }, delay)
  }

  function open() {
    notifyStatus?.('connecting')
    const ws = new WebSocket(buildWSUrl(runId, opts.topics), buildWSProtocols(getApiToken()))
    socket = ws
    ws.onopen = () => {
      attempts = 0
      notifyStatus?.('open')
    }
    // A failed handshake always ends in `close`, so only that handler arms the retry timer.
    ws.onerror = () => {
      notifyStatus?.('error')
    }
    ws.onclose = () => {
      if (socket === ws) socket = null
      notifyStatus?.('closed')
      scheduleReconnect()
    }
    ws.onmessage = (msg: MessageEvent) => {
      try {
        callbacks.onEvent(JSON.parse(String(msg.data)) as WSEvent)
      } catch {
        // ignore non-JSON frame
      }
    }
  }

  open()

  return {
    close: () => {
      closedByUser = true
      clearRetryTimer()
      const ws = socket
      socket = null
      if (!ws) return
      ws.onopen = null
      ws.onclose = null
      ws.onerror = null
      ws.onmessage = null
      try {
        ws.close()
      } catch {
        // ignore close error
      }
    }
  }
}
