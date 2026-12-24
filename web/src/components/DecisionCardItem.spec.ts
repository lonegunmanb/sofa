import { describe, it, expect, vi, afterEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import DecisionCardItem from './DecisionCardItem.vue'
import type {
  DecisionCard,
  DecisionQuestion,
  RespondDecisionPayload,
  TrapOption
} from '../api/types'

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

function arbitrationCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return {
    card_id: 'dec-arb-1',
    run_id: 'run-arb',
    node_addr: 'worker.qc',
    epoch: 3,
    kind: 'arbitration',
    status: 'PENDING',
    question: 'duo_review split: expert1 overrules QC, expert2 upholds QC',
    options: ['approve_e2', 'adopt_expert1', 'adopt_expert2', 'clarify_and_rework'],
    arbitration: {
      trigger_round: 2,
      route_reason: 'expert1 and expert2 disagree on the QC verdict',
      split_reason: 'verdict_conflict',
      is_override_confirm: false,
      failed_criteria: ['spec.layout'],
      qc_summary: 'QC rejected e2 because the layout contract drifted',
      expert1: {
        expert_role: 'expert1',
        verdict: 'overrule_qc',
        evidence: [{ file: 'internal/foo.go', line: 42, quote: 'return focus' }],
        root_cause: 'QC misread the layout contract',
        remediation_plan: 'Ship e2 as-is',
        summary: 'The layout already matches the frozen contract'
      },
      expert2: {
        expert_role: 'expert2',
        verdict: 'uphold_qc',
        failed_criteria: ['spec.layout'],
        remediation_plan: 'Align paddings with the frozen contract',
        summary: 'The layout still drifts from the contract'
      }
    },
    created_at: '2026-12-09T10:00:00Z',
    updated_at: '2026-12-09T10:00:00Z',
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

// ---------------------------------------------------------------------------------------------
// 081a — self-contained brief, structured multi-question forms and ticketed sandbox widget
// ---------------------------------------------------------------------------------------------

function jsonResponse(data: unknown): {
  ok: boolean
  status: number
  json: () => Promise<unknown>
} {
  return { ok: true, status: 200, json: async () => data }
}

function briefCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return requestCard({
    card_id: 'dec-brief-1',
    category: 'schema-api',
    tags: ['db', 'migration'],
    priority: 'P1',
    namespace: 'team-a',
    context: 'The migration failed with duplicate column "email".',
    recommended_reason: 'Option A preserves backward compatibility.',
    blocking_count: 4,
    blocking_nodes: ['merge.main', 'qc.verify'],
    snapshot: {
      node_kind: 'worker',
      work_branch: 'sofa/work/abc',
      commit_sha: 'abcdef1234567890',
      last_checkpoint_seq: 7,
      completed: ['Added migration', 'Updated model'],
      test_evidence: ['go test ./... PASS'],
      recent_human_context: 'Please keep the old column.'
    },
    ...overrides
  })
}

const multiQuestions: DecisionQuestion[] = [
  {
    id: 'q1',
    question: 'Which layers does this touch?',
    options: ['api', 'db', 'ui'],
    option_hints: { api: 'Touches the public API', db: 'Requires a schema migration' },
    multi_select: true
  },
  {
    id: 'q2',
    question: 'How should we roll it out?',
    options: ['canary', 'all'],
    option_hints: { canary: 'Safer blast radius' },
    multi_select: false
  }
]

function multiQuestionCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return requestCard({
    card_id: 'dec-multi-1',
    context: 'Two downstream nodes are waiting on this schema decision.',
    // A pure structured card declares no top-level `options`; the mixed fixture below covers the
    // "both surfaces" case from Issue #28.
    options: undefined,
    recommended: undefined,
    questions: multiQuestions,
    ...overrides
  })
}

function widgetCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return requestCard({
    card_id: 'dec-widget-1',
    has_widget: true,
    ...overrides
  })
}

