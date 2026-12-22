import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import {
  acceptCompletion,
  completionStatus,
  currentCompletions,
  startCompletion
} from '@codemirror/autocomplete'
import { undo, undoDepth } from '@codemirror/commands'
import { Transaction } from '@codemirror/state'
import { foldCode, foldable, forceParsing, unfoldCode } from '@codemirror/language'
import type { EditorView } from '@codemirror/view'
import HclCodeEditor from './HclCodeEditor.vue'

interface EditorExposed {
  getValue(): string
  focus(): void
  setDiagnostics(diags: { summary: string; line?: number; column?: number }[]): void
  reconfigureTheme(mode: 'dark' | 'light'): void
  insertText(text: string): void
  view?: EditorView
}

function expose(wrapper: ReturnType<typeof mount>): EditorExposed {
  return wrapper.vm as unknown as EditorExposed
}

function host(wrapper: ReturnType<typeof mount>): HTMLElement {
  return wrapper.find('.hcl-code-editor').element as HTMLElement
}

async function waitForCompletion(view: EditorView): Promise<void> {
  for (let i = 0; i < 100; i += 1) {
    if (completionStatus(view.state) === 'active') return
    await new Promise((resolve) => setTimeout(resolve, 10))
  }
  throw new Error(`completion never became active: ${completionStatus(view.state)}`)
}

function caretState(view: EditorView): { from: number; to: number; text: string } {
  return {
    from: view.state.selection.main.from,
    to: view.state.selection.main.to,
    text: view.state.doc.toString()
  }
}

/** Deliver a real keyboard event to CodeMirror's content DOM so its keymap runs as it does live. */
function pressKey(view: EditorView, key: string, mods: { ctrlKey?: boolean; shiftKey?: boolean } = {}): void {
  view.contentDOM.dispatchEvent(
    new KeyboardEvent('keydown', {
      key,
      code: `Key${key.toUpperCase()}`,
      bubbles: true,
      cancelable: true,
      ...mods
    })
  )
}

beforeEach(() => {
  document.documentElement.dataset.theme = 'dark'
})

afterEach(() => {
  delete document.documentElement.dataset.theme
  document.body.innerHTML = ''
})

