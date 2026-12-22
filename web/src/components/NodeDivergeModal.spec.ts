import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { diagnosticCount, forEachDiagnostic } from '@codemirror/lint'
import { completionStatus, startCompletion } from '@codemirror/autocomplete'
import type { EditorState } from '@codemirror/state'
import type { EditorView } from '@codemirror/view'

const apiMocks = vi.hoisted(() => ({
  getNodeHCL: vi.fn(),
  divergeNode: vi.fn()
}))

vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>()
  return { ...actual, ...apiMocks }
})

const routerMocks = vi.hoisted(() => ({ navigateTo: vi.fn() }))

vi.mock('../router', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../router')>()
  return { ...actual, ...routerMocks }
})

import { ApiError } from '../api/client'
import HclCodeEditor from './HclCodeEditor.vue'
import NodeDivergeModal from './NodeDivergeModal.vue'

interface EditorExposed {
  getValue(): string
  focus(): void
  view?: EditorView
}

// `worker "impl" {` occupies [0,15); line 2 starts at 16, line 3 at 35, line 4 (`}`) at 57.
const HCL = 'worker "impl" {\n  sandbox = "base"\n  harness = "copilot"\n}\n'
const LINE3_FROM = 37
const LINE3_TO = 56

function hclResponse(overrides: Record<string, unknown> = {}) {
  return {
    run_id: 'run-1',
    node_addr: 'worker.impl',
    kind: 'worker',
    hcl: HCL,
    has_work_head: true,
    base_sha: 'aaa111',
    work_head_sha: 'bbb222',
    available_symbols: {
      sandboxes: ['sandbox.go_dev'],
      harnesses: ['harness.copilot'],
      model_providers: ['model_provider.work'],
      tools: ['go_tool.submit_slice_plan.id'],
      mcp_tools: ['mcp.github.tool.search.id'],
      self_attrs: ['self.qc.criteria']
    },
    ...overrides
  }
}

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

function el<T extends Element = HTMLElement>(selector: string): T {
  const node = document.body.querySelector(selector)
  if (!node) throw new Error(`missing element: ${selector}`)
  return node as T
}

function query(selector: string): HTMLElement | null {
  return document.body.querySelector(selector) as HTMLElement | null
}

function stubViewport(narrow: boolean): void {
  vi.stubGlobal(
    'matchMedia',
    vi.fn((query: string) => ({
      matches: narrow,
      media: query,
      onchange: null,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      addListener: vi.fn(),
      removeListener: vi.fn(),
      dispatchEvent: vi.fn()
    }))
  )
}

/** A viewport stub whose `change` listeners can be fired, so a real breakpoint flip is observable. */
function controllableViewport(initialNarrow: boolean) {
  const listeners: ((event: MediaQueryListEvent) => void)[] = []
  let matches = initialNarrow
  vi.stubGlobal(
    'matchMedia',
    vi.fn((query: string) => ({
      get matches() {
        return matches
      },
      media: query,
      onchange: null,
      addEventListener: (type: string, handler: (event: MediaQueryListEvent) => void) => {
        // Only drive the component's breakpoint query. CodeMirror also registers a `change`
        // listener on `matchMedia("print")`; firing it runs its print handler, which schedules a
        // 500ms re-measure timer that survives unmount and fires after jsdom teardown.
        if (type === 'change' && query === '(max-width: 767px)') listeners.push(handler)
      },
      removeEventListener: (type: string, handler: (event: MediaQueryListEvent) => void) => {
        const index = listeners.indexOf(handler)
        if (index >= 0) listeners.splice(index, 1)
      },
      addListener: vi.fn(),
      removeListener: vi.fn(),
      dispatchEvent: vi.fn()
    }))
  )
  return {
    flip(narrow: boolean): void {
      matches = narrow
      for (const listener of listeners.slice()) {
        listener({ matches: narrow } as MediaQueryListEvent)
      }
    }
  }
}

async function mountModal(props: Record<string, unknown> = {}) {
  const wrapper = mount(NodeDivergeModal, {
    props: { runId: 'run-1', nodeAddr: 'worker.impl', open: true, ...props },
    attachTo: document.body
  })
  await flushPromises()
  return wrapper
}

// VTU's public-instance proxy reads `defineExpose`d members from Vue's `exposeProxy`, while
// `Object.defineProperty` on the VTU proxy lands on the internal render context. Spy on the
// `exposeProxy` itself so the spy is the function the modal actually invokes.
function editorExposed(wrapper: ReturnType<typeof mount>): EditorExposed {
  const editor = wrapper.findComponent(HclCodeEditor)
  const inner = editor.vm as unknown as EditorExposed & { $?: { exposeProxy?: EditorExposed } }
  return inner.$?.exposeProxy ?? inner
}

