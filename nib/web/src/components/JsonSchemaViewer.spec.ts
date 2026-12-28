import { mount, type VueWrapper } from '@vue/test-utils'
import { describe, expect, it, onTestFinished } from 'vitest'
import JsonSchemaViewer from './JsonSchemaViewer.vue'

function render(schema: unknown, options: { title?: string; maxDepth?: number } = {}) {
  const wrapper = mount(JsonSchemaViewer, { props: { schema, ...options } })
  onTestFinished(() => wrapper.unmount())
  return wrapper
}

function toggle(wrapper: VueWrapper, label: string) {
  const button = wrapper.findAll('button').find((item) => item.text().trim() === label)
  expect(button, label).toBeDefined()
  return button!.trigger('click')
}

const property = (depth: number) => `node_${String(depth).padStart(2, '0')}`

function branch(depth: number): unknown {
  return { type: 'object', properties: { [property(depth)]: depth === 20 ? { type: 'string' } : branch(depth + 1) } }
}

describe('JsonSchemaViewer', () => {
  it('renders recursive property metadata, required fields and a union type', () => {
    const wrapper = render({
      type: 'object',
      properties: {
        parameters: {
          type: 'object', required: ['flavor'],
          properties: {
            flavor: { type: ['string', 'null'], description: 'Flavor selection', enum: ['mint', 'rose'], default: 'rose' },
            optionalTag: { type: 'integer' },
          },
        },
      },
    }, { title: 'Payload contract' })

    expect(wrapper.text()).toContain('Payload contract')
    const parent = wrapper.get('[data-property="parameters"]')
    const required = parent.get('[data-property="flavor"]')
    expect(required.text()).toMatch(/string.*null/s)
    expect(required.text()).toMatch(/required/i)
    expect(required.text()).toContain('Flavor selection')
    expect(required.text()).toMatch(/enum.*mint.*rose/is)
    expect(required.text()).toMatch(/default.*rose/is)
    const optional = parent.get('[data-property="optionalTag"]')
    expect(optional.text()).toContain('integer')
    expect(optional.text()).not.toMatch(/required/i)
  })

  it('distinguishes true and false schemas and shows false array items', async () => {
    const wrapper = render(true)
    expect(wrapper.text()).toMatch(/\btrue\b/i)
    await wrapper.setProps({ schema: false })
    expect(wrapper.text()).toMatch(/\bfalse\b/i)
    expect(wrapper.text()).not.toMatch(/\btrue\b/i)
    await wrapper.setProps({ schema: { type: 'array', items: false } })
    expect(wrapper.text()).toMatch(/items.*\bfalse\b/is)
    expect(wrapper.text()).toContain('array')
  })

  it('keeps the required badge on boolean property schemas', () => {
    const wrapper = render({
      type: 'object',
      required: ['config'],
      properties: { config: true, optional: false },
    })
    const config = wrapper.get('[data-property="config"]')
    const optional = wrapper.get('[data-property="optional"]')
    expect(config.text()).toContain('boolean schema: true')
    expect(optional.text()).toContain('boolean schema: false')
    expect(config.get('.schema-required').text()).toMatch(/required/i)
    expect(optional.find('.schema-required').exists()).toBe(false)
  })

  it('safely presents a fallback for null, undefined, and non-schema scalars', async () => {
    const wrapper = render(null)
    for (const schema of [null, undefined, 42, 'not a schema']) {
      await wrapper.setProps({ schema })
      expect(wrapper.get('[data-testid="schema-fallback"]').text()).not.toBe('')
    }
  })

  it('summarizes the composition keywords and named definitions separately', () => {
    const wrapper = render({
      oneOf: [{ type: 'string' }, { type: 'integer' }],
      anyOf: [{ const: 1 }],
      allOf: [{ minLength: 2 }, { maxLength: 9 }, { pattern: '^a' }],
      $defs: { location: { type: 'string' }, countLimit: { type: 'integer' } },
    })
    for (const [keyword, alternatives] of [['oneOf', 2], ['anyOf', 1], ['allOf', 3]] as const) {
      const summary = wrapper.get(`[data-keyword="${keyword}"]`)
      expect(summary.text()).toContain(keyword)
      expect(summary.text()).toMatch(new RegExp(`\\b${alternatives}\\b`))
    }
    const definitions = wrapper.get('[data-keyword="$defs"]')
    expect(definitions.text()).toContain('location')
    expect(definitions.text()).toContain('countLimit')
  })

  // Probe 1: Toggle both modes and restore the tree.
  // Probe 2: The depth ceiling bounds recursion; there is no shared entity store.
  // Probe 3: Rendered nodes and text are the independent oracle.
  // Probe 4: Prop updates replace the previous render.
  // Probe 5: Real mount renders untrusted strings in both modes.
  describe('Adversarial', () => {
    it('defaults to depth 8 and clamps below 1 and above 16', async () => {
      const wrapper = render(branch(1))
      for (const [maxDepth, last] of [[undefined, 8], [-4, 1], [3, 3], [99, 16]] as const) {
        await wrapper.setProps({ maxDepth })
        expect(wrapper.text()).toContain(property(last))
        expect(wrapper.text()).not.toContain(property(last + 1))
        expect(wrapper.text()).toMatch(/truncat|maximum depth|depth limit/i)
      }
    })

    it('toggles to exact two-space JSON and treats markup as text in both modes', async () => {
      const markup = '<em data-fixture="schema-text">example</em>'
      const schema = { properties: { [markup]: { type: 'string', description: markup, default: markup } } }
      const wrapper = render(schema)
      expect(wrapper.text()).toContain(markup)
      expect(wrapper.find('[data-fixture="schema-text"]').exists()).toBe(false)
      expect(wrapper.find('pre code').exists()).toBe(false)

      await toggle(wrapper, 'Raw JSON')
      const raw = wrapper.get('pre code')
      expect(raw.element.textContent).toBe(JSON.stringify(schema, null, 2))
      expect(raw.element.childElementCount).toBe(0)

      await toggle(wrapper, 'Tree')
      expect(wrapper.find('pre code').exists()).toBe(false)
      expect(wrapper.text()).toContain(markup)
      expect(wrapper.find('[data-fixture="schema-text"]').exists()).toBe(false)
    })
  })
})