describe('HclCodeEditor', () => {
  it('mounts with modelValue and round-trips getValue', async () => {
    const wrapper = mount(HclCodeEditor, {
      props: { modelValue: 'worker "impl" {\n  sandbox = "base"\n}\n' }
    })
    await wrapper.vm.$nextTick()

    expect(expose(wrapper).getValue()).toBe('worker "impl" {\n  sandbox = "base"\n}\n')
    expect(wrapper.find('.cm-editor').exists()).toBe(true)
    wrapper.unmount()
  })

  it('applies diagnostics without throwing', async () => {
    const wrapper = mount(HclCodeEditor, { props: { modelValue: 'a\nb\n' } })
    expect(() =>
      expose(wrapper).setDiagnostics([{ summary: 'bad', line: 1, column: 1 }])
    ).not.toThrow()
    wrapper.unmount()
  })

  it('reconfigures the theme without recreating the view', async () => {
    const wrapper = mount(HclCodeEditor, { props: { modelValue: 'keep me' } })
    const dom = wrapper.find('.cm-editor').element

    expose(wrapper).reconfigureTheme('light')

    expect(wrapper.find('.cm-editor').element).toBe(dom)
    expect(expose(wrapper).getValue()).toBe('keep me')
    wrapper.unmount()
  })

  it('emits update:modelValue when the document changes', async () => {
    const wrapper = mount(HclCodeEditor, { props: { modelValue: 'a' } })
    const view = expose(wrapper).view
    view?.dispatch({ changes: { from: 1, insert: 'b' } })
    await wrapper.vm.$nextTick()
    expect(wrapper.emitted('update:modelValue')?.at(-1)?.[0]).toBe('ab')
    wrapper.unmount()
  })

  it('follows the root data-theme when no theme prop is given, preserving the draft', async () => {
    const wrapper = mount(HclCodeEditor, {
      props: { modelValue: 'worker "impl" {}\n' },
      attachTo: document.body
    })
    await flushPromises()
    expect(host(wrapper).dataset.editorTheme).toBe('dark')

    const view = expose(wrapper).view as EditorView
    view.dispatch({ changes: { from: view.state.doc.length, insert: '# draft' } })
    view.dispatch({ selection: { anchor: 4 } })
    const edited = caretState(view)
    const dom = wrapper.find('.cm-editor').element

    document.documentElement.dataset.theme = 'light'
    await flushPromises()

    expect(host(wrapper).dataset.editorTheme).toBe('light')
    expect(wrapper.find('.cm-editor').element).toBe(dom)
    expect(caretState(view)).toEqual(edited)
    wrapper.unmount()
  })

  it('lets an explicit theme prop win over the root and survive root flips', async () => {
    const wrapper = mount(HclCodeEditor, {
      props: { modelValue: 'keep me', theme: 'light' },
      attachTo: document.body
    })
    await flushPromises()
    expect(host(wrapper).dataset.editorTheme).toBe('light')

    document.documentElement.dataset.theme = 'light'
    await flushPromises()
    expect(host(wrapper).dataset.editorTheme).toBe('light')

    document.documentElement.dataset.theme = 'dark'
    await flushPromises()
    expect(host(wrapper).dataset.editorTheme).toBe('light')
    expect(expose(wrapper).getValue()).toBe('keep me')
    wrapper.unmount()
  })

  it('reconfigures instantly when the theme prop changes, keeping document and history', async () => {
    const wrapper = mount(HclCodeEditor, {
      props: { modelValue: 'worker "impl" {}\n', theme: 'dark' },
      attachTo: document.body
    })
    await flushPromises()
    const view = expose(wrapper).view as EditorView
    view.dispatch({ changes: { from: view.state.doc.length, insert: '# typed' } })
    const dom = wrapper.find('.cm-editor').element

    await wrapper.setProps({ theme: 'light' })
    await nextTick()

    expect(host(wrapper).dataset.editorTheme).toBe('light')
    expect(wrapper.find('.cm-editor').element).toBe(dom)
    expect(expose(wrapper).getValue()).toBe('worker "impl" {}\n# typed')
    wrapper.unmount()
  })

  it('lets an explicit theme prop outrank an imperative reconfigureTheme call', async () => {
    const wrapper = mount(HclCodeEditor, {
      props: { modelValue: 'keep me', theme: 'light' },
      attachTo: document.body
    })
    await flushPromises()
    const themedClass = wrapper.find('.cm-editor').element.className
    expect(host(wrapper).dataset.editorTheme).toBe('light')

    // Root and imperative mode both say dark; the prop still decides the applied theme.
    expose(wrapper).reconfigureTheme('dark')
    await nextTick()

    expect(host(wrapper).dataset.editorTheme).toBe('light')
    expect(wrapper.find('.cm-editor').element.className).toBe(themedClass)
    expect(expose(wrapper).getValue()).toBe('keep me')

    // With the prop removed the recorded imperative mode takes over the light root.
    document.documentElement.dataset.theme = 'light'
    await flushPromises()
    await wrapper.setProps({ theme: undefined })
    await nextTick()

    expect(host(wrapper).dataset.editorTheme).toBe('dark')
    expect(wrapper.find('.cm-editor').element.className).not.toBe(themedClass)
    wrapper.unmount()
  })

  it('keeps undo history working across a theme reconfigure', async () => {
    const wrapper = mount(HclCodeEditor, {
      props: { modelValue: 'worker "impl" {}\n', theme: 'dark' },
      attachTo: document.body
    })
    await flushPromises()
    const view = expose(wrapper).view as EditorView

    view.dispatch({ changes: { from: view.state.doc.length, insert: '# typed' } })
    expect(undoDepth(view.state)).toBeGreaterThan(0)
    expect(view.state.doc.toString()).toBe('worker "impl" {}\n# typed')

    await wrapper.setProps({ theme: 'light' })
    await nextTick()
    expect(host(wrapper).dataset.editorTheme).toBe('light')

    // A real undo proves the history survived the theme Compartment reconfigure.
    expect(undo(view)).toBe(true)
    expect(view.state.doc.toString()).toBe('worker "impl" {}\n')
    wrapper.unmount()
  })

  it('blocks editing commands while readonly and restores them when unlocked', async () => {
    const wrapper = mount(HclCodeEditor, {
      props: { modelValue: 'worker "impl" {}\n' },
      attachTo: document.body
    })
    await flushPromises()
    const view = expose(wrapper).view as EditorView

    view.dispatch({ changes: { from: view.state.doc.length, insert: '# draft\n' } })
    const edited = view.state.doc.toString()
    expect(undoDepth(view.state)).toBeGreaterThan(0)

    // DOM editability alone is not enough: the readOnly state facet must stop commands too.
    await wrapper.setProps({ readonly: true })
    await nextTick()
    view.focus()
    pressKey(view, 'z', { ctrlKey: true })
    expect(view.state.doc.toString()).toBe(edited)
    expect(undoDepth(view.state)).toBeGreaterThan(0)

    // The freeze is scoped to the readonly window, so history still works afterwards.
    await wrapper.setProps({ readonly: false })
    await nextTick()
    view.focus()
    pressKey(view, 'z', { ctrlKey: true })
    expect(view.state.doc.toString()).toBe('worker "impl" {}\n')
    wrapper.unmount()
  })

  it('dismisses an open completion popup and refuses pointer acceptance once locked', async () => {
    const wrapper = mount(HclCodeEditor, {
      props: {
        modelValue: 'worker "impl" {\n  sandbox = sandbox.\n}\n',
        symbols: { sandboxes: ['sandbox.go_dev'] }
      },
      attachTo: document.body
    })
    await flushPromises()
    const view = expose(wrapper).view as EditorView
    const caret = view.state.doc.toString().indexOf('sandbox.\n') + 'sandbox.'.length
    view.dispatch({ selection: { anchor: caret } })
    view.focus()
    startCompletion(view)
    await waitForCompletion(view)

    const option = document.body.querySelector('.cm-tooltip-autocomplete li')
    expect(option).not.toBeNull()
    const before = view.state.doc.toString()

    await wrapper.setProps({ readonly: true })
    await nextTick()
    await flushPromises()

    // Locking closes the completion state, so the popup — and its pointer-accept handler — is gone.
    // Without this, `applyCompletion` (invoked straight from the tooltip's `mousedown`) rewrites the
    // frozen draft even though `EditorState.readOnly` is true.
    expect(completionStatus(view.state)).toBeNull()
    expect(document.body.querySelector('.cm-tooltip-autocomplete')).toBeNull()
    expect(view.state.doc.toString()).toBe(before)

    // No new popup can be opened while locked: the completion source declines.
    startCompletion(view)
    for (let i = 0; i < 50 && completionStatus(view.state) === 'pending'; i += 1) {
      await new Promise((resolve) => setTimeout(resolve, 10))
    }
    expect(completionStatus(view.state)).toBeNull()
    expect(currentCompletions(view.state)).toEqual([])

    // Defence in depth for the render beat between the state change and the tooltip unmount: a
    // pointer gesture on the tooltip surface is swallowed by the capture-phase guard.
    const tooltip = document.createElement('div')
    tooltip.className = 'cm-tooltip-autocomplete'
    const list = document.createElement('ul')
    const item = document.createElement('li')
    const accepted = vi.fn()
    item.addEventListener('mousedown', accepted)
    list.appendChild(item)
    tooltip.appendChild(list)
    view.dom.appendChild(tooltip)

    const lockedEvent = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
    item.dispatchEvent(lockedEvent)
    expect(accepted).not.toHaveBeenCalled()
    expect(lockedEvent.defaultPrevented).toBe(true)

    // The freeze is scoped to the pending window: unlocked, the same gesture passes through and a
    // popup can be opened again.
    await wrapper.setProps({ readonly: false })
    await nextTick()
    const unlockedEvent = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
    item.dispatchEvent(unlockedEvent)
    expect(accepted).toHaveBeenCalledTimes(1)
    expect(unlockedEvent.defaultPrevented).toBe(false)

    view.focus()
    startCompletion(view)
    await waitForCompletion(view)
    expect(currentCompletions(view.state).map((c) => c.label)).toContain('sandbox.go_dev')
    wrapper.unmount()
  })

  it('offers the contract-shaped symbols in the real autocomplete popup', async () => {
    const wrapper = mount(HclCodeEditor, {
      props: {
        modelValue: 'worker "impl" {\n  sandbox = sandbox.\n}\n',
        symbols: {
          sandboxes: ['sandbox.go_dev'],
          tools: ['go_tool.submit_slice_plan.id'],
          self_attrs: ['self.qc.criteria']
        }
      },
      attachTo: document.body
    })
    await flushPromises()

    const view = expose(wrapper).view as EditorView
    const caret = view.state.doc.toString().indexOf('sandbox.\n') + 'sandbox.'.length
    view.dispatch({ selection: { anchor: caret } })
    view.focus()
    startCompletion(view)
    // The completion plugin resolves sources off a timer, so a microtask flush is not enough.
    await waitForCompletion(view)

    expect(currentCompletions(view.state).map((c) => c.label)).toContain('sandbox.go_dev')
    expect(
      document.body.querySelector('.cm-tooltip-autocomplete')?.textContent
    ).toContain('sandbox.go_dev')

    // Accepting is ignored until the configured `interactionDelay` has elapsed since opening.
    await new Promise((resolve) => setTimeout(resolve, 100))
    expect(acceptCompletion(view)).toBe(true)
    expect(caretState(view).text).toContain('sandbox = sandbox.go_dev')
    wrapper.unmount()
  })

  it('opens matching symbol suggestions from a typed prefix, without manual invocation', async () => {
    const wrapper = mount(HclCodeEditor, {
      props: {
        modelValue: 'worker "impl" {\n  sandbox = \n}\n',
        symbols: { sandboxes: ['sandbox.go_dev'], tools: ['go_tool.submit_slice_plan.id'] }
      },
      attachTo: document.body
    })
    await flushPromises()

    const view = expose(wrapper).view as EditorView
    const caret = view.state.doc.toString().indexOf('sandbox = \n') + 'sandbox = '.length
    view.dispatch({ selection: { anchor: caret } })
    view.focus()
    expect(completionStatus(view.state)).not.toBe('active')

    // A genuine typed insert annotated the way DOM input is, and never `startCompletion()`.
    view.dispatch({
      changes: { from: caret, insert: 'sandbox.' },
      selection: { anchor: caret + 'sandbox.'.length },
      annotations: Transaction.userEvent.of('input.type')
    })
    await waitForCompletion(view)

    expect(completionStatus(view.state)).toBe('active')
    expect(currentCompletions(view.state).map((completion) => completion.label)).toContain(
      'sandbox.go_dev'
    )
    expect(document.body.querySelector('.cm-tooltip-autocomplete')?.textContent).toContain(
      'sandbox.go_dev'
    )

    // The popup replaces only the typed prefix with the fully qualified reference.
    await new Promise((resolve) => setTimeout(resolve, 100))
    expect(acceptCompletion(view)).toBe(true)
    expect(expose(wrapper).getValue()).toBe('worker "impl" {\n  sandbox = sandbox.go_dev\n}\n')
    wrapper.unmount()
  })
})