function lintRanges(state: EditorState): { from: number; to: number }[] {
  const ranges: { from: number; to: number }[] = []
  forEachDiagnostic(state, (diag) => ranges.push({ from: diag.from, to: diag.to }))
  return ranges
}

function viewOf(wrapper: ReturnType<typeof mount>): EditorView {
  const view = editorExposed(wrapper).view
  if (!view) throw new Error('editor view not mounted')
  return view
}

async function submitAndSettle(): Promise<void> {
  el<HTMLButtonElement>('[data-testid="diverge-submit"]').click()
  await flushPromises()
}

/** The completion plugin resolves its sources off a timer, so poll instead of awaiting a microtask. */
async function waitForCompletion(view: EditorView): Promise<void> {
  for (let i = 0; i < 100; i += 1) {
    if (completionStatus(view.state) === 'active') return
    await new Promise((resolve) => setTimeout(resolve, 10))
  }
  throw new Error(`completion never became active: ${completionStatus(view.state)}`)
}

beforeEach(() => {
  apiMocks.getNodeHCL.mockReset()
  apiMocks.divergeNode.mockReset()
  routerMocks.navigateTo.mockReset()
  stubViewport(false)
  document.documentElement.dataset.theme = 'dark'
})

afterEach(() => {
  vi.unstubAllGlobals()
  document.body.innerHTML = ''
})

describe('NodeDivergeModal loading', () => {
  it('prefills the editor with the node HCL and enables submit', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const wrapper = await mountModal()

    expect(apiMocks.getNodeHCL).toHaveBeenCalledWith('run-1', 'worker.impl', expect.any(AbortSignal))
    expect(editorExposed(wrapper).getValue()).toBe(HCL)
    expect(el<HTMLButtonElement>('[data-testid="diverge-submit"]').disabled).toBe(false)
    wrapper.unmount()
  })

  it('prefills a dynamic node addressed with brackets', async () => {
    const addr = 'dynamic_worker.s["01"]'
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse({ node_addr: addr }))
    const wrapper = await mountModal({ nodeAddr: addr })

    expect(apiMocks.getNodeHCL).toHaveBeenCalledWith('run-1', addr, expect.any(AbortSignal))
    expect(editorExposed(wrapper).getValue()).toBe(HCL)
    wrapper.unmount()
  })

  it('degrades to the fallback on 404 and still allows a no-override launch', async () => {
    apiMocks.getNodeHCL.mockRejectedValue(new ApiError(404, 'not found'))
    apiMocks.divergeNode.mockResolvedValue({
      run_id: 'run-3',
      diverged_from_node: 'worker.impl'
    })
    const wrapper = await mountModal()

    expect(query('[data-testid="diverge-fallback"]')).not.toBeNull()
    await submitAndSettle()

    expect(apiMocks.divergeNode).toHaveBeenCalledWith(
      'run-1',
      'worker.impl',
      expect.objectContaining({ override_mode: 'replace', inline_hcl: undefined })
    )
    wrapper.unmount()
  })

  it('surfaces a non-404 load failure and refuses to launch', async () => {
    apiMocks.getNodeHCL.mockRejectedValue(new ApiError(500, 'projection failed'))
    const wrapper = await mountModal()

    expect(query('[data-testid="diverge-fallback"]')).toBeNull()
    expect(el('[data-testid="diverge-load-error"]').textContent).toContain('projection failed')
    expect(el<HTMLButtonElement>('[data-testid="diverge-submit"]').disabled).toBe(true)
    expect(apiMocks.divergeNode).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('ignores an out-of-order response for a previous target', async () => {
    const first = deferred<ReturnType<typeof hclResponse>>()
    const bAddr = 'worker.b'
    const bHcl = 'worker "b" {\n}\n'
    apiMocks.getNodeHCL.mockImplementation((_runId: string, addr: string) => {
      if (addr === bAddr) {
        return Promise.resolve(hclResponse({ node_addr: bAddr, hcl: bHcl, has_work_head: false }))
      }
      return first.promise
    })

    const wrapper = await mountModal({ nodeAddr: 'worker.a' })
    await wrapper.setProps({ nodeAddr: bAddr })
    await flushPromises()

    expect(editorExposed(wrapper).getValue()).toBe(bHcl)

    first.resolve(hclResponse({ hcl: 'worker "stale" {\n}\n', has_work_head: true }))
    await flushPromises()

    expect(editorExposed(wrapper).getValue()).toBe(bHcl)
    expect(el<HTMLInputElement>('[data-testid="diverge-base-mode-work-head"]').disabled).toBe(true)
    expect(query('[data-testid="diverge-work-head-reason"]')).not.toBeNull()
    wrapper.unmount()
  })
})

