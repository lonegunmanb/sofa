import type { ExecutorSchema, TaskKindSchema, TaskStageEntry, TaskStageSnapshot, TopologyNode } from '../api/types'

const HEX_COLOR_PATTERN = /^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  if (value === null || typeof value !== 'object' || Array.isArray(value)) return false
  const prototype = Object.getPrototypeOf(value)
  return prototype === Object.prototype || prototype === null
}

function isStageEntry(value: unknown): value is TaskStageEntry {
  if (!isPlainRecord(value)) return false
  return typeof value.stage_id === 'string' && value.stage_id.trim() !== ''
    && typeof value.status === 'string' && value.status.trim() !== ''
}

export function indexCatalog(schemas: readonly ExecutorSchema[]): Map<string, ExecutorSchema> {
  const index = new Map<string, ExecutorSchema>()
  for (const schema of schemas) {
    if (schema === null || typeof schema !== 'object') continue
    const service = typeof schema.service === 'string' ? schema.service.trim() : ''
    const executor = typeof schema.executor === 'string' ? schema.executor.trim() : ''
    index.set(`${service}/${executor}`, schema)
  }
  return index
}

export function resolveNodeSchema(
  node: TopologyNode,
  catalogIndex: ReadonlyMap<string, ExecutorSchema>,
  fallbackService?: string,
): { schema?: ExecutorSchema; taskKind?: TaskKindSchema } {
  const result: { schema?: ExecutorSchema; taskKind?: TaskKindSchema } = {}
  if (node === null || typeof node !== 'object') return result
  const executor = typeof node.executor === 'string' ? node.executor.trim() : ''
  let schema: ExecutorSchema | undefined
  const schemaRef = typeof node.schema_ref === 'string' ? node.schema_ref.trim() : ''
  if (schemaRef !== '') schema = catalogIndex.get(schemaRef)
  if (schema === undefined) {
    const service = typeof fallbackService === 'string' ? fallbackService.trim() : ''
    if (service !== '' && executor !== '') schema = catalogIndex.get(`${service}/${executor}`)
  }
  if (schema === undefined && executor !== '') schema = catalogIndex.get(`nib/${executor}`)
  if (schema === undefined) return result
  result.schema = schema
  const kinds = Array.isArray(schema.task_kinds) ? schema.task_kinds : []
  if (node.task_kind) {
    const matched = kinds.find((item) => item !== null && typeof item === 'object' && item.kind === node.task_kind)
    if (matched !== undefined) result.taskKind = matched
  } else if (kinds.length === 1) {
    result.taskKind = kinds[0]
  }
  return result
}

export function safeHexColor(raw?: string): string | undefined {
  if (typeof raw !== 'string') return undefined
  const trimmed = raw.trim()
  return HEX_COLOR_PATTERN.test(trimmed) ? trimmed : undefined
}

export function parseStageSnapshot(raw: unknown): TaskStageSnapshot | null {
  let value: unknown = raw
  if (typeof raw === 'string') {
    try {
      value = JSON.parse(raw) as unknown
    } catch {
      return null
    }
  }
  if (!isPlainRecord(value)) return null
  if (!Array.isArray(value.stages)) return null
  const stages = value.stages.filter(isStageEntry)
  const currentStage = typeof value.current_stage === 'string' && value.current_stage.trim() !== ''
    ? value.current_stage
    : undefined
  if (stages.length === 0 && currentStage === undefined) return null
  const result: TaskStageSnapshot = { ...(value as unknown as TaskStageSnapshot), stages }
  if (currentStage === undefined) delete result.current_stage
  return result
}

export function collapseLatestStages(snapshot: TaskStageSnapshot): TaskStageEntry[] {
  const stages = Array.isArray(snapshot?.stages) ? snapshot.stages : []
  const latest = new Map<string, TaskStageEntry>()
  for (const stage of stages) {
    if (stage === null || typeof stage !== 'object') continue
    if (typeof stage.stage_id !== 'string' || stage.stage_id.trim() === '') continue
    latest.set(stage.stage_id, stage)
  }
  return [...latest.values()]
}
