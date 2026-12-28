import { describe, expect, it } from 'vitest'
import type { ExecutorSchema, TaskKindSchema, TaskStageEntry, TaskStageSnapshot, TopologyNode } from '../api/types'
import { collapseLatestStages, indexCatalog, parseStageSnapshot, resolveNodeSchema, safeHexColor } from './schemaLookup'

const kind = (id: string): TaskKindSchema => ({
  kind: id, display_name: `Kind ${id}`,
  capabilities: { checkpoint: false, pause: false, decision: false, live_query: false, readiness: true },
})
const schema = (service: string, ...task_kinds: TaskKindSchema[]): ExecutorSchema => ({
  service, executor: 'sandbox.container', display_name: `Executor ${service.trim()}`, task_kinds,
})
const node: TopologyNode = { task_id: 't1', planned: false, status: 'RUNNING', executor: 'sandbox.container' }
const timestamp = '2026-01-02T00:00:00Z'
const stage = (stage_id: string, status: string, iteration?: number): TaskStageEntry =>
  ({ stage_id, status, iteration, updated_at: timestamp })
const snapshot = (stages: TaskStageEntry[], current_stage?: string): TaskStageSnapshot =>
  ({ task_id: 't1', generation: 2, attempt: 3, stages, current_stage, updated_at: timestamp })

describe('catalog helpers', () => {
  it('indexes trimmed service and executor keys without merging different services', () => {
    const local = { ...schema(' batch ', kind('job')), executor: ' sandbox.container ' }
    const builtin = schema('nib', kind('job'))
    expect(indexCatalog([local, builtin])).toEqual(new Map([
      ['batch/sandbox.container', local], ['nib/sandbox.container', builtin],
    ]))
  })

  it('prefers schema_ref, then the run service and executor, then the built-in executor', () => {
    const explicit = schema('custom', kind('other'), kind('job'))
    const local = schema('batch', kind('job'))
    const builtin = schema('nib', kind('job'))
    const index = new Map([explicit, local, builtin].map((item) => [`${item.service}/${item.executor}`, item]))
    const task = { ...node, executor: ' sandbox.container ', task_kind: 'job' }
    expect(resolveNodeSchema({ ...task, schema_ref: 'custom/sandbox.container' }, index, ' batch '))
      .toEqual({ schema: explicit, taskKind: explicit.task_kinds[1] })
    expect(resolveNodeSchema({ ...task, schema_ref: 'missing/sandbox.container' }, index, ' batch '))
      .toEqual({ schema: local, taskKind: local.task_kinds[0] })
    expect(resolveNodeSchema(task, index, ' analytics ')).toEqual({ schema: builtin, taskKind: builtin.task_kinds[0] })
    expect(resolveNodeSchema(task, index)).toEqual({ schema: builtin, taskKind: builtin.task_kinds[0] })
    expect(resolveNodeSchema({ ...task, executor: '   ' }, index, 'batch').schema).toBeUndefined()
  })

  it('uses the sole kind only when no kind was specified and tolerates malformed kind lists', () => {
    const one = schema('nib', kind('job'))
    const several = schema('nib', kind('job'), kind('other'))
    const malformed = { ...one, task_kinds: null } as unknown as ExecutorSchema
    const resolve = (item: ExecutorSchema, task = node) => resolveNodeSchema(task, new Map([['nib/sandbox.container', item]]))
    expect(resolve(one)).toEqual({ schema: one, taskKind: one.task_kinds[0] })
    expect(resolve(one, { ...node, task_kind: 'unlisted' })).toEqual({ schema: one })
    expect(resolve(several)).toEqual({ schema: several })
    expect(resolve(malformed)).toEqual({ schema: malformed })
  })

  it('trims and accepts only three or six hex digits after a hash', () => {
    expect(safeHexColor('  #aBc  ')).toBe('#aBc')
    expect(safeHexColor('#A0bb1F')).toBe('#A0bb1F')
    for (const input of [undefined, '', 'red', '#abcd', '#12345', '#12345678', '#ggg', '123', 'rgb(0,0,0)', '#123; color: red']) {
      expect(safeHexColor(input), String(input)).toBeUndefined()
    }
  })
})

describe('stage snapshot helpers', () => {
  it('accepts object and JSON input and keeps only valid entries and their metadata', () => {
    const valid = { ...stage('run', 'RUNNING', 2), summary: '処理中', metrics: { rows: 4 } }
    const expected = snapshot([valid], 'run')
    const raw = { ...expected, stages: [null, {}, [], 5, { stage_id: '', status: 'RUNNING' },
      { stage_id: 'empty', status: '' }, { stage_id: 123, status: 'RUNNING' }, valid, { stage_id: 'bad', status: false }] }
    for (const value of [raw, JSON.stringify(raw)]) expect(parseStageSnapshot(value)).toEqual(expected)
  })

  it('rejects malformed and empty snapshots but retains current-stage-only snapshots', () => {
    for (const input of [null, undefined, false, 0, '{broken', 'null', '[]', [], {},
      { stages: null, current_stage: 'run' }, { stages: '[]' }, { stages: [{ stage_id: 'bad' }] }, { stages: [] }]) {
      expect(parseStageSnapshot(input)).toBeNull()
    }
    const currentOnly = snapshot([], 'run')
    expect(parseStageSnapshot(currentOnly)).toEqual(currentOnly)
  })

  it('rejects non-plain records, blank stage identifiers, and invalid current_stage values', () => {
    const valid = stage('run', 'RUNNING', 1)
    const raw = {
      ...snapshot([{ stage_id: '   ', status: 'RUNNING', updated_at: timestamp },
        { stage_id: 'run', status: '   ', updated_at: timestamp }, valid]),
      current_stage: '   ',
    }
    expect(parseStageSnapshot(raw)).toEqual(snapshot([valid]))
    for (const input of [new Date(), new Map(), new Set()]) {
      expect(parseStageSnapshot(input)).toBeNull()
    }
    expect(parseStageSnapshot({ ...snapshot([]), current_stage: 42 })).toBeNull()
    const sanitized = parseStageSnapshot({ ...snapshot([valid]), current_stage: 42 })
    expect(sanitized).toEqual(snapshot([valid]))
    expect(Object.prototype.hasOwnProperty.call(sanitized, 'current_stage')).toBe(false)
    expect(collapseLatestStages(snapshot([
      { stage_id: '   ', status: 'RUNNING', updated_at: timestamp }, valid,
    ]))).toEqual([valid])
  })

  it('keeps the last occurrence of each stage rather than the largest iteration or latest timestamp', () => {
    const older = { ...stage('run', 'SUCCEEDED', 9), updated_at: '2026-01-03T00:00:00Z' }
    const latest = stage('run', 'RUNNING', 1)
    const prepare = stage('prepare', 'SUCCEEDED')
    const report = stage('report', 'FAILED', 1)
    const stages = [older, prepare, latest, report]
    Object.freeze(stages)
    const result = collapseLatestStages(snapshot(stages, 'run'))
    expect(result).toHaveLength(3)
    expect(result).toEqual(expect.arrayContaining([prepare, latest, report]))
    expect(result).not.toContainEqual(older)
    expect(collapseLatestStages(snapshot([]))).toEqual([])
  })
})