describe('NodeDivergeModal modes and symbols', () => {
  it('submits work_head with replace and keeps the node binding', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    apiMocks.divergeNode.mockResolvedValue({
      run_id: 'run-2',
      diverged_from_node: 'worker.impl'
    })
    const wrapper = await mountModal()

    el<HTMLInputElement>('[data-testid="diverge-base-mode-work-head"]').click()
    await nextTick()
    el<HTMLButtonElement>('[data-testid="diverge-submit"]').click()
    await flushPromises()

    expect(apiMocks.divergeNode).toHaveBeenCalledWith('run-1', 'worker.impl', {
      namespace: 'default',
      base_mode: 'work_head',
      override_mode: 'replace',
      inline_hcl: HCL
    })
    wrapper.unmount()
  })

  it('explains why the work_head option is unavailable', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse({ has_work_head: false }))
    const wrapper = await mountModal()

    expect(el<HTMLInputElement>('[data-testid="diverge-base-mode-work-head"]').disabled).toBe(true)
    expect(query('[data-testid="diverge-work-head-reason"]')?.textContent).toContain('work-head')
    wrapper.unmount()
  })

  it('inserts a fully qualified symbol capsule verbatim at the caret', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const wrapper = await mountModal()

    const view = viewOf(wrapper)
    view.dispatch({ selection: { anchor: 16 } })
    el<HTMLButtonElement>('[data-testid="diverge-symbol-sandbox.go_dev"]').click()
    await nextTick()

    expect(editorExposed(wrapper).getValue()).toBe(
      'worker "impl" {\nsandbox.go_dev  sandbox = "base"\n  harness = "copilot"\n}\n'
    )
    wrapper.unmount()
  })

  it('offers the contract-shaped symbols without duplicating namespaces', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const wrapper = await mountModal()

    for (const label of [
      'sandbox.go_dev',
      'harness.copilot',
      'model_provider.work',
      'go_tool.submit_slice_plan.id',
      'mcp.github.tool.search.id',
      'self.qc.criteria'
    ]) {
      expect(query(`[data-testid="diverge-symbol-${label}"]`)).not.toBeNull()
    }
    expect(query('[data-testid="diverge-symbol-sandbox.sandbox.go_dev"]')).toBeNull()
    expect(query('[data-testid="diverge-symbol-self.self.qc.criteria"]')).toBeNull()
    wrapper.unmount()
  })

  it('renders a right-side symbol panel on desktop and a scrollable strip on mobile', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())

    const desktop = await mountModal()
    expect(query('[data-testid="diverge-symbol-panel"]')).not.toBeNull()
    expect(query('[data-testid="diverge-symbol-strip"]')).toBeNull()
    desktop.unmount()

    stubViewport(true)
    const mobile = await mountModal()
    expect(query('[data-testid="diverge-symbol-strip"]')).not.toBeNull()
    expect(query('[data-testid="diverge-symbol-panel"]')).toBeNull()
    el<HTMLButtonElement>('[data-testid="diverge-symbol-self.qc.criteria"]').click()
    await nextTick()
    expect(editorExposed(mobile).getValue()).toContain('self.qc.criteria')
    mobile.unmount()
  })

  it('fills the viewport and horizontally scrolls the symbol strip on a narrow screen', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    stubViewport(true)
    const wrapper = await mountModal()

    const overlay = getComputedStyle(el('[data-testid="node-diverge-modal"]'))
    expect(overlay.paddingLeft).toBe('0px')
    expect(overlay.alignItems).toBe('stretch')

    const panel = getComputedStyle(el('[data-testid="diverge-panel"]'))
    expect(panel.width).toBe('100vw')
    expect(panel.height).toBe('100dvh')

    const strip = getComputedStyle(el('[data-testid="diverge-symbol-strip"]'))
    expect(strip.display).toBe('flex')
    expect(strip.overflowX).toBe('auto')
    // Capsules must keep their intrinsic width so the strip scrolls instead of squeezing them.
    expect(getComputedStyle(el('[data-testid="diverge-symbol-sandbox.go_dev"]')).flexShrink).toBe(
      '0'
    )
    wrapper.unmount()
  })

  it('restores the fetched original block after local edits', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const wrapper = await mountModal()

    const view = viewOf(wrapper)
    view.dispatch({ changes: { from: view.state.doc.length, insert: '# local edit\n' } })
    await nextTick()
    expect(editorExposed(wrapper).getValue()).toContain('# local edit')
    expect(el<HTMLButtonElement>('[data-testid="diverge-restore"]').disabled).toBe(false)

    el<HTMLButtonElement>('[data-testid="diverge-restore"]').click()
    await flushPromises()

    expect(editorExposed(wrapper).getValue()).toBe(HCL)
    expect(el<HTMLButtonElement>('[data-testid="diverge-restore"]').disabled).toBe(true)
    wrapper.unmount()
  })
})

