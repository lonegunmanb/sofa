import type {
  AnswerDecisionRequest, AnswerDecisionResponse, ApiErrorPayload, CancelTaskRequest, CancelTaskResp,
  CatalogResponse, EventPage, GetTaskResp, ListDecisionsResponse, ListRunsResponse, ListTaskEventsResp,
  PauseTaskRequest, PauseTaskResp, ResumeTaskRequest, ResumeTaskResp, RunSummary, RunTopologyResponse,
  UpdateWorkerTaintsRequest, WorkersResponse, WorkerTaintsResponse,
} from './types'

export interface RunFilter {
  namespace?: string; service?: string; run_kind?: string; status?: string; limit?: number
}

export interface CatalogFilter { service?: string; executor?: string }

export interface DecisionFilter {
  owner_namespace?: string; owner_kind?: string; owner_id?: string; owner_sub_id?: string
  task_id?: string; status?: string
}

export interface EventFilter {
  after_cursor?: number; limit?: number; namespace?: string; service?: string; owner_kind?: string
  owner_id?: string; run_id?: string; task_id?: string; types?: string[]
}

export class ApiError extends Error {
  readonly code: string

  constructor(readonly status: number, readonly payload: ApiErrorPayload) {
    super(payload.message)
    this.name = 'ApiError'
    this.code = payload.code
  }
}

const TOKEN_KEY = 'nib_api_token'
const unauthorizedListeners = new Set<() => void>()

export function getApiToken(): string {
  return window.sessionStorage.getItem(TOKEN_KEY) ?? ''
}

export function setApiToken(token: string): void {
  if (token === '') {
    clearApiToken()
    return
  }
  window.sessionStorage.setItem(TOKEN_KEY, token)
}

export function clearApiToken(): void {
  window.sessionStorage.removeItem(TOKEN_KEY)
}

export function onUnauthorized(listener: () => void): () => void {
  unauthorizedListeners.add(listener)
  let subscribed = true
  return () => {
    if (!subscribed) return
    subscribed = false
    unauthorizedListeners.delete(listener)
  }
}

function notifyUnauthorized(): void {
  for (const listener of [...unauthorizedListeners]) {
    try {
      listener()
    } catch {
      // Listener failures must never replace the HTTP error.
    }
  }
}

function fallbackCode(status: number): string {
  if (status === 401) return 'UNAUTHORIZED'
  if (status === 403) return 'FORBIDDEN'
  if (status === 404) return 'NOT_FOUND'
  return 'HTTP_ERROR'
}

export async function parseApiError(response: Response): Promise<ApiError> {
  if (response.status === 401) notifyUnauthorized()
  let text = ''
  try {
    text = (await response.text()).trim()
  } catch {
    text = ''
  }
  let payload: ApiErrorPayload = {
    code: fallbackCode(response.status),
    message: text || response.statusText || `HTTP ${response.status}`,
  }
  if (text !== '') {
    try {
      const decoded: unknown = JSON.parse(text)
      if (decoded !== null && typeof decoded === 'object') {
        const record = decoded as Record<string, unknown>
        const code = typeof record.code === 'string' && record.code !== '' ? record.code : payload.code
        const message = typeof record.message === 'string' && record.message !== '' ? record.message : payload.message
        payload = { code, message }
      }
    } catch {
      // Preserve the plain-text fallback when the body is not JSON.
    }
  }
  return new ApiError(response.status, payload)
}

type QueryValue = string | number | boolean | null | undefined

function queryString(entries: Array<[string, QueryValue]>): string {
  const params = new URLSearchParams()
  for (const [key, value] of entries) {
    if (value === undefined || value === null || value === '') continue
    params.set(key, String(value))
  }
  const query = params.toString()
  return query === '' ? '' : `?${query}`
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers)
  const token = getApiToken()
  if (token !== '') headers.set('Authorization', `Bearer ${token}`)
  if (init.body !== undefined && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json')
  }
  const response = await fetch(path, { ...init, headers })
  if (!response.ok) throw await parseApiError(response)
  return (await response.json()) as T
}

async function postJSON<T>(path: string, body?: unknown): Promise<T> {
  if (body === undefined) return request<T>(path, { method: 'POST' })
  return request<T>(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })
}

const enc = encodeURIComponent