afterEach(() => {
  document.body.innerHTML = ''
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('DecisionCardItem self-contained brief', () => {
  it('renders category, tags, context, recommended reason, blocking chain and snapshot evidence', () => {
    const wrapper = mount(DecisionCardItem, { props: { card: briefCard() } })

    const brief = wrapper.find('[data-testid="decision-brief-dec-brief-1"]')
    expect(brief.exists()).toBe(true)
    expect(brief.text()).toContain('schema-api')
    expect(brief.text()).toContain('db')
    expect(brief.text()).toContain('migration')
    expect(brief.text()).toContain('P1')
    expect(brief.text()).toContain('team-a')
    expect(brief.text()).toContain('The migration failed with duplicate column "email".')
    expect(brief.text()).toContain('Option A preserves backward compatibility.')
    expect(brief.text()).toContain('merge.main')
    expect(brief.text()).toContain('qc.verify')
    expect(brief.text()).toContain('worker')
    expect(brief.text()).toContain('sofa/work/abc')
    expect(brief.text()).toContain('Added migration')
    expect(brief.text()).toContain('Updated model')
    expect(brief.text()).toContain('go test ./... PASS')
    expect(brief.text()).toContain('Please keep the old column.')

    const sha = wrapper.find('[data-testid="decision-brief-commit-dec-brief-1"]')
    expect(sha.text()).toBe('abcdef1')
  })

  it('renders the zero downstream hint when there is no blast radius', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: briefCard({
          card_id: 'dec-brief-2',
          blocking_count: 0,
          blocking_nodes: undefined
        })
      }
    })

    const brief = wrapper.find('[data-testid="decision-brief-dec-brief-2"]')
    expect(brief.text()).toContain('0 downstream')
  })
})

describe('DecisionCardItem structured multi-question form', () => {
  it('blocks submit until every question is answered and emits answers keyed by question id', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: multiQuestionCard() } })

    expect(wrapper.find('[data-testid="decision-multi-form-dec-multi-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="question-hint-dec-multi-1-q1-api"]').text()).toBe(
      'Touches the public API'
    )

    const submit = wrapper.find('[data-testid="submit-decision-dec-multi-1"]')
    expect(submit.attributes('disabled')).toBeDefined()

    await wrapper.find('[data-testid="question-option-dec-multi-1-q1-api"]').setValue(true)
    await wrapper.find('[data-testid="question-option-dec-multi-1-q1-db"]').setValue(true)
    await wrapper.find('[data-testid="question-note-dec-multi-1-q1"]').setValue('  staged  ')
    expect(submit.attributes('disabled')).toBeDefined()

    await wrapper.find('[data-testid="question-option-dec-multi-1-q2-canary"]').setValue()
    expect(submit.attributes('disabled')).toBeUndefined()
    await submit.trigger('click')

    const { cardId, payload } = emittedPayload(wrapper)
    expect(cardId).toBe('dec-multi-1')
    expect(payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      answers: {
        q1: { selected_options: ['api', 'db'], text: 'staged' },
        q2: { selected_options: ['canary'] }
      }
    })
  })

  it('echoes structured answers on an ANSWERED card', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: multiQuestionCard({
          status: 'ANSWERED',
          answers: {
            q1: { selected_options: ['api'], text: 'note q1' },
            q2: { selected_options: ['canary'] }
          }
        })
      }
    })

    const summary = wrapper.find('[data-testid="decision-answers-dec-multi-1"]')
    expect(summary.exists()).toBe(true)
    expect(summary.text()).toContain('api')
    expect(summary.text()).toContain('note q1')
    expect(summary.text()).toContain('canary')
    expect(wrapper.find('[data-testid="decision-multi-form-dec-multi-1"]').exists()).toBe(false)
  })
})

function mixedChoiceCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return requestCard({
    card_id: 'dec-mixed-1',
    question: 'Which storage layer should we adopt?',
    options: ['s3', 'local'],
    recommended: 's3',
    questions: [
      {
        id: 'guards',
        question: 'Which guards do we enable?',
        options: ['csp', 'ticket'],
        multi_select: true
      },
      { id: 'rollout', question: 'How should we roll it out?', options: ['canary', 'all'] }
    ],
    ...overrides
  })
}