describe('NodeDivergeModal submission', () => {
  it('validates the already-edited draft, binds the 422 to it, then relaunches with an encoded address', async () => {
    const addr = "worker['impl']"
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse({ node_addr: addr }))
    apiMocks.divergeNode.mockRejectedValueOnce(
      new ApiError(422, 'invalid override', {
        error: 'invalid override',
        diagnostics: [
          {
            node_addr: addr,
            summary: 'cannot modify terminate_tool_id',
            detail: 'remove the attribute',
            line: 3,
            column: 3
          }
        ]
      })
    )
    const wrapper = await mountModal({ nodeAddr: addr })

    // A pre-existing edited draft must be the revision that is posted and validated.
    const view = viewOf(wrapper)
    view.dispatch({ changes: { from: view.state.doc.length, insert: '# operator override\n' } })
    await nextTick()
    const modified = view.state.doc.toString()
    expect(modified).not.toBe(HCL)
    expect(el<HTMLButtonElement>('[data-testid="diverge-restore"]').disabled).toBe(false)

    await submitAndSettle()

    expect(apiMocks.divergeNode).toHaveBeenCalledWith('run-1', addr, {
      namespace: 'default',
      base_mode: 'base',
      override_mode: 'replace',
      inline_hcl: modified
    })
    // The diagnostics describe the modified revision, so they land on that revision's line 3.
    expect(diagnosticCount(view.state)).toBe(1)
    expect(lintRanges(view.state)).toEqual([
      { from: LINE3_FROM, to: LINE3_TO }
    ])
    expect(query('[data-testid="diverge-diagnostics-stale"]')).toBeNull()
    expect(el('[data-testid="diverge-error"]').textContent).toContain('invalid override')
    expect(query('[data-testid="node-diverge-modal"]')).not.toBeNull()

    view.dispatch({ changes: { from: view.state.doc.length, insert: '# corrected\n' } })
    await nextTick()
    const corrected = view.state.doc.toString()

    apiMocks.divergeNode.mockResolvedValueOnce({
      run_id: 'run-div-9',
      diverged_from_node: addr
    })
    await submitAndSettle()

    expect(apiMocks.divergeNode).toHaveBeenLastCalledWith('run-1', addr, {
      namespace: 'default',
      base_mode: 'base',
      override_mode: 'replace',
      inline_hcl: corrected
    })
    expect(wrapper.emitted('created')?.[0]?.[0]).toMatchObject({ run_id: 'run-div-9' })
    expect(routerMocks.navigateTo).toHaveBeenCalledWith("/runs/run-div-9?node=worker%5B'impl'%5D")
    wrapper.unmount()
  })

  it('keeps the 422 summary visible when no editor is mounted', async () => {
    apiMocks.getNodeHCL.mockRejectedValue(new ApiError(404, 'not found'))
    apiMocks.divergeNode.mockRejectedValue(
      new ApiError(422, 'validation failed', {
        diagnostics: [{ summary: 'unknown block', detail: 'line 1', line: 1, column: 1 }]
      })
    )
    const wrapper = await mountModal()

    await submitAndSettle()

    expect(el('[data-testid="diverge-error"]').textContent).toContain('validation failed')
    expect(routerMocks.navigateTo).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('reports a non-422 launch failure with its status', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    apiMocks.divergeNode.mockRejectedValue(new ApiError(409, 'run expired'))
    const wrapper = await mountModal()

    await submitAndSettle()

    expect(el('[data-testid="diverge-error"]').textContent).toContain('409')
    expect(routerMocks.navigateTo).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('does not navigate when the operator closes the modal before the launch resolves', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const pending = deferred<{ run_id: string; diverged_from_node: string }>()
    apiMocks.divergeNode.mockReturnValue(pending.promise)
    const wrapper = await mountModal()

    el<HTMLButtonElement>('[data-testid="diverge-submit"]').click()
    await nextTick()
    expect(el<HTMLButtonElement>('[data-testid="diverge-close"]').disabled).toBe(true)

    await wrapper.setProps({ open: false })
    await flushPromises()

    pending.resolve({ run_id: 'run-late', diverged_from_node: 'worker.impl' })
    await flushPromises()

    expect(routerMocks.navigateTo).not.toHaveBeenCalled()
    expect(wrapper.emitted('created')).toBeUndefined()
    wrapper.unmount()
  })

  it('does not paint a late 422 onto a newly targeted node', async () => {
    const addr = "worker['impl']"
    apiMocks.getNodeHCL.mockImplementation((_runId: string, node: string) =>
      Promise.resolve(hclResponse({ node_addr: node }))
    )
    const pending = deferred<never>()
    apiMocks.divergeNode.mockReturnValue(pending.promise)
    const wrapper = await mountModal({ nodeAddr: addr })

    el<HTMLButtonElement>('[data-testid="diverge-submit"]').click()
    await nextTick()

    await wrapper.setProps({ nodeAddr: 'worker.other' })
    await flushPromises()

    pending.reject(
      new ApiError(422, 'invalid override', {
        diagnostics: [{ summary: 'cannot modify terminate_tool_id', line: 3, column: 3 }]
      })
    )
    await flushPromises()

    expect(query('[data-testid="diverge-error"]')).toBeNull()
    expect(diagnosticCount(viewOf(wrapper).state)).toBe(0)
    wrapper.unmount()
  })
})

describe('NodeDivergeModal event isolation', () => {
  it('stops wheel events over the editor without cancelling their default scroll', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const wrapper = await mountModal()

    const docSpy = vi.fn()
    document.addEventListener('wheel', docSpy)
    const event = new WheelEvent('wheel', { bubbles: true, cancelable: true, deltaY: 120 })
    el('.cm-scroller').dispatchEvent(event)
    document.removeEventListener('wheel', docSpy)

    expect(event.defaultPrevented).toBe(false)
    expect(docSpy).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('still cancels wheel gestures outside the editor', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const wrapper = await mountModal()

    const docSpy = vi.fn()
    document.addEventListener('wheel', docSpy)
    const event = new WheelEvent('wheel', { bubbles: true, cancelable: true, deltaY: 120 })
    el('[data-testid="node-diverge-modal"]').dispatchEvent(event)
    document.removeEventListener('wheel', docSpy)

    expect(event.defaultPrevented).toBe(true)
    expect(docSpy).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('isolates keyboard input inside the overlay, including a CodeMirror-consumed Escape', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const wrapper = await mountModal()
    const view = viewOf(wrapper)

    const docSpy = vi.fn()
    document.addEventListener('keydown', docSpy)

    // Open the real autocomplete popup so CodeMirror handles the Escape itself.
    view.dispatch({ selection: { anchor: view.state.doc.length } })
    view.focus()
    startCompletion(view)
    await waitForCompletion(view)
    expect(completionStatus(view.state)).toBe('active')

    el('.cm-content').dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true })
    )
    await nextTick()

    // CodeMirror dismissed the popup; the modal and the draft must survive untouched.
    expect(completionStatus(view.state)).not.toBe('active')
    expect(wrapper.emitted('update:open')).toBeUndefined()
    expect(editorExposed(wrapper).getValue()).toBe(HCL)

    // Ordinary keys must not reach the DAG canvas behind the teleported overlay either.
    el('.cm-content').dispatchEvent(
      new KeyboardEvent('keydown', { key: 'a', bubbles: true, cancelable: true })
    )
    await nextTick()
    expect(docSpy).not.toHaveBeenCalled()
    document.removeEventListener('keydown', docSpy)

    // With no popup to dismiss, the same Escape now closes the modal.
    el('.cm-content').dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true })
    )
    await nextTick()
    expect(wrapper.emitted('update:open')?.[0]).toEqual([false])
    wrapper.unmount()
  })
})

