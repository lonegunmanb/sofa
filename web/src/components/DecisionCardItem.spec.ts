import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import DecisionCardItem from './DecisionCardItem.vue'
import type { DecisionCard, RespondDecisionPayload, TrapOption } from '../api/types'

function requestCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return {
    card_id: 'dec-custom-1',
    run_id: 'run-custom',
    node_addr: 'worker.a',
    epoch: 2,
    kind: 'request_decision',
    status: 'PENDING',
    question: 'Which parser should the worker use?',
    options: ['Option A', 'Option B'],
    recommended: 'Option A',
    created_at: '2026-12-05T10:00:00Z',
    updated_at: '2026-12-05T10:00:00Z',
    ...overrides
  }
}

function trapHumanCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return {
    card_id: 'dec-trap-custom-1',
    run_id: 'run-custom',
    node_addr: 'worker.a',
    epoch: 2,
    kind: 'trap_human',
    status: 'PENDING',
    question: 'Ship this revision?',
    trap_type: 'human',
    trap_name: 'review',
    trap_options: [
      { id: 'approve', label: 'Approve' },
      { id: 'reject', label: 'Reject', require_feedback: true }
    ],
    created_at: '2026-12-05T10:00:00Z',
    updated_at: '2026-12-05T10:00:00Z',
    ...overrides
  }
}

function trapPRClosedCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return {
    card_id: 'dec-pr-custom-1',
    run_id: 'run-custom',
    node_addr: 'worker.a',
    epoch: 3,
    kind: 'trap_pr_closed',
    status: 'PENDING',
    question: 'GitHub PR #42 was closed without being merged: continue or abort?',
    options: ['continue_rework', 'abort_run'],
    trap_options: [
      { id: 'continue_rework', label: 'Continue with another rework round' },
      { id: 'abort_run', label: 'Abort the run' }
    ],
    created_at: '2026-12-05T10:00:00Z',
    updated_at: '2026-12-05T10:00:00Z',
    ...overrides
  }
}

function emittedPayload(wrapper: ReturnType<typeof mount>): {
  cardId: string
  payload: RespondDecisionPayload
} {
  const emitted = wrapper.emitted('respond') as unknown as
    | Array<[string, RespondDecisionPayload]>
    | undefined
  expect(emitted).toBeTruthy()
  const [cardId, payload] = emitted![0]
  return { cardId, payload }
}

describe('DecisionCardItem custom answer', () => {
  it('appends Other (Custom answer) after the declared options and keeps the default selection', () => {
    const wrapper = mount(DecisionCardItem, { props: { card: requestCard() } })

    const optionA = wrapper.find('[data-testid="trap-option-dec-custom-1-Option A"]')
    const optionB = wrapper.find('[data-testid="trap-option-dec-custom-1-Option B"]')
    expect(optionA.exists()).toBe(true)
    expect(optionB.exists()).toBe(true)
    expect((optionA.element as HTMLInputElement).checked).toBe(true)
    expect((optionB.element as HTMLInputElement).checked).toBe(false)

    const custom = wrapper.find('[data-testid="decision-option-custom-dec-custom-1"]')
    expect(custom.exists()).toBe(true)
    expect(custom.attributes('value')).toBe('__sofa_custom__')
    const customLabel = wrapper.find('[data-testid="decision-option-custom-label-dec-custom-1"]')
    expect(customLabel.text()).toBe('Other (Custom answer)')

    // The custom option is the last entry of the radio list.
    const radios = wrapper.findAll('input[type="radio"]')
    expect(radios[radios.length - 1].attributes('data-testid')).toBe(
      'decision-option-custom-dec-custom-1'
    )
  })

  it('blocks submission and hints while a custom answer is blank, then emits a pure custom payload', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: requestCard() } })

    await wrapper.find('[data-testid="decision-option-custom-dec-custom-1"]').setValue()
    const submit = wrapper.find('[data-testid="submit-decision-dec-custom-1"]')
    expect(submit.attributes('disabled')).toBeDefined()
    const hint = wrapper.find('[data-testid="custom-answer-required-dec-custom-1"]')
    expect(hint.exists()).toBe(true)
    expect(hint.text()).toBe('Please enter your custom answer before submitting.')
    expect(wrapper.find('[data-testid="feedback-required-dec-custom-1"]').exists()).toBe(false)
    expect(wrapper.emitted('respond')).toBeFalsy()

    await wrapper
      .find('[data-testid="feedback-dec-custom-1"]')
      .setValue('Neither A nor B; use streaming parser')
    expect(submit.attributes('disabled')).toBeUndefined()
    expect(wrapper.find('[data-testid="custom-answer-required-dec-custom-1"]').exists()).toBe(
      false
    )

    await submit.trigger('click')
    const { cardId, payload } = emittedPayload(wrapper)
    expect(cardId).toBe('dec-custom-1')
    expect(payload.run_id).toBe('run-custom')
    expect(payload.node_addr).toBe('worker.a')
    expect(payload.selected_option).toBeUndefined()
    expect(payload.answer_text).toBe('Neither A nor B; use streaming parser')
  })

  it('keeps the declared-option payload semantics for non-trap cards', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: requestCard() } })

    await wrapper.find('[data-testid="trap-option-dec-custom-1-Option B"]').setValue()
    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')

    const { payload } = emittedPayload(wrapper)
    expect(payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      selected_option: 'Option B',
      answer_text: ''
    })
  })
})

