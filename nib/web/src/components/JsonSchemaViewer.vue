<script setup lang="ts">
import { computed, defineComponent, h, ref, type PropType, type VNode, type VNodeChild } from 'vue'

const props = defineProps<{
  schema: unknown
  title?: string
  maxDepth?: number
}>()

const mode = ref<'tree' | 'raw'>('tree')

const effectiveMaxDepth = computed(() => {
  const raw = props.maxDepth
  if (typeof raw !== 'number' || !Number.isFinite(raw)) return 8
  return Math.min(16, Math.max(1, Math.trunc(raw)))
})

const rawJson = computed(() => {
  const encoded = JSON.stringify(props.schema, null, 2)
  return encoded === undefined ? String(props.schema) : encoded
})

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

function hasOwn(record: Record<string, unknown>, key: string): boolean {
  return Object.prototype.hasOwnProperty.call(record, key)
}

function formatValue(value: unknown): string {
  if (typeof value === 'string') return value
  if (value === null) return 'null'
  if (typeof value === 'object') {
    try {
      return JSON.stringify(value) ?? String(value)
    } catch {
      return String(value)
    }
  }
  return String(value)
}

function fallbackText(value: unknown): string {
  if (value === null) return 'No schema (null)'
  if (value === undefined) return 'No schema (undefined)'
  if (typeof value === 'string') return `Unsupported schema: ${value}`
  try {
    return `Unsupported schema: ${JSON.stringify(value)}`
  } catch {
    return 'Unsupported schema value'
  }
}

function typeLabel(schema: Record<string, unknown>): string {
  const type = schema.type
  if (typeof type === 'string' && type !== '') return type
  if (Array.isArray(type)) {
    const parts = type.filter((item): item is string => typeof item === 'string' && item !== '')
    if (parts.length > 0) return parts.join(' | ')
  }
  if (isRecord(schema.properties)) return 'object'
  if (hasOwn(schema, 'items')) return 'array'
  return ''
}

function nestedContentPresent(schema: Record<string, unknown>): boolean {
  if (isRecord(schema.properties) && Object.keys(schema.properties).length > 0) return true
  if (hasOwn(schema, 'items')) {
    const items = schema.items
    if (isRecord(items) || Array.isArray(items)) return true
  }
  for (const keyword of ['oneOf', 'anyOf', 'allOf'] as const) {
    const alternatives = schema[keyword]
    if (Array.isArray(alternatives) && alternatives.length > 0) return true
  }
  if (isRecord(schema.$defs) && Object.keys(schema.$defs).length > 0) return true
  return false
}