describe('NodeDivergeModal keyboard focus containment', () => {
  it('moves focus into the dialog and cycles Tab/Shift+Tab inside it', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())

    // A control behind the overlay that Tab must never reach while the dialog is open.
    const outside = document.createElement('button')
    outside.textContent = 'background control'
    document.body.appendChild(outside)
    outside.focus()
    expect(document.activeElement).toBe(outside)

    const wrapper = await mountModal()
    const panel = el('[data-testid="diverge-panel"]')
    expect(panel.contains(document.activeElement)).toBe(true)

    const focusables = [
      ...panel.querySelectorAll<HTMLElement>('button:not([disabled]), input:not([disabled])')
    ]
    expect(focusables.length).toBeGreaterThan(2)
    const first = focusables[0]
    const last = focusables[focusables.length - 1]

    last.focus()
    last.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Tab', bubbles: true, cancelable: true })
    )
    expect(document.activeElement).toBe(first)

    first.focus()
    first.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Tab', shiftKey: true, bubbles: true, cancelable: true })
    )
    expect(document.activeElement).toBe(last)

    // Tab order never leaves the dialog, so the background control stays unreachable.
    expect(document.activeElement).not.toBe(outside)
    expect(panel.contains(document.activeElement)).toBe(true)

    wrapper.unmount()
    outside.remove()
  })

  it('restores focus to the trigger when the dialog is dismissed', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())

    const trigger = document.createElement('button')
    trigger.textContent = 'diverge'
    document.body.appendChild(trigger)
    trigger.focus()

    const wrapper = mount(NodeDivergeModal, {
      props: { runId: 'run-1', nodeAddr: 'worker.impl', open: false },
      attachTo: document.body
    })
    await flushPromises()

    await wrapper.setProps({ open: true })
    await flushPromises()
    const panel = el('[data-testid="diverge-panel"]')
    expect(panel.contains(document.activeElement)).toBe(true)

    await wrapper.setProps({ open: false })
    await flushPromises()
    expect(document.activeElement).toBe(trigger)

    wrapper.unmount()
    trigger.remove()
  })

  it('keeps a focused symbol capsule inside the dialog when the layout flips to narrow', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const viewport = controllableViewport(false)

    const trigger = document.createElement('button')
    trigger.textContent = 'diverge'
    document.body.appendChild(trigger)
    trigger.focus()

    const wrapper = await mountModal()
    const capsule = el<HTMLButtonElement>('[data-testid="diverge-symbol-sandbox.go_dev"]')
    capsule.focus()
    expect(document.activeElement).toBe(capsule)

    viewport.flip(true)
    await flushPromises()

    // The desktop panel is replaced by the mobile strip, so focus must transfer rather than fall
    // back to <body>, which sits outside the teleported overlay.
    expect(query('[data-testid="diverge-symbol-panel"]')).toBeNull()
    expect(query('[data-testid="diverge-symbol-strip"]')).not.toBeNull()
    const panel = el('[data-testid="diverge-panel"]')
    expect(panel.contains(document.activeElement)).toBe(true)
    expect(document.activeElement).toBe(el('[data-testid="diverge-symbol-sandbox.go_dev"]'))

    // Escape from the transferred focus still reaches the dialog's handler.
    document.activeElement?.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true })
    )
    await flushPromises()
    expect(wrapper.emitted('update:open')?.[0]).toEqual([false])

    await wrapper.setProps({ open: false })
    await flushPromises()
    expect(document.activeElement).toBe(trigger)

    wrapper.unmount()
    trigger.remove()
  })

  it('keeps a focused symbol capsule inside the dialog when the layout flips back to wide', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const viewport = controllableViewport(true)
    const wrapper = await mountModal()

    const capsule = el<HTMLButtonElement>('[data-testid="diverge-symbol-self.qc.criteria"]')
    capsule.focus()
    expect(document.activeElement).toBe(capsule)

    viewport.flip(false)
    await flushPromises()

    expect(query('[data-testid="diverge-symbol-strip"]')).toBeNull()
    expect(query('[data-testid="diverge-symbol-panel"]')).not.toBeNull()
    const panel = el('[data-testid="diverge-panel"]')
    expect(panel.contains(document.activeElement)).toBe(true)
    expect(document.activeElement).toBe(el('[data-testid="diverge-symbol-self.qc.criteria"]'))

    wrapper.unmount()
  })

  it('does not steal focus from a control the operator already reached while HCL loads', async () => {
    const pending = deferred<ReturnType<typeof hclResponse>>()
    apiMocks.getNodeHCL.mockReturnValue(pending.promise)
    const wrapper = await mountModal()

    const cancel = el<HTMLButtonElement>('[data-testid="diverge-cancel-footer"]')
    cancel.focus()
    expect(document.activeElement).toBe(cancel)

    pending.resolve(hclResponse())
    await flushPromises()
    await nextTick()
    await flushPromises()

    const editorHost = el('[data-testid="diverge-editor"]')
    expect(editorHost.contains(document.activeElement)).toBe(false)
    expect(document.activeElement).toBe(cancel)

    wrapper.unmount()
  })

  it('hands focus to the editor while the dialog shell still owns it', async () => {
    const pending = deferred<ReturnType<typeof hclResponse>>()
    apiMocks.getNodeHCL.mockReturnValue(pending.promise)
    const wrapper = await mountModal()

    const panel = el('[data-testid="diverge-panel"]')
    panel.focus()
    expect(document.activeElement).toBe(panel)

    pending.resolve(hclResponse())
    await flushPromises()
    await nextTick()
    await flushPromises()

    expect(el('[data-testid="diverge-editor"]').contains(document.activeElement)).toBe(true)

    wrapper.unmount()
  })
})

