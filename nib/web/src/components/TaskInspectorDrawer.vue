<script setup lang="ts">
import type { ExecutorSchema, TopologyNode } from '../api/types'

defineProps<{
  runId: string
  taskId: string
  node?: TopologyNode
  runService?: string
  catalogIndex?: ReadonlyMap<string, ExecutorSchema>
  authVersion: number
}>()
defineEmits<{ close: []; mutated: [] }>()
</script>

<template>
  <aside />
</template>