const SchemaNode = defineComponent({
  name: 'SchemaNode',
  props: {
    schema: { type: null as unknown as PropType<unknown>, required: true },
    depth: { type: Number, required: true },
    maxDepth: { type: Number, required: true },
    propertyName: { type: String, default: undefined },
    requiredField: { type: Boolean, default: false },
    itemLabel: { type: String, default: undefined },
  },
  setup(nodeProps) {
    return (): VNode => {
      const schema = nodeProps.schema
      const label = nodeProps.propertyName ?? nodeProps.itemLabel
      const attributes: Record<string, unknown> = { class: 'schema-node' }
      if (nodeProps.propertyName !== undefined) attributes['data-property'] = nodeProps.propertyName

      const children: VNodeChild[] = []
      if (label !== undefined) {
        children.push(h('span', { class: 'schema-node-label' }, label))
      }

      const headerParts: VNodeChild[] = []
      if (isRecord(schema)) {
        const types = typeLabel(schema)
        if (types !== '') headerParts.push(h('span', { class: 'schema-type' }, types))
      }
      if (nodeProps.requiredField) headerParts.push(h('span', { class: 'schema-required' }, 'required'))
      if (headerParts.length > 0) {
        children.push(h('div', { class: 'schema-node-header' }, headerParts))
      }

      if (typeof schema === 'boolean' || !isRecord(schema)) {
        const text = typeof schema === 'boolean'
          ? (schema ? 'boolean schema: true' : 'boolean schema: false')
          : fallbackText(schema)
        children.push(h('div', { class: 'schema-fallback', 'data-testid': 'schema-fallback' }, text))
        return h('div', attributes, children)
      }

      if (typeof schema.description === 'string' && schema.description !== '') {
        children.push(h('div', { class: 'schema-description' }, schema.description))
      }
      if (Array.isArray(schema.enum) && schema.enum.length > 0) {
        children.push(h('div', { class: 'schema-enum' }, `enum: ${schema.enum.map(formatValue).join(', ')}`))
      }
      if (hasOwn(schema, 'default')) {
        children.push(h('div', { class: 'schema-default' }, `default: ${formatValue(schema.default)}`))
      }
      if (hasOwn(schema, 'const')) {
        children.push(h('div', { class: 'schema-const' }, `const: ${formatValue(schema.const)}`))
      }

      const depthRemaining = nodeProps.depth < nodeProps.maxDepth
      let truncated = false

      if (hasOwn(schema, 'items')) {
        const items = schema.items
        if (typeof items === 'boolean') {
          children.push(h('div', { class: 'schema-items' }, `items: ${items ? 'true' : 'false'}`))
        } else if (Array.isArray(items)) {
          if (!depthRemaining) truncated = true
          else {
            const itemNodes = items.map((item, index) => h(SchemaNode, {
              key: `items-${index}`,
              schema: item,
              depth: nodeProps.depth + 1,
              maxDepth: nodeProps.maxDepth,
              itemLabel: `items[${index}]`,
            }))
            children.push(h('div', { class: 'schema-items' }, itemNodes))
          }
        } else if (isRecord(items) || items !== null && items !== undefined) {
          if (!depthRemaining) truncated = true
          else {
            children.push(h('div', { class: 'schema-items' }, [
              h(SchemaNode, {
                schema: items,
                depth: nodeProps.depth + 1,
                maxDepth: nodeProps.maxDepth,
                itemLabel: 'items',
              }),
            ]))
          }
        } else {
          children.push(h('div', { class: 'schema-items' }, `items: ${formatValue(items)}`))
        }
      }

      if (isRecord(schema.properties)) {
        const requiredNames = Array.isArray(schema.required)
          ? schema.required.filter((item): item is string => typeof item === 'string')
          : []
        const entries = Object.entries(schema.properties)
        if (entries.length > 0) {
          if (!depthRemaining) truncated = true
          else {
            const propertyNodes = entries.map(([name, childSchema]) => h(SchemaNode, {
              key: name,
              schema: childSchema,
              depth: nodeProps.depth + 1,
              maxDepth: nodeProps.maxDepth,
              propertyName: name,
              requiredField: requiredNames.includes(name),
            }))
            children.push(h('div', { class: 'schema-properties' }, propertyNodes))
          }
        }
      }

      for (const keyword of ['oneOf', 'anyOf', 'allOf'] as const) {
        const alternatives = schema[keyword]
        if (!Array.isArray(alternatives) || alternatives.length === 0) continue
        const keywordChildren: VNodeChild[] = [
          h('div', { class: 'schema-keyword-title' }, `${keyword} (${alternatives.length})`),
        ]
        if (!depthRemaining) {
          truncated = true
        } else {
          keywordChildren.push(h('div', { class: 'schema-keyword-body' }, alternatives.map((alternative, index) => h(SchemaNode, {
            key: `${keyword}-${index}`,
            schema: alternative,
            depth: nodeProps.depth + 1,
            maxDepth: nodeProps.maxDepth,
            itemLabel: `${keyword}[${index}]`,
          }))))
        }
        children.push(h('div', { class: 'schema-keyword', 'data-keyword': keyword }, keywordChildren))
      }

      if (isRecord(schema.$defs)) {
        const entries = Object.entries(schema.$defs)
        if (entries.length > 0) {
          const definitionChildren: VNodeChild[] = [
            h('div', { class: 'schema-keyword-title' }, `$defs (${entries.length})`),
          ]
          if (!depthRemaining) {
            truncated = true
            for (const [name] of entries) {
              definitionChildren.push(h('div', { class: 'schema-definition' }, name))
            }
          } else {
            for (const [name, definition] of entries) {
              definitionChildren.push(h('div', { class: 'schema-definition' }, [
                h('span', { class: 'schema-definition-name' }, name),
                h(SchemaNode, {
                  schema: definition,
                  depth: nodeProps.depth + 1,
                  maxDepth: nodeProps.maxDepth,
                }),
              ]))
            }
          }
          children.push(h('div', { class: 'schema-keyword', 'data-keyword': '$defs' }, definitionChildren))
        }
      }

      if (truncated) {
        children.push(h('div', { class: 'schema-truncated' }, 'Truncated at maximum depth'))
      }

      return h('div', attributes, children)
    }
  },
})
</script>

