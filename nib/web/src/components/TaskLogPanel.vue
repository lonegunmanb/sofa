<script setup lang="ts">
import type { StageDefinition } from '../api/types'

defineProps<{
  taskId: string
  generation?: number
  stages?: readonly StageDefinition[]
  stageFilter?: string
  authVersion: number
}>()
defineEmits<{ 'update:stageFilter': [stageId: string] }>()
</script>

<template>
  <section />
</template>