describe('DecisionCardItem mixed top-level options and structured questions', () => {
  it('renders the top-level options selector plus every structured question', () => {
    const wrapper = mount(DecisionCardItem, { props: { card: mixedChoiceCard() } })

    expect(wrapper.find('[data-testid="decision-mixed-form-dec-mixed-1"]').exists()).toBe(true)

    // Top-level choice surface, including the free-form escape hatch.
    expect(wrapper.find('[data-testid="trap-option-dec-mixed-1-s3"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="trap-option-dec-mixed-1-local"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="decision-option-custom-dec-mixed-1"]').exists()).toBe(true)
    expect(
      (wrapper.find('[data-testid="trap-option-dec-mixed-1-s3"]').element as HTMLInputElement)
        .checked
    ).toBe(true)

    // Structured questions stay visible instead of being hidden by the option list.
    expect(wrapper.find('[data-testid="decision-multi-form-dec-mixed-1"]').exists()).toBe(true)
    expect(
      wrapper.find('[data-testid="question-option-dec-mixed-1-guards-csp"]').exists()
    ).toBe(true)
    expect(
      wrapper.find('[data-testid="question-option-dec-mixed-1-rollout-canary"]').exists()
    ).toBe(true)
    expect(wrapper.text()).toContain('Which storage layer should we adopt?')
    expect(wrapper.text()).toContain('Which guards do we enable?')
    expect(wrapper.text()).toContain('How should we roll it out?')
  })

  it('requires the top-level choice and every question, then submits answer and answers together', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: mixedChoiceCard() } })

    const submit = wrapper.find('[data-testid="submit-decision-dec-mixed-1"]')
    expect(submit.attributes('disabled')).toBeDefined()

    await wrapper.find('[data-testid="question-option-dec-mixed-1-guards-csp"]').setValue(true)
    await wrapper.find('[data-testid="question-option-dec-mixed-1-rollout-canary"]').setValue()
    // Structured answers alone are still not enough: a mixed card needs its top-level answer too.
    await wrapper.find('[data-testid="decision-option-custom-dec-mixed-1"]').setValue()
    expect(submit.attributes('disabled')).toBeDefined()

    await wrapper
      .find('[data-testid="feedback-dec-mixed-1"]')
      .setValue('keep encryption enabled')
    expect(submit.attributes('disabled')).toBeUndefined()

    await wrapper.find('[data-testid="trap-option-dec-mixed-1-local"]').setValue()
    await wrapper.find('[data-testid="feedback-dec-mixed-1"]').setValue('mirror the bucket')
    expect(submit.attributes('disabled')).toBeUndefined()
    await submit.trigger('click')

    const { cardId, payload } = emittedPayload(wrapper)
    expect(cardId).toBe('dec-mixed-1')
    expect(payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      selected_option: 'local',
      answer_text: 'mirror the bucket',
      answers: {
        guards: { selected_options: ['csp'] },
        rollout: { selected_options: ['canary'] }
      }
    })
  })

  it('submits a pure custom top-level answer together with the structured answers', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: mixedChoiceCard() } })

    await wrapper.find('[data-testid="decision-option-custom-dec-mixed-1"]').setValue()
    await wrapper.find('[data-testid="feedback-dec-mixed-1"]').setValue('  use a sharded cache  ')
    await wrapper.find('[data-testid="question-option-dec-mixed-1-rollout-all"]').setValue()
    await wrapper.find('[data-testid="question-note-dec-mixed-1-guards"]').setValue('audit log')

    const submit = wrapper.find('[data-testid="submit-decision-dec-mixed-1"]')
    expect(submit.attributes('disabled')).toBeUndefined()
    await submit.trigger('click')

    const { payload } = emittedPayload(wrapper)
    expect(payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      answer_text: 'use a sharded cache',
      answers: {
        guards: { text: 'audit log' },
        rollout: { selected_options: ['all'] }
      }
    })
  })

  it('echoes both the top-level answer and the structured answers on an ANSWERED card', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: mixedChoiceCard({
          status: 'ANSWERED',
          selected_option: 's3',
          answer_text: 'keep versioning on',
          answers: {
            guards: { selected_options: ['csp'] },
            rollout: { selected_options: ['canary'] }
          }
        })
      }
    })

    const summary = wrapper.find('[data-testid="decision-answered-summary-dec-mixed-1"]')
    expect(summary.text()).toContain('s3')
    expect(summary.text()).toContain('keep versioning on')
    const answers = wrapper.find('[data-testid="decision-answers-dec-mixed-1"]')
    expect(answers.text()).toContain('csp')
    expect(answers.text()).toContain('canary')
    expect(wrapper.find('[data-testid="decision-mixed-form-dec-mixed-1"]').exists()).toBe(false)
  })
})