describe('DecisionCardItem custom answer trap red line', () => {
  it('never renders the custom option or hint for trap_human and keeps require_feedback blocking', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: trapHumanCard() } })

    expect(wrapper.find('[data-testid="decision-option-custom-dec-trap-custom-1"]').exists()).toBe(
      false
    )
    expect(
      wrapper.find('[data-testid="decision-option-custom-label-dec-trap-custom-1"]').exists()
    ).toBe(false)
    expect(wrapper.find('[data-testid="custom-answer-required-dec-trap-custom-1"]').exists()).toBe(
      false
    )

    await wrapper.find('[data-testid="trap-option-dec-trap-custom-1-reject"]').setValue()
    const submit = wrapper.find('[data-testid="submit-decision-dec-trap-custom-1"]')
    expect(submit.attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-testid="feedback-required-dec-trap-custom-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="custom-answer-required-dec-trap-custom-1"]').exists()).toBe(
      false
    )

    await wrapper.find('[data-testid="feedback-dec-trap-custom-1"]').setValue('needs another pass')
    expect(submit.attributes('disabled')).toBeUndefined()
    await submit.trigger('click')

    const { payload } = emittedPayload(wrapper)
    expect(payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      selected_option: 'reject',
      answer_text: 'needs another pass'
    })
  })

  it('never renders the custom option for trap_pr_closed', () => {
    const wrapper = mount(DecisionCardItem, { props: { card: trapPRClosedCard() } })

    expect(wrapper.find('[data-testid="decision-option-custom-dec-pr-custom-1"]').exists()).toBe(
      false
    )
    expect(
      wrapper.find('[data-testid="decision-option-custom-label-dec-pr-custom-1"]').exists()
    ).toBe(false)
    expect(wrapper.find('[data-testid="pr-action-dec-pr-custom-1-abort_run"]').exists()).toBe(true)
  })
})

describe('DecisionCardItem read-only outcome summary', () => {
  it('renders the answered option and note without the submit form', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          status: 'ANSWERED',
          selected_option: 'Option B',
          answer_text: 'Ship it once the smoke test passes',
          answered_at: '2026-12-05T11:00:00Z'
        })
      }
    })

    const summary = wrapper.find('[data-testid="decision-answered-summary-dec-custom-1"]')
    expect(summary.exists()).toBe(true)
    expect(summary.text()).toContain('Option B')
    expect(summary.text()).toContain('Ship it once the smoke test passes')
    expect(summary.text()).not.toContain('Custom answer')
    expect(wrapper.find('[data-testid="submit-decision-dec-custom-1"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="feedback-dec-custom-1"]').exists()).toBe(false)
  })

  it('renders an explicit Custom answer badge and text for pure custom answers', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          status: 'ANSWERED',
          selected_option: '',
          answer_text: 'Use plan C'
        })
      }
    })

    const summary = wrapper.find('[data-testid="decision-answered-summary-dec-custom-1"]')
    expect(summary.exists()).toBe(true)
    expect(summary.text()).toContain('Custom answer')
    expect(summary.text()).toContain('Use plan C')
    expect(wrapper.find('[data-testid="submit-decision-dec-custom-1"]').exists()).toBe(false)
  })

  it('renders the invalidated reason and preserves artifact rendering', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          status: 'INVALIDATED',
          invalidated_reason: 'Epoch 2 was superseded before approval',
          artifacts: [
            {
              id: 'art-md',
              name: 'summary.md',
              type: 'file',
              rel_path: 'summary.md',
              container_path: '/workspace/summary.md',
              blob_key: 'art-md',
              sha256: 'sha-md',
              size_bytes: 12
            }
          ]
        })
      }
    })

    const summary = wrapper.find('[data-testid="decision-invalidated-summary-dec-custom-1"]')
    expect(summary.exists()).toBe(true)
    expect(summary.text()).toContain('Epoch 2 was superseded before approval')
    expect(wrapper.find('[data-testid="submit-decision-dec-custom-1"]').exists()).toBe(false)
    expect(wrapper.findAll('button').some((btn) => btn.text().includes('Preview summary.md'))).toBe(
      true
    )
  })
})