describe('HclCodeEditor code affordances', () => {
  const BLOCK = 'worker "impl" {\n  sandbox = "base"\n  tools {\n    go = "x"\n  }\n}\n'

  function renderedLines(): string[] {
    return [...document.querySelectorAll('.cm-line')].map((node) => node.textContent ?? '')
  }

  it('renders a line number for every line of the document', async () => {
    const wrapper = mount(HclCodeEditor, { props: { modelValue: BLOCK }, attachTo: document.body })
    await flushPromises()
    const view = expose(wrapper).view as EditorView

    // The first gutter element is CodeMirror's invisible width probe, not a line number.
    const cells = [...document.querySelectorAll('.cm-lineNumbers .cm-gutterElement')].map(
      (node) => node.textContent ?? ''
    )
    expect(cells.slice(1)).toEqual(['1', '2', '3', '4', '5', '6', '7'])
    expect(cells.at(-1)).toBe(String(view.state.doc.lines))
    wrapper.unmount()
  })

  it('folds and unfolds an HCL block using the grammar fold ranges', async () => {
    const wrapper = mount(HclCodeEditor, { props: { modelValue: BLOCK }, attachTo: document.body })
    await flushPromises()
    const view = expose(wrapper).view as EditorView
    const opener = view.state.doc.line(1)

    // The initial parse has a 20ms budget; finish it deterministically before checking folds.
    expect(forceParsing(view, view.state.doc.length, 1000)).toBe(true)

    // Folding comes from the HCL grammar's own block ranges, not from a generic heuristic.
    expect(foldable(view.state, opener.from, opener.to)).not.toBeNull()
    expect(renderedLines()).toContain('    go = "x"')

    view.dispatch({ selection: { anchor: opener.from + 1 } })
    expect(foldCode(view)).toBe(true)
    await flushPromises()

    expect(renderedLines()).toEqual(['worker "impl" {…}', ''])
    expect(renderedLines()).not.toContain('    go = "x"')

    expect(unfoldCode(view)).toBe(true)
    await flushPromises()
    expect(renderedLines()).toEqual([
      'worker "impl" {',
      '  sandbox = "base"',
      '  tools {',
      '    go = "x"',
      '  }',
      '}',
      ''
    ])
    wrapper.unmount()
  })

  it('decorates the matching brace pair and nothing for an unmatched bracket', async () => {
    const wrapper = mount(HclCodeEditor, { props: { modelValue: BLOCK }, attachTo: document.body })
    await flushPromises()
    const view = expose(wrapper).view as EditorView

    view.dispatch({ selection: { anchor: BLOCK.indexOf('{') + 1 } })
    await flushPromises()
    const matched = [...document.querySelectorAll('.cm-matchingBracket')].map(
      (node) => node.textContent
    )
    expect(matched.sort()).toEqual(['{', '}'].sort())
    wrapper.unmount()

    const lone = mount(HclCodeEditor, { props: { modelValue: 'sandbox = "x"\n{\n' }, attachTo: document.body })
    await flushPromises()
    const loneView = expose(lone).view as EditorView
    loneView.dispatch({ selection: { anchor: 'sandbox = "x"\n{'.length } })
    await flushPromises()
    expect(document.querySelectorAll('.cm-matchingBracket')).toHaveLength(0)
    lone.unmount()
  })
})