describe('DecisionCardItem ticketed sandbox widget', () => {
  it('mints a ticket and mounts a sandboxed iframe with no same-origin', async () => {
    const fetchMock = vi.fn(async (url: string) => {
      expect(url).toContain('/widget-ticket')
      return jsonResponse({ ticket: 'tkt-123', expires_at: '2026-12-05T10:05:00Z' })
    })
    vi.stubGlobal('fetch', fetchMock)

    const wrapper = mount(DecisionCardItem, {
      props: { card: widgetCard() },
      attachTo: document.body
    })
    await flushPromises()

    const box = wrapper.find('[data-testid="decision-widget-box"]')
    expect(box.exists()).toBe(true)
    expect(box.text()).toContain("connect-src 'none'")

    const frame = wrapper.find('[data-testid="decision-widget-iframe"]')
    expect(frame.exists()).toBe(true)
    expect(frame.attributes('sandbox')).toBe('allow-scripts')
    expect(frame.attributes('sandbox')).not.toContain('allow-same-origin')
    expect(frame.attributes('referrerpolicy')).toBe('no-referrer')
    expect(frame.attributes('loading')).toBe('lazy')
    expect(frame.attributes('src')).toBe(
      '/api/v1/runs/run-custom/decisions/dec-widget-1/widget?ticket=tkt-123'
    )
  })

  it('never mints for a hidden card and unmounts the iframe when it becomes hidden', async () => {
    const fetchMock = vi.fn(async () =>
      jsonResponse({ ticket: 'tkt-123', expires_at: '2026-12-05T10:05:00Z' })
    )
    vi.stubGlobal('fetch', fetchMock)

    const wrapper = mount(DecisionCardItem, {
      props: { card: widgetCard(), visible: false },
      attachTo: document.body
    })
    await flushPromises()
    expect(fetchMock).not.toHaveBeenCalled()
    expect(wrapper.find('[data-testid="decision-widget-iframe"]').exists()).toBe(false)

    await wrapper.setProps({ visible: true })
    await flushPromises()
    expect(wrapper.find('[data-testid="decision-widget-iframe"]').exists()).toBe(true)

    await wrapper.setProps({ visible: false })
    await nextTick()
    expect(wrapper.find('[data-testid="decision-widget-iframe"]').exists()).toBe(false)
  })

  it('keeps an ANSWERED card dormant until the operator expands it', async () => {
    const fetchMock = vi.fn(async () =>
      jsonResponse({ ticket: 'tkt-answered', expires_at: '2026-12-05T10:05:00Z' })
    )
    vi.stubGlobal('fetch', fetchMock)

    const wrapper = mount(DecisionCardItem, {
      props: { card: widgetCard({ status: 'ANSWERED' }) },
      attachTo: document.body
    })
    await flushPromises()
    expect(fetchMock).not.toHaveBeenCalled()
    expect(wrapper.find('[data-testid="decision-widget-iframe"]').exists()).toBe(false)

    await wrapper.find('[data-testid="btn-toggle-widget-preview"]').trigger('click')
    await flushPromises()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(wrapper.find('[data-testid="decision-widget-iframe"]').exists()).toBe(true)
  })

  it('falls back to sandboxed srcdoc when minting fails, else shows unavailable', async () => {
    const fetchMock = vi.fn(async () => {
      throw new Error('mint exploded')
    })
    vi.stubGlobal('fetch', fetchMock)

    const wrapper = mount(DecisionCardItem, {
      props: {
        card: widgetCard({
          card_id: 'dec-widget-fallback',
          widget_html: '<p>duplicate column</p>'
        })
      },
      attachTo: document.body
    })
    await flushPromises()

    const frame = wrapper.find('[data-testid="decision-widget-iframe"]')
    expect(frame.exists()).toBe(true)
    const srcdoc = frame.attributes('srcdoc') ?? ''
    expect(srcdoc).toContain('duplicate column')
    expect(srcdoc).toContain("connect-src 'none'")
    expect(frame.attributes('sandbox')).toBe('allow-scripts')

    const unavailable = mount(DecisionCardItem, {
      props: { card: widgetCard({ card_id: 'dec-widget-none' }) },
      attachTo: document.body
    })
    await flushPromises()
    expect(unavailable.find('[data-testid="decision-widget-unavailable-dec-widget-none"]').exists()).toBe(
      true
    )
    expect(unavailable.find('[data-testid="decision-widget-iframe"]').exists()).toBe(false)
  })

  it('applies only the exact source+origin+type resize message with clamp and throttle', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({ ticket: 'tkt-123', expires_at: '2026-12-05T10:05:00Z' })
      )
    )

    const wrapper = mount(DecisionCardItem, {
      props: { card: widgetCard() },
      attachTo: document.body
    })
    await flushPromises()

    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-12-05T10:00:00Z'))

    const frame = wrapper.find('[data-testid="decision-widget-iframe"]')
      .element as HTMLIFrameElement
    const send = (data: unknown, origin = 'null', source: MessageEventSource | null = frame.contentWindow) =>
      window.dispatchEvent(new MessageEvent('message', { data, origin, source }))

    send({ type: 'sofa-widget-resize', height: 900 })
    await nextTick()
    expect(frame.style.height).toBe('560px')

    // Under the 150ms throttle: dropped even though the delta is large.
    send({ type: 'sofa-widget-resize', height: 200 })
    await nextTick()
    expect(frame.style.height).toBe('560px')

    vi.setSystemTime(new Date('2026-12-05T10:00:01Z'))
    send({ type: 'sofa-widget-resize', height: 300.6 })
    await nextTick()
    expect(frame.style.height).toBe('301px')

    // 3px delta is below the deadband.
    vi.setSystemTime(new Date('2026-12-05T10:00:02Z'))
    send({ type: 'sofa-widget-resize', height: 303 })
    await nextTick()
    expect(frame.style.height).toBe('301px')

    vi.setSystemTime(new Date('2026-12-05T10:00:03Z'))
    send({ type: 'sofa-widget-resize', height: 50 })
    await nextTick()
    expect(frame.style.height).toBe('140px')
  })

  it('ignores hostile resize and respond messages', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({ ticket: 'tkt-123', expires_at: '2026-12-05T10:05:00Z' })
      )
    )

    const wrapper = mount(DecisionCardItem, {
      props: { card: widgetCard() },
      attachTo: document.body
    })
    await flushPromises()

    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-12-05T10:00:00Z'))

    const frame = wrapper.find('[data-testid="decision-widget-iframe"]')
      .element as HTMLIFrameElement
    const initialHeight = frame.style.height

    // Wrong origin.
    window.dispatchEvent(
      new MessageEvent('message', {
        data: { type: 'sofa-widget-resize', height: 400 },
        origin: 'https://evil.example',
        source: frame.contentWindow
      })
    )
    // Wrong source (the dashboard window itself).
    window.dispatchEvent(
      new MessageEvent('message', {
        data: { type: 'sofa-widget-resize', height: 400 },
        origin: 'null',
        source: window
      })
    )
    // Correct source+origin but a forged decision message.
    window.dispatchEvent(
      new MessageEvent('message', {
        data: { type: 'respond', selected_option: 'approve' },
        origin: 'null',
        source: frame.contentWindow
      })
    )
    // Non-numeric height.
    window.dispatchEvent(
      new MessageEvent('message', {
        data: { type: 'sofa-widget-resize', height: '9999' },
        origin: 'null',
        source: frame.contentWindow
      })
    )
    await nextTick()

    expect(frame.style.height).toBe(initialHeight)
    expect(wrapper.emitted('respond')).toBeFalsy()
  })
})