<template>
  <section class="json-schema-viewer">
    <header class="schema-viewer-header">
      <span v-if="title" class="schema-viewer-title">{{ title }}</span>
      <div class="schema-viewer-modes">
        <button type="button" :aria-pressed="mode === 'tree'" @click="mode = 'tree'">Tree</button>
        <button type="button" :aria-pressed="mode === 'raw'" @click="mode = 'raw'">Raw JSON</button>
      </div>
    </header>
    <div v-if="mode === 'tree'" class="schema-viewer-tree">
      <SchemaNode :schema="schema" :depth="0" :max-depth="effectiveMaxDepth" />
    </div>
    <pre v-else><code>{{ rawJson }}</code></pre>
  </section>
</template>

<style scoped>
.json-schema-viewer {
  display: grid;
  gap: 0.5rem;
}

.schema-viewer-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 0.5rem;
}

.schema-viewer-title {
  font-weight: 600;
}

.schema-viewer-modes {
  display: flex;
  gap: 0.35rem;
}

.json-schema-viewer button {
  cursor: pointer;
  border: 1px solid var(--border);
  border-radius: 5px;
  padding: 0.15rem 0.45rem;
  background-color: var(--button-bg);
  color: var(--button-fg);
}

.json-schema-viewer button[aria-pressed='true'] {
  border-color: var(--accent);
  color: var(--accent);
}

.schema-viewer-tree {
  display: grid;
  gap: 0.35rem;
}

:deep(.schema-node) {
  display: grid;
  gap: 0.2rem;
  padding-left: 0.75rem;
  border-left: 2px solid var(--border);
}

:deep(.schema-node-label) {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-weight: 600;
}

:deep(.schema-node-header) {
  display: flex;
  flex-wrap: wrap;
  gap: 0.35rem;
  align-items: center;
}

:deep(.schema-type),
:deep(.schema-required),
:deep(.schema-fallback),
:deep(.schema-truncated) {
  display: inline-block;
  font-size: 0.8rem;
  padding: 0.05rem 0.35rem;
  border-radius: 999px;
  border: 1px solid var(--border);
}

:deep(.schema-required) {
  color: var(--accent);
}

:deep(.schema-properties),
:deep(.schema-items),
:deep(.schema-keyword-body) {
  display: grid;
  gap: 0.3rem;
}

:deep(.schema-keyword) {
  display: grid;
  gap: 0.2rem;
  padding: 0.25rem 0.4rem;
  border: 1px dashed var(--border);
  border-radius: 6px;
}

:deep(.schema-keyword-title) {
  font-weight: 600;
}

pre {
  margin: 0;
  padding: 0.5rem;
  overflow: auto;
  border: 1px solid var(--border);
  border-radius: 6px;
  background-color: var(--surface);
  color: var(--foreground);
}
</style>