describe('NodeDivergeModal lineage badge', () => {
  it('renders the lineage badge only when lineage data exists', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())

    const plain = await mountModal()
    expect(query('[data-testid="lineage-badge"]')).toBeNull()
    plain.unmount()

    const diverged = await mountModal({
      lineage: {
        parent_run_id: 'run-0',
        diverged_from_node: 'worker.impl',
        base_mode: 'work_head'
      }
    })
    const badge = el('[data-testid="lineage-badge"]')
    expect(badge.textContent).toContain('worker.impl')
    expect(badge.textContent).toContain('work_head')
    diverged.unmount()
  })
})

describe('NodeDivergeModal unmount fencing', () => {
  it('drops a launch that resolves after the modal was unmounted', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const pending = deferred<{ run_id: string; diverged_from_node: string }>()
    apiMocks.divergeNode.mockReturnValue(pending.promise)
    const wrapper = await mountModal()

    el<HTMLButtonElement>('[data-testid="diverge-submit"]').click()
    await nextTick()
    wrapper.unmount()

    pending.resolve({ run_id: 'run-detached', diverged_from_node: 'worker.impl' })
    await flushPromises()

    // Leaving Run Detail unmounts the modal without touching `open`, so only the unmount fence
    // stops the completed launch from navigating the operator's new page.
    expect(wrapper.emitted('created')).toBeUndefined()
    expect(wrapper.emitted('update:open')).toBeUndefined()
    expect(routerMocks.navigateTo).not.toHaveBeenCalled()
  })

  it('drops a 422 that arrives after the modal was unmounted', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const pending = deferred<never>()
    apiMocks.divergeNode.mockReturnValue(pending.promise)
    const wrapper = await mountModal()
    const view = viewOf(wrapper)

    el<HTMLButtonElement>('[data-testid="diverge-submit"]').click()
    await nextTick()
    wrapper.unmount()

    pending.reject(
      new ApiError(422, 'invalid override', {
        diagnostics: [{ summary: 'cannot modify terminate_tool_id', line: 3, column: 3 }]
      })
    )
    await flushPromises()

    expect(diagnosticCount(view.state)).toBe(0)
    expect(wrapper.emitted('created')).toBeUndefined()
    expect(routerMocks.navigateTo).not.toHaveBeenCalled()
    expect(query('[data-testid="diverge-diagnostics-stale"]')).toBeNull()
  })
})