describe('DecisionCardItem recommended quick-adopt', () => {
  it('shows the recommendation reason and only submits when the operator clicks adopt', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: { card: briefCard({ card_id: 'dec-adopt-1' }) }
    })

    expect(wrapper.text()).toContain('Option A preserves backward compatibility.')
    expect(wrapper.emitted('respond')).toBeFalsy()

    const adopt = wrapper.find('[data-testid="quick-adopt-recommended-dec-adopt-1"]')
    expect(adopt.exists()).toBe(true)
    await adopt.trigger('click')

    expect(emittedPayload(wrapper).payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      selected_option: 'Option A',
      answer_text: ''
    })
  })

  it('keeps the legacy single-question selected_option/answer_text contract', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: requestCard() } })

    await wrapper.find('[data-testid="trap-option-dec-custom-1-Option B"]').setValue()
    await wrapper.find('[data-testid="feedback-dec-custom-1"]').setValue('  keep me  ')
    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')

    expect(emittedPayload(wrapper).payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      selected_option: 'Option B',
      answer_text: '  keep me  '
    })
  })

  it('never renders quick-adopt on trap cards', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: trapHumanCard({
          recommended: 'approve',
          recommended_reason: 'Looks safe'
        })
      }
    })

    expect(wrapper.find('[data-testid="quick-adopt-recommended-dec-trap-custom-1"]').exists()).toBe(
      false
    )
  })
})