export async function listRuns(filter: RunFilter = {}): Promise<ListRunsResponse> {
  const query = queryString([
    ['namespace', filter.namespace],
    ['service', filter.service],
    ['run_kind', filter.run_kind],
    ['status', filter.status],
    ['limit', filter.limit],
  ])
  return request<ListRunsResponse>(`/api/v1/runs${query}`)
}

export async function getRun(runId: string): Promise<RunSummary> {
  return request<RunSummary>(`/api/v1/runs/${enc(runId)}`)
}

export async function getRunTopology(runId: string): Promise<RunTopologyResponse> {
  return request<RunTopologyResponse>(`/api/v1/runs/${enc(runId)}/topology`)
}

export async function getCatalog(filter: CatalogFilter = {}): Promise<CatalogResponse> {
  const query = queryString([
    ['service', filter.service],
    ['executor', filter.executor],
  ])
  return request<CatalogResponse>(`/api/v1/catalog${query}`)
}

export async function listWorkers(opts: { include_dead?: boolean } = {}): Promise<WorkersResponse> {
  const query = queryString([['include_dead', opts.include_dead === true ? 'true' : undefined]])
  return request<WorkersResponse>(`/api/v1/workers${query}`)
}

export async function updateWorkerTaints(
  processId: string, req: UpdateWorkerTaintsRequest, method: 'PUT' | 'PATCH' = 'PUT',
): Promise<WorkerTaintsResponse> {
  return request<WorkerTaintsResponse>(`/api/v1/workers/${enc(processId)}/taints`, {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  })
}

export async function getTask(taskId: string, opts: { generation?: number } = {}): Promise<GetTaskResp> {
  const query = queryString([['generation', opts.generation]])
  return request<GetTaskResp>(`/api/v1/tasks/${enc(taskId)}${query}`)
}

export async function listTaskEvents(
  taskId: string, opts: { generation?: number; tail_lines?: number } = {},
): Promise<ListTaskEventsResp> {
  const query = queryString([
    ['generation', opts.generation],
    ['tail_lines', opts.tail_lines],
  ])
  return request<ListTaskEventsResp>(`/api/v1/tasks/${enc(taskId)}/events${query}`)
}

export async function pauseTask(taskId: string, req?: PauseTaskRequest): Promise<PauseTaskResp> {
  return postJSON<PauseTaskResp>(`/api/v1/tasks/${enc(taskId)}/pause`, req)
}

export async function resumeTask(taskId: string, req?: ResumeTaskRequest): Promise<ResumeTaskResp> {
  return postJSON<ResumeTaskResp>(`/api/v1/tasks/${enc(taskId)}/resume`, req)
}

export async function cancelTask(taskId: string, req?: CancelTaskRequest): Promise<CancelTaskResp> {
  return postJSON<CancelTaskResp>(`/api/v1/tasks/${enc(taskId)}/cancel`, req)
}

export async function listDecisions(filter: DecisionFilter = {}): Promise<ListDecisionsResponse> {
  const query = queryString([
    ['owner_namespace', filter.owner_namespace],
    ['owner_kind', filter.owner_kind],
    ['owner_id', filter.owner_id],
    ['owner_sub_id', filter.owner_sub_id],
    ['task_id', filter.task_id],
    ['status', filter.status],
  ])
  return request<ListDecisionsResponse>(`/api/v1/decisions${query}`)
}

export async function answerDecision(
  decisionId: string, req: AnswerDecisionRequest,
): Promise<AnswerDecisionResponse> {
  return postJSON<AnswerDecisionResponse>(`/api/v1/decisions/${enc(decisionId)}/answer`, req)
}

export async function listEvents(filter: EventFilter = {}): Promise<EventPage> {
  const types = filter.types !== undefined && filter.types.length > 0 ? filter.types.join(',') : undefined
  const query = queryString([
    ['after_cursor', filter.after_cursor],
    ['limit', filter.limit],
    ['namespace', filter.namespace],
    ['service', filter.service],
    ['owner_kind', filter.owner_kind],
    ['owner_id', filter.owner_id],
    ['run_id', filter.run_id],
    ['task_id', filter.task_id],
    ['types', types],
  ])
  return request<EventPage>(`/api/v1/events${query}`)
}