describe('NodeDivergeModal draft integrity during a pending launch', () => {
  it('locks the draft while the launch is in flight', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const pending = deferred<{ run_id: string; diverged_from_node: string }>()
    apiMocks.divergeNode.mockReturnValue(pending.promise)
    const wrapper = await mountModal()

    el<HTMLButtonElement>('[data-testid="diverge-submit"]').click()
    await nextTick()
    await nextTick()

    expect(el('.cm-content').getAttribute('contenteditable')).toBe('false')
    expect(el<HTMLButtonElement>('[data-testid="diverge-restore"]').disabled).toBe(true)
    expect(el<HTMLButtonElement>('[data-testid="diverge-symbol-sandbox.go_dev"]').disabled).toBe(
      true
    )

    pending.resolve({ run_id: 'run-locked', diverged_from_node: 'worker.impl' })
    await flushPromises()
    wrapper.unmount()
  })

  it('does not underline a stale revision when a 422 describes an earlier draft', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const pending = deferred<never>()
    apiMocks.divergeNode.mockReturnValue(pending.promise)
    const wrapper = await mountModal()
    const view = viewOf(wrapper)

    el<HTMLButtonElement>('[data-testid="diverge-submit"]').click()
    await nextTick()

    // Even with the UI locked, a programmatic change can move the buffer on before the 422 lands.
    view.dispatch({ changes: { from: view.state.doc.length, insert: '# moved on\n' } })
    await nextTick()

    pending.reject(
      new ApiError(422, 'invalid override', {
        diagnostics: [
          {
            node_addr: 'worker.impl',
            summary: 'cannot modify terminate_tool_id',
            detail: 'remove the attribute',
            line: 3,
            column: 3
          }
        ]
      })
    )
    await flushPromises()

    expect(diagnosticCount(view.state)).toBe(0)
    expect(query('[data-testid="diverge-diagnostics-stale"]')).not.toBeNull()
    expect(el('[data-testid="diverge-error"]').textContent).toContain('invalid override')
    wrapper.unmount()
  })

  it('keeps the posted revision intact when a keyboard undo fires during the launch', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const pending = deferred<{ run_id: string; diverged_from_node: string }>()
    apiMocks.divergeNode.mockReturnValue(pending.promise)
    const wrapper = await mountModal()
    const view = viewOf(wrapper)

    // A dirty draft gives undo a history entry to replay while the launch is in flight.
    view.dispatch({ changes: { from: view.state.doc.length, insert: '# edited\n' } })
    await nextTick()
    const posted = view.state.doc.toString()

    el<HTMLButtonElement>('[data-testid="diverge-submit"]').click()
    await nextTick()
    await nextTick()

    expect(apiMocks.divergeNode).toHaveBeenCalledWith(
      'run-1',
      'worker.impl',
      expect.objectContaining({ inline_hcl: posted })
    )

    // A real Ctrl+Z reaches CodeMirror's keymap: without EditorState.readOnly it rewrites the draft
    // that the launch snapshot was taken from.
    view.focus()
    view.contentDOM.dispatchEvent(
      new KeyboardEvent('keydown', {
        key: 'z',
        code: 'KeyZ',
        ctrlKey: true,
        bubbles: true,
        cancelable: true
      })
    )

    expect(view.state.doc.toString()).toBe(posted)

    pending.resolve({ run_id: 'run-locked', diverged_from_node: 'worker.impl' })
    await flushPromises()
    wrapper.unmount()
  })

  it('cannot apply a completion option while the launch holds the posted revision', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    const pending = deferred<{ run_id: string; diverged_from_node: string }>()
    apiMocks.divergeNode.mockReturnValue(pending.promise)
    const wrapper = await mountModal()
    const view = viewOf(wrapper)

    // A real popup on the fetched block: an explicit completion offers every known symbol.
    const caret = HCL.indexOf('harness = "') + 'harness = "'.length
    view.dispatch({ selection: { anchor: caret } })
    view.focus()
    startCompletion(view)
    await waitForCompletion(view)
    expect(document.body.querySelector('.cm-tooltip-autocomplete li')).not.toBeNull()

    const posted = view.state.doc.toString()
    el<HTMLButtonElement>('[data-testid="diverge-submit"]').click()
    await nextTick()
    await nextTick()

    expect(apiMocks.divergeNode).toHaveBeenCalledWith(
      'run-1',
      'worker.impl',
      expect.objectContaining({ inline_hcl: posted })
    )

    // `@codemirror/autocomplete`'s tooltip applies a completion straight from `mousedown`, which
    // `EditorState.readOnly` does not gate — so the lock must dismiss the popup itself.
    expect(completionStatus(view.state)).toBeNull()
    expect(document.body.querySelector('.cm-tooltip-autocomplete')).toBeNull()
    expect(view.state.doc.toString()).toBe(posted)

    // Even a gesture delivered to a tooltip surface during the render beat stays inert.
    const tooltip = document.createElement('div')
    tooltip.className = 'cm-tooltip-autocomplete'
    const item = document.createElement('li')
    const accepted = vi.fn()
    item.addEventListener('mousedown', accepted)
    tooltip.appendChild(item)
    view.dom.appendChild(tooltip)
    const click = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
    item.dispatchEvent(click)
    expect(accepted).not.toHaveBeenCalled()
    expect(click.defaultPrevented).toBe(true)

    expect(view.state.doc.toString()).toBe(posted)

    pending.resolve({ run_id: 'run-locked', diverged_from_node: 'worker.impl' })
    await flushPromises()
    wrapper.unmount()
  })

  it('keeps the 422 banner when the diagnostics payload is not an array', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    apiMocks.divergeNode.mockRejectedValue(
      new ApiError(422, 'validation failed', { diagnostics: 'invalid' })
    )
    const wrapper = await mountModal()
    const view = viewOf(wrapper)

    await submitAndSettle()

    expect(el('[data-testid="diverge-error"]').textContent).toContain('validation failed')
    expect(diagnosticCount(view.state)).toBe(0)
    expect(query('[data-testid="diverge-diagnostics-stale"]')).toBeNull()
    expect(routerMocks.navigateTo).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('skips a diagnostic entry with malformed coordinates and keeps its valid sibling', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(hclResponse())
    apiMocks.divergeNode.mockRejectedValue(
      new ApiError(422, 'validation failed', {
        diagnostics: [
          { summary: 'bad position', line: 'not a line' },
          { summary: 'valid position', line: 3, column: 3 }
        ]
      })
    )
    const wrapper = await mountModal()
    const view = viewOf(wrapper)

    await submitAndSettle()

    expect(el('[data-testid="diverge-error"]').textContent).toContain('validation failed')
    expect(diagnosticCount(view.state)).toBe(1)
    expect(lintRanges(view.state)).toEqual([{ from: LINE3_FROM, to: LINE3_TO }])
    const messages: string[] = []
    forEachDiagnostic(view.state, (diag) => messages.push(diag.message))
    expect(messages).toEqual(['valid position'])
    expect(query('[data-testid="diverge-diagnostics-stale"]')).toBeNull()
    expect(routerMocks.navigateTo).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})