describe('DecisionCardItem sentinel collision', () => {
  it('distinguishes a declared option literally named __sofa_custom__ from custom mode', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          card_id: 'dec-sentinel-1',
          options: ['__sofa_custom__', 'Option B'],
          recommended: '__sofa_custom__'
        })
      }
    })

    const declared = wrapper.find('[data-testid="trap-option-dec-sentinel-1-__sofa_custom__"]')
    expect(declared.exists()).toBe(true)
    expect((declared.element as HTMLInputElement).checked).toBe(true)
    expect(wrapper.find('[data-testid="custom-answer-required-dec-sentinel-1"]').exists()).toBe(
      false
    )

    const submit = wrapper.find('[data-testid="submit-decision-dec-sentinel-1"]')
    expect(submit.attributes('disabled')).toBeUndefined()
    await submit.trigger('click')

    expect(emittedPayload(wrapper).payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      selected_option: '__sofa_custom__',
      answer_text: ''
    })

    // Selecting the "Other (Custom answer)" radio must be a distinct state, not the declared
    // option with the same literal id.
    await wrapper.find('[data-testid="decision-option-custom-dec-sentinel-1"]').setValue()
    expect((declared.element as HTMLInputElement).checked).toBe(false)
    expect(wrapper.find('[data-testid="custom-answer-required-dec-sentinel-1"]').exists()).toBe(
      true
    )
    expect(submit.attributes('disabled')).toBeDefined()

    await wrapper
      .find('[data-testid="feedback-dec-sentinel-1"]')
      .setValue('  Use the streaming parser  ')
    expect(wrapper.find('[data-testid="custom-answer-required-dec-sentinel-1"]').exists()).toBe(
      false
    )
    await submit.trigger('click')

    const emitted = wrapper.emitted('respond') as unknown as Array<
      [string, RespondDecisionPayload]
    >
    expect(emitted).toHaveLength(2)
    expect(emitted[1][1]).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      selected_option: undefined,
      answer_text: 'Use the streaming parser'
    })

    // Switching back to the declared option restores declared-choice behaviour.
    await declared.setValue()
    expect(wrapper.find('[data-testid="custom-answer-required-dec-sentinel-1"]').exists()).toBe(
      false
    )
    await submit.trigger('click')
    const afterSwitchBack = wrapper.emitted('respond') as unknown as Array<
      [string, RespondDecisionPayload]
    >
    expect(afterSwitchBack[2][1].selected_option).toBe('__sofa_custom__')
  })
})

describe('DecisionCardItem answer text whitespace invariants', () => {
  it('rejects a whitespace-only custom answer and emits nothing', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: requestCard() } })

    await wrapper.find('[data-testid="decision-option-custom-dec-custom-1"]').setValue()
    await wrapper.find('[data-testid="feedback-dec-custom-1"]').setValue('   \n\t  ')

    expect(wrapper.find('[data-testid="custom-answer-required-dec-custom-1"]').exists()).toBe(true)
    const submit = wrapper.find('[data-testid="submit-decision-dec-custom-1"]')
    expect(submit.attributes('disabled')).toBeDefined()

    await submit.trigger('click')
    expect(wrapper.emitted('respond')).toBeFalsy()
  })

  it('trims a padded custom answer before emitting it', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: requestCard() } })

    await wrapper.find('[data-testid="decision-option-custom-dec-custom-1"]').setValue()
    await wrapper.find('[data-testid="feedback-dec-custom-1"]').setValue('  Use plan C  ')
    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')

    const { payload } = emittedPayload(wrapper)
    expect(payload.selected_option).toBeUndefined()
    expect(payload.answer_text).toBe('Use plan C')
  })

  it('preserves surrounding whitespace on a declared-option note', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: requestCard() } })

    await wrapper.find('[data-testid="trap-option-dec-custom-1-Option A"]').setValue()
    await wrapper.find('[data-testid="feedback-dec-custom-1"]').setValue('  keep spaces  ')
    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')

    const { payload } = emittedPayload(wrapper)
    expect(payload.selected_option).toBe('Option A')
    expect(payload.answer_text).toBe('  keep spaces  ')
  })
})