describe('DecisionCardItem arbitration duplicate review card', () => {
  it('renders the QC rejection, both expert verdicts and their file:line evidence', () => {
    const wrapper = mount(DecisionCardItem, { props: { card: arbitrationCard() } })

    const panel = wrapper.find('[data-testid="arbitration-card-dec-arb-1"]')
    expect(panel.exists()).toBe(true)

    const status = wrapper.find('[data-testid="arbitration-status-dec-arb-1"]')
    expect(status.text().toLowerCase()).toContain('split')

    expect(wrapper.find('[data-testid="arbitration-qc-summary-dec-arb-1"]').text()).toContain(
      'QC rejected e2 because the layout contract drifted'
    )
    expect(wrapper.find('[data-testid="arbitration-qc-criteria-dec-arb-1"]').text()).toContain(
      'spec.layout'
    )

    expect(wrapper.find('[data-testid="arbitration-verdict-dec-arb-1-expert1"]').text()).toContain(
      'overrule_qc'
    )
    expect(wrapper.find('[data-testid="arbitration-verdict-dec-arb-1-expert2"]').text()).toContain(
      'uphold_qc'
    )
    expect(wrapper.find('[data-testid="arbitration-evidence-dec-arb-1-expert1"]').text()).toContain(
      'internal/foo.go:42'
    )
    expect(wrapper.find('[data-testid="arbitration-plan-dec-arb-1-expert2"]').text()).toContain(
      'Align paddings with the frozen contract'
    )
  })

  it('labels the 2:1 QC override confirmation instead of a split', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: arbitrationCard({
          arbitration: {
            ...arbitrationCard().arbitration!,
            split_reason: undefined,
            is_override_confirm: true,
            expert2: {
              ...arbitrationCard().arbitration!.expert1!,
              expert_role: 'expert2',
              summary: 'Both experts overrule the QC rejection'
            }
          }
        })
      }
    })

    const status = wrapper.find('[data-testid="arbitration-status-dec-arb-1"]')
    expect(status.text()).toContain('2:1')
    expect(status.text().toLowerCase()).toContain('override')
  })

  it('submits approve_e2 and adopt_expert1 as distinct one-click rulings', async () => {
    const approve = mount(DecisionCardItem, { props: { card: arbitrationCard() } })
    await approve.find('[data-testid="arbitration-action-dec-arb-1-approve_e2"]').trigger('click')
    expect(emittedPayload(approve).payload).toEqual({
      run_id: 'run-arb',
      node_addr: 'worker.qc',
      selected_option: 'approve_e2',
      answer_text: ''
    })

    const adopt = mount(DecisionCardItem, { props: { card: arbitrationCard() } })
    await adopt.find('[data-testid="arbitration-action-dec-arb-1-adopt_expert1"]').trigger('click')
    expect(emittedPayload(adopt).payload).toEqual({
      run_id: 'run-arb',
      node_addr: 'worker.qc',
      selected_option: 'adopt_expert1',
      answer_text: ''
    })
  })

  it('requires an explicit clarification before submitting clarify_and_rework', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: arbitrationCard() } })

    await wrapper
      .find('[data-testid="arbitration-action-dec-arb-1-clarify_and_rework"]')
      .trigger('click')

    const submit = wrapper.find('[data-testid="arbitration-submit-clarify-dec-arb-1"]')
    expect(submit.exists()).toBe(true)
    expect(submit.attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-testid="arbitration-answer-required-dec-arb-1"]').exists()).toBe(
      true
    )
    expect(wrapper.emitted('respond')).toBeFalsy()

    await wrapper
      .find('[data-testid="arbitration-answer-dec-arb-1"]')
      .setValue('按方案 X 执行')
    expect(submit.attributes('disabled')).toBeUndefined()
    await submit.trigger('click')

    expect(emittedPayload(wrapper).payload).toEqual({
      run_id: 'run-arb',
      node_addr: 'worker.qc',
      selected_option: 'clarify_and_rework',
      answer_text: '按方案 X 执行'
    })
  })

  it('hides adopt actions on an override confirmation card', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: arbitrationCard({
          options: ['approve_e2', 'clarify_and_rework'],
          arbitration: {
            ...arbitrationCard().arbitration!,
            is_override_confirm: true
          }
        })
      }
    })

    expect(wrapper.find('[data-testid="arbitration-action-dec-arb-1-approve_e2"]').exists()).toBe(
      true
    )
    expect(
      wrapper.find('[data-testid="arbitration-action-dec-arb-1-adopt_expert1"]').exists()
    ).toBe(false)
    expect(
      wrapper.find('[data-testid="arbitration-action-dec-arb-1-adopt_expert2"]').exists()
    ).toBe(false)
    expect(
      wrapper.find('[data-testid="arbitration-action-dec-arb-1-clarify_and_rework"]').exists()
    ).toBe(true)
  })

  it('never offers the free-text Other (Custom answer) switch', () => {
    const wrapper = mount(DecisionCardItem, { props: { card: arbitrationCard() } })

    expect(wrapper.find('[data-testid="decision-option-custom-dec-arb-1"]').exists()).toBe(false)
    expect(
      wrapper.find('[data-testid="decision-option-custom-label-dec-arb-1"]').exists()
    ).toBe(false)
    expect(wrapper.find('[data-testid="submit-decision-dec-arb-1"]').exists()).toBe(false)
  })
})

