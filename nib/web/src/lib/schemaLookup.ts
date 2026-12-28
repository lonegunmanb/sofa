import type { ExecutorSchema, TaskKindSchema, TaskStageEntry, TaskStageSnapshot, TopologyNode } from '../api/types'

export function indexCatalog(_schemas: readonly ExecutorSchema[]): Map<string, ExecutorSchema> {
  return new Map()
}

export function resolveNodeSchema(
  _node: TopologyNode,
  _catalogIndex: ReadonlyMap<string, ExecutorSchema>,
  _fallbackService?: string,
): { schema?: ExecutorSchema; taskKind?: TaskKindSchema } {
  return {}
}

export function safeHexColor(_raw?: string): string | undefined {
  return undefined
}

export function parseStageSnapshot(_raw: unknown): TaskStageSnapshot | null {
  return null
}

export function collapseLatestStages(_snapshot: TaskStageSnapshot): TaskStageEntry[] {
  return []
}
