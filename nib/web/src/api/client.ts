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

function pending(): never {
  throw new Error('Pending API client implementation')
}

export function getApiToken(): string { return pending() }
export function setApiToken(_token: string): void { pending() }
export function clearApiToken(): void { pending() }
export function onUnauthorized(_listener: () => void): () => void { return pending() }

export async function parseApiError(_response: Response): Promise<ApiError> { return pending() }

export async function listRuns(_filter?: RunFilter): Promise<ListRunsResponse> { return pending() }
export async function getRun(_runId: string): Promise<RunSummary> { return pending() }
export async function getRunTopology(_runId: string): Promise<RunTopologyResponse> { return pending() }
export async function getCatalog(_filter?: CatalogFilter): Promise<CatalogResponse> { return pending() }
export async function listWorkers(_opts?: { include_dead?: boolean }): Promise<WorkersResponse> { return pending() }
export async function updateWorkerTaints(
  _processId: string, _req: UpdateWorkerTaintsRequest, _method: 'PUT' | 'PATCH' = 'PUT',
): Promise<WorkerTaintsResponse> { return pending() }
export async function getTask(_taskId: string, _opts?: { generation?: number }): Promise<GetTaskResp> {
  return pending()
}
export async function listTaskEvents(
  _taskId: string, _opts?: { generation?: number; tail_lines?: number },
): Promise<ListTaskEventsResp> { return pending() }
export async function pauseTask(_taskId: string, _req?: PauseTaskRequest): Promise<PauseTaskResp> {
  return pending()
}
export async function resumeTask(_taskId: string, _req?: ResumeTaskRequest): Promise<ResumeTaskResp> {
  return pending()
}
export async function cancelTask(_taskId: string, _req?: CancelTaskRequest): Promise<CancelTaskResp> {
  return pending()
}
export async function listDecisions(_filter?: DecisionFilter): Promise<ListDecisionsResponse> { return pending() }
export async function answerDecision(_decisionId: string, _req: AnswerDecisionRequest): Promise<AnswerDecisionResponse> {
  return pending()
}
export async function listEvents(_filter?: EventFilter): Promise<EventPage> { return pending() }