describe('DecisionCardItem default option resolution', () => {
  const labeledOptions: TrapOption[] = [
    { id: 'approve', label: 'Approve' },
    { id: 'rework', label: 'Request rework' }
  ]

  it('pre-selects a recommended option that is not the first one', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          card_id: 'dec-recommended-2',
          options: undefined,
          trap_options: labeledOptions,
          recommended: 'rework'
        })
      }
    })

    const first = wrapper.find('[data-testid="trap-option-dec-recommended-2-approve"]')
    const second = wrapper.find('[data-testid="trap-option-dec-recommended-2-rework"]')
    expect((first.element as HTMLInputElement).checked).toBe(false)
    expect((second.element as HTMLInputElement).checked).toBe(true)
  })

  it('falls back to the first option when no recommendation matches', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          card_id: 'dec-recommended-3',
          options: undefined,
          trap_options: labeledOptions,
          recommended: 'does-not-exist'
        })
      }
    })

    expect(
      (wrapper.find('[data-testid="trap-option-dec-recommended-3-approve"]')
        .element as HTMLInputElement).checked
    ).toBe(true)
    expect(
      (wrapper.find('[data-testid="trap-option-dec-recommended-3-rework"]')
        .element as HTMLInputElement).checked
    ).toBe(false)
  })

  it('falls back to the first option when no recommendation is declared', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          card_id: 'dec-recommended-4',
          options: undefined,
          trap_options: labeledOptions,
          recommended: undefined
        })
      }
    })

    expect(
      (wrapper.find('[data-testid="trap-option-dec-recommended-4-approve"]')
        .element as HTMLInputElement).checked
    ).toBe(true)
  })
})

describe('DecisionCardItem answered option label rendering', () => {
  it('renders the declared label rather than the raw option id', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          card_id: 'dec-label-1',
          kind: 'trap_human',
          status: 'ANSWERED',
          options: undefined,
          trap_options: [
            { id: 'approve', label: 'Approve' },
            { id: 'rework', label: 'Request rework' }
          ],
          selected_option: 'rework'
        })
      }
    })

    const summary = wrapper.find('[data-testid="decision-answered-summary-dec-label-1"]')
    expect(summary.exists()).toBe(true)
    expect(summary.find('.mono').text()).toBe('Request rework')
  })

  it('falls back to the raw id when the answered option is not declared', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          card_id: 'dec-label-2',
          status: 'ANSWERED',
          options: undefined,
          trap_options: [{ id: 'approve', label: 'Approve' }],
          selected_option: 'undeclared-choice'
        })
      }
    })

    const summary = wrapper.find('[data-testid="decision-answered-summary-dec-label-2"]')
    expect(summary.exists()).toBe(true)
    expect(summary.find('.mono').text()).toBe('undeclared-choice')
  })
})

describe('DecisionCardItem custom answer eligibility', () => {
  it('offers Other (Custom answer) on a pause_for_human card with declared options', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          card_id: 'dec-pause-1',
          kind: 'pause_for_human',
          question: 'Continue the migration?',
          options: ['Option A', 'Option B'],
          recommended: 'Option A'
        })
      }
    })

    const custom = wrapper.find('[data-testid="decision-option-custom-dec-pause-1"]')
    expect(custom.exists()).toBe(true)

    await custom.setValue()
    const submit = wrapper.find('[data-testid="submit-decision-dec-pause-1"]')
    expect(wrapper.find('[data-testid="custom-answer-required-dec-pause-1"]').exists()).toBe(true)
    expect(submit.attributes('disabled')).toBeDefined()
    expect(wrapper.emitted('respond')).toBeFalsy()

    await wrapper.find('[data-testid="feedback-dec-pause-1"]').setValue('Run the audit first')
    expect(submit.attributes('disabled')).toBeUndefined()
    await submit.trigger('click')

    expect(emittedPayload(wrapper).payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      selected_option: undefined,
      answer_text: 'Run the audit first'
    })
  })

  it('keeps free-form submission and omits Other for a non-trap card without options', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          card_id: 'dec-noopts-1',
          options: undefined,
          recommended: undefined
        })
      }
    })

    expect(wrapper.find('[data-testid="decision-option-custom-dec-noopts-1"]').exists()).toBe(false)
    expect(
      wrapper.find('[data-testid="decision-option-custom-label-dec-noopts-1"]').exists()
    ).toBe(false)
    expect(wrapper.find('[data-testid="custom-answer-required-dec-noopts-1"]').exists()).toBe(false)
    expect(wrapper.findAll('input[type="radio"]')).toHaveLength(0)

    await wrapper.find('[data-testid="feedback-dec-noopts-1"]').setValue('Use plan C')
    const submit = wrapper.find('[data-testid="submit-decision-dec-noopts-1"]')
    expect(submit.attributes('disabled')).toBeUndefined()
    await submit.trigger('click')

    expect(emittedPayload(wrapper).payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      selected_option: undefined,
      answer_text: 'Use plan C'
    })
  })

  it('ignores a selected_option equal to the custom sentinel on an answered card', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          card_id: 'dec-noopts-2',
          status: 'ANSWERED',
          options: undefined,
          recommended: undefined,
          selected_option: '',
          answer_text: 'Use plan C'
        })
      }
    })

    const summary = wrapper.find('[data-testid="decision-answered-summary-dec-noopts-2"]')
    expect(summary.text()).toContain('Custom answer')
    expect(summary.text()).toContain('Use plan C')
  })
})
