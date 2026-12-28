<script setup lang="ts">
import type { ExecutorSchema, TopologyEdge, TopologyNode } from '../api/types'

defineProps<{
  runId: string
  nodes: readonly TopologyNode[]
  edges: readonly TopologyEdge[]
  runService?: string
  catalogIndex?: ReadonlyMap<string, ExecutorSchema>
  selectedTaskId?: string
}>()
defineEmits<{ 'select-task': [taskId: string] }>()
</script>

<template>
  <div />
</template>