describe('DecisionCardItem writable_paths approval (Issue #167)', () => {
  const requested = ['src/generated/**', 'docs/api/**']

  it('renders pre-checked checkboxes for every requested path and grants all by default', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: { card: requestCard({ requested_writable_paths: requested }) }
    })

    const section = wrapper.find('[data-testid="requested-writable-paths-dec-custom-1"]')
    expect(section.exists()).toBe(true)
    const boxes = section.findAll('input[type="checkbox"]')
    expect(boxes).toHaveLength(2)
    expect((boxes[0].element as HTMLInputElement).checked).toBe(true)
    expect((boxes[1].element as HTMLInputElement).checked).toBe(true)
    expect(section.text()).toContain('src/generated/**')
    expect(section.text()).toContain('docs/api/**')
    expect(wrapper.find('[data-testid="writable-path-custom-dec-custom-1"]').exists()).toBe(true)

    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')
    const { payload } = emittedPayload(wrapper)
    expect(payload.selected_option).toBe('Option A')
    expect(payload.grant_writable_paths).toEqual(requested)
  })

  it('sends only checked selections plus custom globs without duplicates', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: { card: requestCard({ requested_writable_paths: requested }) }
    })

    await wrapper.find('[data-testid="writable-path-option-dec-custom-1-1"]').setValue(false)
    await wrapper
      .find('[data-testid="writable-path-custom-dec-custom-1"]')
      .setValue('src/generated/**\nconfig/**\nsrc/generated/**')
    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')

    const { payload } = emittedPayload(wrapper)
    expect(payload.grant_writable_paths).toEqual(['src/generated/**', 'config/**'])
  })

  it('preserves comma-bearing globs and filenames in the custom path textarea', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: { card: requestCard({ requested_writable_paths: requested }) }
    })

    await wrapper
      .find('[data-testid="writable-path-custom-dec-custom-1"]')
      .setValue('docs/chapter[1,2].md\ndocs/Paris, Texas.md\nconfig/**')
    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')

    const { payload } = emittedPayload(wrapper)
    expect(payload.grant_writable_paths).toEqual([
      'src/generated/**',
      'docs/api/**',
      'docs/chapter[1,2].md',
      'docs/Paris, Texas.md',
      'config/**'
    ])
  })

  it('keeps an unchecked path declined across a decision list refresh of the same card', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: { card: requestCard({ requested_writable_paths: requested }) }
    })

    await wrapper.find('[data-testid="writable-path-option-dec-custom-1-1"]').setValue(false)
    // DecisionsView refreshes the list on ordinary run events, replacing the card with a newly
    // decoded equivalent object while the operator is still filling the form.
    await wrapper.setProps({
      card: requestCard({ requested_writable_paths: ['src/generated/**', 'docs/api/**'] })
    })
    await nextTick()

    const boxes = wrapper
      .find('[data-testid="requested-writable-paths-dec-custom-1"]')
      .findAll('input[type="checkbox"]')
    expect((boxes[0].element as HTMLInputElement).checked).toBe(true)
    expect((boxes[1].element as HTMLInputElement).checked).toBe(false)

    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')
    const { payload } = emittedPayload(wrapper)
    expect(payload.grant_writable_paths).toEqual(['src/generated/**'])
  })

  it('reconciles genuinely new requested paths without reselecting a declined path', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: { card: requestCard({ requested_writable_paths: requested }) }
    })

    await wrapper.find('[data-testid="writable-path-option-dec-custom-1-1"]').setValue(false)
    await wrapper.setProps({
      card: requestCard({
        requested_writable_paths: ['src/generated/**', 'docs/api/**', 'config/**']
      })
    })
    await nextTick()

    const boxes = wrapper
      .find('[data-testid="requested-writable-paths-dec-custom-1"]')
      .findAll('input[type="checkbox"]')
    expect((boxes[0].element as HTMLInputElement).checked).toBe(true)
    expect((boxes[1].element as HTMLInputElement).checked).toBe(false)
    expect((boxes[2].element as HTMLInputElement).checked).toBe(true)

    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')
    const { payload } = emittedPayload(wrapper)
    expect(payload.grant_writable_paths).toEqual(['src/generated/**', 'config/**'])
  })

  it('omits grant_writable_paths when every checkbox is unchecked and no custom glob is entered', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: { card: requestCard({ requested_writable_paths: requested }) }
    })

    await wrapper.find('[data-testid="writable-path-option-dec-custom-1-0"]').setValue(false)
    await wrapper.find('[data-testid="writable-path-option-dec-custom-1-1"]').setValue(false)
    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')

    const { payload } = emittedPayload(wrapper)
    expect(payload.grant_writable_paths).toBeUndefined()
  })

  it('renders answered grant audit badges and no checkboxes once answered', () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          status: 'ANSWERED',
          selected_option: 'Option A',
          requested_writable_paths: requested,
          granted_writable_paths: ['src/generated/**']
        })
      }
    })

    expect(wrapper.find('[data-testid="requested-writable-paths-dec-custom-1"]').exists()).toBe(
      false
    )
    const audit = wrapper.find('[data-testid="decision-granted-writable-paths-dec-custom-1"]')
    expect(audit.exists()).toBe(true)
    expect(audit.text()).toContain('src/generated/**')
    expect(audit.text()).not.toContain('docs/api/**')
  })

  it('never renders or sends writable_paths grants on trap cards', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: { card: trapHumanCard({ requested_writable_paths: requested }) }
    })

    expect(
      wrapper.find('[data-testid="requested-writable-paths-dec-trap-custom-1"]').exists()
    ).toBe(false)
    await wrapper.find('[data-testid="submit-decision-dec-trap-custom-1"]').trigger('click')
    const { payload } = emittedPayload(wrapper)
    expect(payload.grant_writable_paths).toBeUndefined()
  })

  it('preserves the legacy payload shape when no writable paths were requested', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: requestCard() } })
    expect(wrapper.find('[data-testid="requested-writable-paths-dec-custom-1"]').exists()).toBe(false)
    await wrapper.find('[data-testid="submit-decision-dec-custom-1"]').trigger('click')
    const { payload } = emittedPayload(wrapper)
    expect(payload).toEqual({
      run_id: 'run-custom',
      node_addr: 'worker.a',
      selected_option: 'Option A',
      answer_text: ''
    })
  })

  it('sends selected writable paths with the quick-adopt recommendation action', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: requestCard({
          recommended: 'Option A',
          recommended_reason: 'Keeps the contract stable.',
          requested_writable_paths: requested
        })
      }
    })

    await wrapper.find('[data-testid="writable-path-option-dec-custom-1-1"]').setValue(false)
    await wrapper.find('[data-testid="quick-adopt-recommended-dec-custom-1"]').trigger('click')

    const { payload } = emittedPayload(wrapper)
    expect(payload.selected_option).toBe('Option A')
    expect(payload.grant_writable_paths).toEqual(['src/generated/**'])
  })

  it('never renders or sends writable_paths grants on arbitration cards', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: { card: arbitrationCard({ requested_writable_paths: requested }) }
    })

    expect(wrapper.find('[data-testid="requested-writable-paths-dec-arb-1"]').exists()).toBe(false)
    await wrapper.find('[data-testid="arbitration-action-dec-arb-1-approve_e2"]').trigger('click')
    const { payload } = emittedPayload(wrapper)
    expect(payload.grant_writable_paths).toBeUndefined()
  })
})
