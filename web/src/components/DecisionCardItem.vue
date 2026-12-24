<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import type {
  ArbitratorOpinion,
  DecisionAnswer,
  DecisionCard,
  DecisionQuestion,
  PublishedArtifact,
  RespondDecisionPayload,
  TrapOption
} from '../api/types'
import { buildDecisionWidgetUrl, mintDecisionWidgetTicket } from '../api/client'
import { isHtmlArtifact, isTextPreviewableArtifact } from '../lib/artifactKind'
import { mergeWritablePaths, parseWritablePathInput } from '../lib/writablePaths'
import ArtifactSandboxPreview from './ArtifactSandboxPreview.vue'
import ArtifactTextPreview from './ArtifactTextPreview.vue'
import ArtifactLinkActions from './ArtifactLinkActions.vue'

const props = withDefaults(
  defineProps<{
    card: DecisionCard
    submitting?: boolean
    /** Tab-level visibility; a hidden card must never keep a live sandboxed iframe mounted. */
    visible?: boolean
    /** Rendered inside the inline node timeline (compact layout only; no behavioural change). */
    inTimeline?: boolean
  }>(),
  // An absent `visible` means "on screen". Without an explicit default Vue's Boolean casting
  // would resolve the omitted prop to `false` and wrongly keep every widget dormant.
  { visible: true }
)

const emit = defineEmits<{
  (e: 'respond', cardId: string, payload: RespondDecisionPayload): void
}>()

// Sentinel radio value for a free-form answer that must never be routed as a declared
// `trap_options[].id`.
const CUSTOM_OPTION_ID = '__sofa_custom__'

// `trap_options` is the authoritative shape; `options` is the plain id list of the generic
// request_decision / pause_for_human cards, so it degrades into label == id.
const trapOptions = computed<TrapOption[]>(() => {
  const declared = props.card.trap_options ?? []
  if (declared.length) return declared
  return (props.card.options ?? []).map((id) => ({ id, label: id }))
})

const initialOption = computed(() => {
  const options = trapOptions.value
  if (!options.length) return ''
  const recommended = options.find((opt) => opt.id === props.card.recommended)
  return (recommended ?? options[0]).id
})

const selectedOption = ref(initialOption.value)
// Custom mode is tracked as an independent UI-only flag so a declared option whose literal id
// happens to equal `CUSTOM_OPTION_ID` remains an ordinary, routable declared choice.
const customSelected = ref(false)
watch(trapOptions, (options) => {
  if (customSelected.value && !isTrap.value) return
  if (!options.some((opt) => opt.id === selectedOption.value)) {
    selectedOption.value = initialOption.value
  }
})

const answerText = ref('')
const previewArtifact = ref<PublishedArtifact | null>(null)
const textPreviewArtifact = ref<PublishedArtifact | null>(null)
const linkArtifact = ref<PublishedArtifact | null>(null)

const selectedTrapOption = computed(() =>
  trapOptions.value.find((opt) => opt.id === selectedOption.value)
)
const isTrap = computed(
  () => props.card.kind === 'trap_human' || props.card.kind === 'trap_pr_closed'
)
const isPRClosed = computed(() => props.card.kind === 'trap_pr_closed')
const isArbitration = computed(() => props.card.kind === 'arbitration')
const arbitration = computed(() => props.card.arbitration)

// ---------------------------------------------------------------------------------------------
// Issue #167: one-click writable_paths approval
// ---------------------------------------------------------------------------------------------

const requestedWritablePaths = computed<string[]>(() => props.card.requested_writable_paths ?? [])
const hasRequestedWritablePaths = computed(() => requestedWritablePaths.value.length > 0)
const grantedWritablePaths = computed<string[]>(() => props.card.granted_writable_paths ?? [])
const selectedWritablePaths = ref<string[]>([])
const declinedWritablePaths = ref<string[]>([])
const trackedWritableCardId = ref<string | null>(null)
const customWritablePath = ref('')

watch(
  () => [props.card.card_id, requestedWritablePaths.value] as const,
  ([cardId, paths], previous) => {
    const isNewCard = trackedWritableCardId.value !== cardId || !previous || previous[0] !== cardId
    if (isNewCard) {
      // Pre-check every agent-requested path so the operator can approve with one click.
      trackedWritableCardId.value = cardId
      declinedWritablePaths.value = []
      selectedWritablePaths.value = [...paths]
      return
    }
    // The decision list refreshes on ordinary run events. Reconcile actual request changes while
    // preserving the operator's selections and never reselecting a path they declined.
    const currentRequested = new Set(paths)
    const declined = new Set(declinedWritablePaths.value)
    const next = selectedWritablePaths.value.filter((path) => currentRequested.has(path))
    for (const path of paths) {
      if (!next.includes(path) && !declined.has(path)) next.push(path)
    }
    selectedWritablePaths.value = next
  },
  { immediate: true }
)

function isWritablePathSelected(path: string): boolean {
  return selectedWritablePaths.value.includes(path)
}

function toggleWritablePath(path: string) {
  if (selectedWritablePaths.value.includes(path)) {
    selectedWritablePaths.value = selectedWritablePaths.value.filter(
      (candidate) => candidate !== path
    )
    if (!declinedWritablePaths.value.includes(path)) {
      declinedWritablePaths.value = [...declinedWritablePaths.value, path]
    }
    return
  }
  selectedWritablePaths.value = [...selectedWritablePaths.value, path]
  declinedWritablePaths.value = declinedWritablePaths.value.filter((candidate) => candidate !== path)
}

const showWritablePathApproval = computed(
  () => hasRequestedWritablePaths.value && !isTrap.value && !isArbitration.value
)
const customWritablePaths = computed(() => parseWritablePathInput(customWritablePath.value))
const grantableWritablePaths = computed<string[]>(() => {
  if (!showWritablePathApproval.value) return []
  return mergeWritablePaths(selectedWritablePaths.value, customWritablePaths.value)
})

function grantPayload(): Pick<RespondDecisionPayload, 'grant_writable_paths'> {
  return grantableWritablePaths.value.length
    ? { grant_writable_paths: grantableWritablePaths.value }
    : {}
}

// The context is optional on the persisted card, so the panel degrades instead of crashing when
// an older card payload reaches the dashboard without it.
const arbitrationExperts = computed<
  Array<{ role: 'expert1' | 'expert2'; opinion: ArbitratorOpinion }>
>(() => {
  const ctx = arbitration.value
  if (!ctx) return []
  const entries: Array<{ role: 'expert1' | 'expert2'; opinion?: ArbitratorOpinion }> = [
    { role: 'expert1', opinion: ctx.expert1 },
    { role: 'expert2', opinion: ctx.expert2 }
  ]
  return entries.filter(
    (entry): entry is { role: 'expert1' | 'expert2'; opinion: ArbitratorOpinion } =>
      Boolean(entry.opinion)
  )
})

const arbitrationStatusLabel = computed(() => {
  if (arbitration.value?.is_override_confirm) {
    return '2:1 override — QC overruled, human confirmation required'
  }
  if (arbitration.value?.split_reason === 'criteria_mismatch') {
    return 'Expert split — failed-criteria mismatch'
  }
  return 'Expert split — verdict conflict'
})

const clarifyExpanded = ref(false)
const arbitrationClarification = ref('')
const arbitrationClarifyMissing = computed(() => !arbitrationClarification.value.trim())
const feedbackRequired = computed(() => Boolean(selectedTrapOption.value?.require_feedback))
const feedbackMissing = computed(() => feedbackRequired.value && !answerText.value.trim())

// Trap routing depends on declared `trap_options[].id`, so the custom sentinel is strictly
// limited to non-trap cards that actually declared options.
const showCustomOption = computed(
  () => !isTrap.value && !isArbitration.value && trapOptions.value.length > 0
)
// Arbitration rulings are a fixed, backend-validated option set: free text is only ever accepted
// as the mandatory `clarify_and_rework` clarification, never as a routable custom option.
const useCustomAnswer = computed(
  () => !isTrap.value && !isArbitration.value && customSelected.value
)
const customAnswerMissing = computed(
  () => useCustomAnswer.value && !answerText.value.trim()
)
// A mixed card still needs one routable top-level answer: either a declared option or custom text.
const mixedTopLevelReady = computed(() => {
  if (!hasMixedForm.value) return true
  if (useCustomAnswer.value) return Boolean(answerText.value.trim())
  return Boolean(selectedOption.value)
})

const answeredOptionLabel = computed(() => {
  const selected = props.card.selected_option
  if (!selected) return ''
  return trapOptions.value.find((opt) => opt.id === selected)?.label ?? selected
})

// ---------------------------------------------------------------------------------------------
// Zero-click brief
// ---------------------------------------------------------------------------------------------

const shortCommit = computed(() =>
  (props.card.snapshot?.commit_sha ?? props.card.commit_sha ?? '').slice(0, 7)
)

const showBrief = computed(() =>
  Boolean(
    props.card.category ||
      props.card.tags?.length ||
      props.card.priority ||
      props.card.namespace ||
      props.card.context ||
      props.card.recommended_reason ||
      props.card.snapshot ||
      props.card.blocking_nodes?.length ||
      (props.card.blocking_count ?? 0) > 0
  )
)

// ---------------------------------------------------------------------------------------------
// Structured multi-question form
// ---------------------------------------------------------------------------------------------

interface QuestionDraft {
  selected: string[]
  text: string
}

const questions = computed<DecisionQuestion[]>(() => props.card.questions ?? [])
const hasStructuredQuestions = computed(() => questions.value.length > 0)

// A card may declare BOTH a top-level choice (`options`) and structured `questions`. Rendering only
// one of the two silently hides half of what the agent asked, so both surfaces stay visible and the
// submission carries the top-level answer together with the structured answers map.
const hasMixedForm = computed(
  () => !isTrap.value && hasStructuredQuestions.value && trapOptions.value.length > 0
)
const showTopLevelChoice = computed(() => trapOptions.value.length > 0)
// Structured-only cards keep their per-question notes and never grow an extra top-level note field.
const showTopLevelNote = computed(
  () => trapOptions.value.length > 0 || !hasStructuredQuestions.value
)

const questionDrafts = ref<Record<string, QuestionDraft>>({})

function draftFor(id: string): QuestionDraft {
  return questionDrafts.value[id] ?? { selected: [], text: '' }
}

function resetQuestionDrafts() {
  const next: Record<string, QuestionDraft> = {}
  for (const question of questions.value) {
    const previous = questionDrafts.value[question.id]
    next[question.id] = {
      selected: previous ? [...previous.selected] : [],
      text: previous?.text ?? ''
    }
  }
  questionDrafts.value = next
}

watch(questions, resetQuestionDrafts, { immediate: true })

function isQuestionSelected(questionId: string, option: string): boolean {
  return draftFor(questionId).selected.includes(option)
}

function toggleQuestionOption(question: DecisionQuestion, option: string) {
  const draft = draftFor(question.id)
  let selected: string[]
  if (question.multi_select) {
    selected = draft.selected.includes(option)
      ? draft.selected.filter((candidate) => candidate !== option)
      : [...draft.selected, option]
  } else {
    selected = [option]
  }
  questionDrafts.value = {
    ...questionDrafts.value,
    [question.id]: { ...draft, selected }
  }
}

function setQuestionNote(questionId: string, text: string) {
  const draft = draftFor(questionId)
  questionDrafts.value = {
    ...questionDrafts.value,
    [questionId]: { ...draft, text }
  }
}

function isQuestionAnswered(question: DecisionQuestion): boolean {
  const draft = draftFor(question.id)
  return draft.selected.length > 0 || draft.text.trim() !== ''
}

const structuredComplete = computed(() =>
  questions.value.every((question) => isQuestionAnswered(question))
)

const answeredEntries = computed(() => {
  const answers = props.card.answers ?? {}
  const ids = Object.keys(answers)
  if (!ids.length) return []
  const declaredOrder = questions.value.map((question) => question.id)
  const sorted = [...ids].sort((left, right) => {
    const li = declaredOrder.indexOf(left)
    const ri = declaredOrder.indexOf(right)
    if (li === -1 && ri === -1) return left.localeCompare(right)
    if (li === -1) return 1
    if (ri === -1) return -1
    return li - ri
  })
  return sorted.map((id) => ({
    id,
    question: questions.value.find((question) => question.id === id)?.question ?? id,
    selected: answers[id]?.selected_options ?? [],
    text: answers[id]?.text ?? ''
  }))
})
const hasAnsweredAnswers = computed(() => answeredEntries.value.length > 0)

function optionHint(question: DecisionQuestion, option: string): string {
  return question.option_hints?.[option] ?? ''
}

// ---------------------------------------------------------------------------------------------
// Ticketed zero-egress sandbox widget
// ---------------------------------------------------------------------------------------------

const WIDGET_MIN_HEIGHT = 140
const WIDGET_MAX_HEIGHT = 560
const WIDGET_RESIZE_DEADBAND = 4
const WIDGET_RESIZE_THROTTLE_MS = 150

const hasWidget = computed(
  () => Boolean(props.card.has_widget) || Boolean(props.card.widget_html)
)
const widgetExpanded = ref(props.card.status === 'PENDING' && hasWidget.value)
const widgetSrc = ref('')
const widgetFallbackSrc = ref('')
const widgetTicketError = ref('')
const widgetHeight = ref(240)
const widgetFrameRef = ref<HTMLIFrameElement | null>(null)
let ticketReqSeq = 0
let lastResizeAppliedAt = 0

const shouldMountIframe = computed(
  () => hasWidget.value && widgetExpanded.value && props.visible !== false
)

// Agent-authored HTML is untrusted: the fallback always runs inside the same opaque-origin
// sandbox, with an inline CSP that forbids every network channel.
const WIDGET_FALLBACK_CSP =
  "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; " +
  "img-src data: blob:; font-src data:; connect-src 'none'; form-action 'none'"

function buildWidgetFallbackDoc(html: string): string {
  const meta = `<meta http-equiv="Content-Security-Policy" content="${WIDGET_FALLBACK_CSP}">`
  if (/<head[^>]*>/i.test(html)) {
    return html.replace(/<head[^>]*>/i, (match) => `${match}${meta}`)
  }
  return `<!DOCTYPE html><html><head>${meta}</head><body>${html}</body></html>`
}

async function loadWidget(mounted: boolean) {
  const seq = ++ticketReqSeq
  if (!mounted) {
    widgetSrc.value = ''
    widgetFallbackSrc.value = ''
    widgetTicketError.value = ''
    return
  }
  widgetTicketError.value = ''
  widgetFallbackSrc.value = ''
  try {
    const ticket = await mintDecisionWidgetTicket(
      props.card.run_id,
      props.card.card_id,
      props.card.node_addr
    )
    // A collapsed/hidden/switched card invalidates the in-flight mint.
    if (seq !== ticketReqSeq || !shouldMountIframe.value) return
    if (!ticket?.ticket) {
      throw new Error('Server did not return a widget ticket')
    }
    widgetSrc.value = buildDecisionWidgetUrl(
      props.card.run_id,
      props.card.card_id,
      ticket.ticket
    )
  } catch (err) {
    if (seq !== ticketReqSeq || !shouldMountIframe.value) return
    widgetSrc.value = ''
    if (props.card.widget_html) {
      widgetFallbackSrc.value = buildWidgetFallbackDoc(props.card.widget_html)
      return
    }
    widgetTicketError.value =
      err instanceof Error ? err.message : 'Widget preview unavailable'
  }
}

watch(shouldMountIframe, (mounted) => void loadWidget(mounted), { immediate: true })

// A card leaving PENDING is history: sleep the sandbox immediately.
watch(
  () => props.card.status,
  (status) => {
    if (status !== 'PENDING') {
      widgetExpanded.value = false
    }
  }
)

// A different card must never inherit the previous card's expanded widget state.
watch(
  () => props.card.card_id,
  () => {
    widgetExpanded.value = props.card.status === 'PENDING' && hasWidget.value
  }
)

function toggleWidgetPreview() {
  widgetExpanded.value = !widgetExpanded.value
}

function applyWidgetHeight(height: number) {
  const clamped = Math.min(
    WIDGET_MAX_HEIGHT,
    Math.max(WIDGET_MIN_HEIGHT, Math.round(height))
  )
  if (Math.abs(clamped - widgetHeight.value) < WIDGET_RESIZE_DEADBAND) return
  const now = Date.now()
  if (now - lastResizeAppliedAt < WIDGET_RESIZE_THROTTLE_MS) return
  lastResizeAppliedAt = now
  widgetHeight.value = clamped
}

function onWidgetMessage(event: MessageEvent) {
  const frame = widgetFrameRef.value
  if (!frame || event.source !== frame.contentWindow) return
  // The sandbox deliberately omits same-origin privileges, so the frame reports the opaque
  // origin as the literal "null".
  if (event.origin !== 'null') return
  const data = event.data as { type?: unknown; height?: unknown } | null
  if (!data || typeof data !== 'object' || data.type !== 'sofa-widget-resize') return
  const height = data.height
  if (typeof height !== 'number' || !Number.isFinite(height)) return
  applyWidgetHeight(height)
}

onMounted(() => {
  window.addEventListener('message', onWidgetMessage)
})

onUnmounted(() => {
  window.removeEventListener('message', onWidgetMessage)
  // Invalidate every pending mint so a late response can never touch an unmounted component.
  ticketReqSeq += 1
})

// ---------------------------------------------------------------------------------------------
// Submission
// ---------------------------------------------------------------------------------------------

const canSubmit = computed(() => {
  if (props.submitting) return false
  if (hasStructuredQuestions.value) {
    // Mixed cards additionally need a routable top-level answer; structured-only cards do not.
    return structuredComplete.value && mixedTopLevelReady.value
  }
  if (feedbackMissing.value) return false
  if (customAnswerMissing.value) return false
  if (isTrap.value) return Boolean(selectedOption.value)
  if (useCustomAnswer.value) return true
  return Boolean(selectedOption.value) || Boolean(answerText.value.trim())
})

const showQuickAdopt = computed(
  () => !isTrap.value && !hasStructuredQuestions.value && Boolean(props.card.recommended)
)

const prNumber = computed(() => {
  const match = `${props.card.question ?? ''}`.match(/#(\d+)/)
  return match ? match[1] : ''
})

const prURL = computed(() => {
  const match = `${props.card.question ?? ''} ${props.card.context ?? ''}`.match(/https?:\/\/[^\s)]+/)
  return match ? match[0].replace(/[.,;]+$/, '') : ''
})

function openArtifact(art: PublishedArtifact) {
  if (isHtmlArtifact(art)) {
    previewArtifact.value = art
    textPreviewArtifact.value = null
    linkArtifact.value = null
    return
  }
  if (isTextPreviewableArtifact(art)) {
    textPreviewArtifact.value = art
    previewArtifact.value = null
    linkArtifact.value = null
    return
  }
  linkArtifact.value = art
  previewArtifact.value = null
  textPreviewArtifact.value = null
}

function openArtifactDownload(art: PublishedArtifact) {
  openArtifact(art)
}

function selectCustomOption() {
  customSelected.value = true
  selectedOption.value = ''
}

function collectStructuredAnswers(): Record<string, DecisionAnswer> | null {
  const answers: Record<string, DecisionAnswer> = {}
  for (const question of questions.value) {
    const draft = draftFor(question.id)
    const selected = [...draft.selected]
    const text = draft.text.trim()
    if (!selected.length && !text) return null
    const answer: DecisionAnswer = {}
    if (selected.length) answer.selected_options = selected
    if (text) answer.text = text
    answers[question.id] = answer
  }
  return answers
}

// The legacy top-level answer is `selected_option` + `answer_text`. A custom answer travels as pure
// text so it can never be mistaken for a declared option id.
function topLevelAnswerPayload(): Pick<RespondDecisionPayload, 'selected_option' | 'answer_text'> {
  if (useCustomAnswer.value) {
    return { selected_option: undefined, answer_text: answerText.value.trim() }
  }
  return { selected_option: selectedOption.value || undefined, answer_text: answerText.value }
}

function submitStructured() {
  if (props.submitting || !questions.value.length) return
  const answers = collectStructuredAnswers()
  if (!answers) return
  emit('respond', props.card.card_id, {
    run_id: props.card.run_id,
    node_addr: props.card.node_addr,
    answers,
    ...grantPayload()
  })
}

// Mixed cards answer the top-level choice AND every structured question in one request.
function submitMixed() {
  if (props.submitting || !hasMixedForm.value) return
  if (!mixedTopLevelReady.value) return
  const answers = collectStructuredAnswers()
  if (!answers) return
  emit('respond', props.card.card_id, {
    run_id: props.card.run_id,
    node_addr: props.card.node_addr,
    ...topLevelAnswerPayload(),
    answers,
    ...grantPayload()
  })
}

function adoptRecommended() {
  if (props.submitting || !props.card.recommended) return
  emit('respond', props.card.card_id, {
    run_id: props.card.run_id,
    node_addr: props.card.node_addr,
    selected_option: props.card.recommended,
    answer_text: answerText.value,
    ...grantPayload()
  })
}

function submitForm() {
  if (hasMixedForm.value) {
    submitMixed()
    return
  }
  if (hasStructuredQuestions.value) {
    submitStructured()
    return
  }
  submitChoice()
}

function submitArbitration(
  option: 'approve_e2' | 'adopt_expert1' | 'adopt_expert2'
) {
  if (props.submitting) return
  emit('respond', props.card.card_id, {
    run_id: props.card.run_id,
    node_addr: props.card.node_addr,
    selected_option: option,
    answer_text: '',
    ...grantPayload()
  })
}

function submitArbitrationClarification() {
  const text = arbitrationClarification.value.trim()
  if (props.submitting || !text) return
  emit('respond', props.card.card_id, {
    run_id: props.card.run_id,
    node_addr: props.card.node_addr,
    selected_option: 'clarify_and_rework',
    answer_text: text,
    ...grantPayload()
  })
}

function submitChoice(optionId?: string) {
  if (props.submitting) return
  const selected = optionId ?? selectedOption.value
  if (isTrap.value && !selected) return
  if (!optionId && feedbackMissing.value) return
  if (!optionId && customAnswerMissing.value) return
  if (!optionId && useCustomAnswer.value) {
    emit('respond', props.card.card_id, {
      run_id: props.card.run_id,
      node_addr: props.card.node_addr,
      selected_option: undefined,
      answer_text: answerText.value.trim(),
      ...grantPayload()
    })
    return
  }
  emit('respond', props.card.card_id, {
    run_id: props.card.run_id,
    node_addr: props.card.node_addr,
    selected_option: selected || undefined,
    answer_text: answerText.value,
    ...grantPayload()
  })
}
</script>

<template>
  <article
    class="card decision-card"
    :class="{ 'in-timeline': inTimeline }"
    :data-decision-id="card.card_id"
  >
    <div class="row" style="justify-content: space-between">
      <div class="row">
        <span class="badge">{{ card.kind }}</span>
        <span class="badge" :class="`status-${card.status === 'PENDING' ? 'WAITING_HUMAN' : 'SUCCEEDED'}`">
          {{ card.status }}
        </span>
        <span class="mono">{{ card.run_id }} / {{ card.node_addr }}</span>
        <span class="badge mono">e{{ card.epoch }}</span>
        <span v-if="card.trap_type" class="badge mono">trap:{{ card.trap_type }}</span>
      </div>
      <span class="muted mono">{{ card.card_id }}</span>
    </div>

    <section
      v-if="showBrief"
      class="card-brief"
      :data-testid="`decision-brief-${card.card_id}`"
    >
      <div class="row brief-meta">
        <span
          v-if="card.category"
          class="badge"
          :data-testid="`decision-brief-category-${card.card_id}`"
        >
          {{ card.category }}
        </span>
        <span
          v-if="card.priority"
          class="badge"
          :data-testid="`decision-brief-priority-${card.card_id}`"
        >
          {{ card.priority }}
        </span>
        <span
          v-if="card.namespace"
          class="badge mono"
          :data-testid="`decision-brief-namespace-${card.card_id}`"
        >
          {{ card.namespace }}
        </span>
        <span
          v-for="tag in card.tags ?? []"
          :key="tag"
          class="badge brief-tag"
          :data-testid="`decision-brief-tag-${card.card_id}-${tag}`"
        >
          #{{ tag }}
        </span>
      </div>

      <p
        v-if="card.context"
        class="muted brief-context"
        :data-testid="`decision-brief-context-${card.card_id}`"
      >
        {{ card.context }}
      </p>

      <p
        v-if="card.recommended_reason"
        class="brief-reason"
        :data-testid="`decision-brief-reason-${card.card_id}`"
      >
        <span class="badge">recommended</span>
        <span class="muted">{{ card.recommended_reason }}</span>
      </p>

      <div
        v-if="card.snapshot || (card.blocking_nodes?.length ?? 0) > 0 || (card.blocking_count ?? 0) > 0"
        class="brief-grid"
      >
        <div v-if="card.snapshot" class="brief-col">
          <div class="brief-line">
            <span class="muted">node</span>
            <span class="mono">{{ card.snapshot.node_kind }}</span>
          </div>
          <div v-if="card.snapshot.work_branch" class="brief-line">
            <span class="muted">branch</span>
            <span class="mono">{{ card.snapshot.work_branch }}</span>
          </div>
          <div v-if="shortCommit" class="brief-line">
            <span class="muted">commit</span>
            <span class="mono" :data-testid="`decision-brief-commit-${card.card_id}`">
              {{ shortCommit }}
            </span>
          </div>
          <div v-if="card.snapshot.recent_human_context" class="brief-line">
            <span class="muted">human</span>
            <span>{{ card.snapshot.recent_human_context }}</span>
          </div>
        </div>

        <div class="brief-col">
          <div class="brief-block">
            <span class="muted">downstream</span>
            <p
              v-if="card.blocking_nodes?.length"
              class="mono"
              :data-testid="`decision-brief-blocking-${card.card_id}`"
            >
              {{ card.blocking_count ?? card.blocking_nodes.length }} blocking ·
              {{ card.blocking_nodes.join(', ') }}
            </p>
            <p
              v-else
              class="muted"
              :data-testid="`decision-brief-blocking-${card.card_id}`"
            >
              0 downstream
            </p>
          </div>
          <div v-if="card.snapshot?.completed?.length" class="brief-block">
            <span class="muted">completed</span>
            <ul>
              <li v-for="item in card.snapshot.completed" :key="item">{{ item }}</li>
            </ul>
          </div>
          <div v-if="card.snapshot?.test_evidence?.length" class="brief-block">
            <span class="muted">test evidence</span>
            <ul>
              <li v-for="item in card.snapshot.test_evidence" :key="item">{{ item }}</li>
            </ul>
          </div>
        </div>
      </div>
    </section>

    <div
      v-if="isPRClosed"
      class="pr-closed-banner"
      :data-testid="`pr-closed-card-${card.card_id}`"
    >
      <div class="pr-closed-title">
        Closed PR<span v-if="prNumber"> #{{ prNumber }}</span> was not merged
      </div>
      <div v-if="card.question" class="question-text">{{ card.question }}</div>
      <a
        v-if="prURL"
        :href="prURL"
        target="_blank"
        rel="noopener noreferrer"
        class="mono"
        :data-testid="`pr-closed-link-${card.card_id}`"
      >
        {{ prURL }}
      </a>
    </div>

    <template v-else>
      <p v-if="card.question" class="question-text">{{ card.question }}</p>
      <p v-if="card.pause_reason" class="question-text">{{ card.pause_reason }}</p>
    </template>

    <div v-if="card.artifacts?.length" class="row">
      <template v-for="art in card.artifacts" :key="art.id">
        <button
          v-if="isHtmlArtifact(art)"
          type="button"
          class="primary"
          @click="openArtifact(art)"
        >
          Preview Sandbox HTML
        </button>
        <button
          v-else-if="isTextPreviewableArtifact(art)"
          type="button"
          @click="openArtifact(art)"
        >
          Preview {{ art.rel_path || art.name }}
        </button>
        <button v-else type="button" @click="openArtifactDownload(art)">
          Open / Download {{ art.rel_path || art.name }}
        </button>
      </template>
    </div>

    <ArtifactSandboxPreview
      v-if="previewArtifact"
      :run-id="card.run_id"
      :artifact-id="previewArtifact.id"
      :title="previewArtifact.rel_path || previewArtifact.name"
    />

    <ArtifactTextPreview
      v-if="textPreviewArtifact"
      :run-id="card.run_id"
      :artifact-id="textPreviewArtifact.id"
      :title="textPreviewArtifact.rel_path || textPreviewArtifact.name"
    />

    <ArtifactLinkActions
      v-if="linkArtifact"
      :run-id="card.run_id"
      :artifact-id="linkArtifact.id"
      :title="linkArtifact.rel_path || linkArtifact.name"
    />

    <section v-if="hasWidget" class="widget-box" data-testid="decision-widget-box">
      <div class="row widget-header">
        <span class="mono">Concept Widget</span>
        <span class="badge">sandbox: null-origin · connect-src 'none'</span>
        <button
          type="button"
          data-testid="btn-toggle-widget-preview"
          @click="toggleWidgetPreview"
        >
          {{ widgetExpanded ? 'Hide' : 'Show' }} Concept Widget
        </button>
      </div>

      <template v-if="shouldMountIframe">
        <iframe
          v-if="widgetSrc || widgetFallbackSrc"
          ref="widgetFrameRef"
          class="widget-frame"
          data-testid="decision-widget-iframe"
          sandbox="allow-scripts"
          referrerpolicy="no-referrer"
          loading="lazy"
          :src="widgetSrc || undefined"
          :srcdoc="widgetSrc ? undefined : widgetFallbackSrc || undefined"
          :style="{ height: `${widgetHeight}px` }"
          title="Decision concept widget (sandboxed)"
        />
        <p
          v-else-if="widgetTicketError"
          class="muted"
          :data-testid="`decision-widget-unavailable-${card.card_id}`"
        >
          Widget preview unavailable: {{ widgetTicketError }}
        </p>
        <p v-else class="muted">Loading concept widget…</p>
      </template>
    </section>

    <template v-if="card.status === 'PENDING'">
      <div v-if="isPRClosed" class="pr-closed-actions">
        <textarea
          v-model="answerText"
          rows="2"
          :data-testid="`feedback-${card.card_id}`"
          placeholder="Optional note for the chosen intervention..."
        />
        <div class="row">
          <button
            v-for="opt in trapOptions"
            :key="opt.id"
            type="button"
            :class="opt.id === 'abort_run' ? 'danger' : 'primary'"
            :data-testid="`pr-action-${card.card_id}-${opt.id}`"
            :disabled="submitting"
            @click="submitChoice(opt.id)"
          >
            {{ opt.label }}
          </button>
        </div>
      </div>

      <div v-else-if="isArbitration" class="arbitration-form" :data-testid="`arbitration-card-${card.card_id}`">
        <div class="row arbitration-header">
          <span class="badge arbitration-status" :data-testid="`arbitration-status-${card.card_id}`">
            {{ arbitrationStatusLabel }}
          </span>
          <span v-if="arbitration" class="badge mono">round {{ arbitration.trigger_round }}</span>
        </div>

        <p
          v-if="arbitration?.route_reason"
          class="muted arbitration-reason"
          :data-testid="`arbitration-route-reason-${card.card_id}`"
        >
          {{ arbitration.route_reason }}
        </p>

        <section class="arbitration-qc">
          <div class="row">
            <span class="badge">QC rejected e2</span>
            <span v-if="arbitration?.failed_criteria?.length" class="muted">unmet criteria</span>
          </div>
          <p class="muted" :data-testid="`arbitration-qc-summary-${card.card_id}`">
            {{ arbitration?.qc_summary }}
          </p>
          <div
            v-if="arbitration?.failed_criteria?.length"
            class="row criteria-row"
            :data-testid="`arbitration-qc-criteria-${card.card_id}`"
          >
            <span
              v-for="criterion in arbitration.failed_criteria"
              :key="criterion"
              class="badge mono"
            >
              {{ criterion }}
            </span>
          </div>
        </section>

        <div class="arbitration-experts">
          <article
            v-for="entry in arbitrationExperts"
            :key="entry.role"
            class="arbitration-expert"
            :data-testid="`arbitration-expert-${card.card_id}-${entry.role}`"
          >
            <div class="row">
              <span class="badge mono">{{ entry.role }}</span>
              <span
                class="badge"
                :class="entry.opinion.verdict === 'overrule_qc' ? 'verdict-overrule' : 'verdict-uphold'"
                :data-testid="`arbitration-verdict-${card.card_id}-${entry.role}`"
              >
                {{ entry.opinion.verdict }}
              </span>
            </div>

            <div v-if="entry.opinion.failed_criteria?.length" class="row criteria-row">
              <span
                v-for="criterion in entry.opinion.failed_criteria"
                :key="criterion"
                class="badge mono"
              >
                {{ criterion }}
              </span>
            </div>

            <ul
              v-if="entry.opinion.evidence?.length"
              class="arbitration-evidence"
              :data-testid="`arbitration-evidence-${card.card_id}-${entry.role}`"
            >
              <li
                v-for="(evidence, index) in entry.opinion.evidence"
                :key="`${evidence.file}:${evidence.line}:${index}`"
                class="mono"
              >
                {{ evidence.file }}:{{ evidence.line
                }}<span v-if="evidence.quote" class="muted"> — {{ evidence.quote }}</span>
              </li>
            </ul>

            <p v-if="entry.opinion.root_cause" class="arbitration-line">
              <span class="muted">root cause</span>
              <span>{{ entry.opinion.root_cause }}</span>
            </p>
            <p
              v-if="entry.opinion.remediation_plan"
              class="arbitration-line"
              :data-testid="`arbitration-plan-${card.card_id}-${entry.role}`"
            >
              <span class="muted">plan</span>
              <span>{{ entry.opinion.remediation_plan }}</span>
            </p>
            <p class="arbitration-line arbitration-summary">
              <span class="muted">summary</span>
              <span>{{ entry.opinion.summary }}</span>
            </p>
          </article>
        </div>

        <div class="row arbitration-actions">
          <button
            type="button"
            class="primary"
            :data-testid="`arbitration-action-${card.card_id}-approve_e2`"
            :disabled="submitting"
            @click="submitArbitration('approve_e2')"
          >
            Approve e2 as-is (skip work + QC)
          </button>
          <template v-if="!arbitration?.is_override_confirm">
            <button
              type="button"
              :data-testid="`arbitration-action-${card.card_id}-adopt_expert1`"
              :disabled="submitting"
              @click="submitArbitration('adopt_expert1')"
            >
              Adopt expert1 plan (run e3)
            </button>
            <button
              type="button"
              :data-testid="`arbitration-action-${card.card_id}-adopt_expert2`"
              :disabled="submitting"
              @click="submitArbitration('adopt_expert2')"
            >
              Adopt expert2 plan (run e3)
            </button>
          </template>
          <button
            type="button"
            :data-testid="`arbitration-action-${card.card_id}-clarify_and_rework`"
            :disabled="submitting"
            @click="clarifyExpanded = !clarifyExpanded"
          >
            Add clarification and rework (run e3)
          </button>
        </div>

        <div v-if="clarifyExpanded" class="arbitration-clarify">
          <textarea
            v-model="arbitrationClarification"
            rows="3"
            :data-testid="`arbitration-answer-${card.card_id}`"
            placeholder="Required: the exact plan the e3 rework and the fresh QC must follow..."
          />
          <p
            v-if="arbitrationClarifyMissing"
            class="hint"
            :data-testid="`arbitration-answer-required-${card.card_id}`"
          >
            Enter a clarification before submitting.
          </p>
          <button
            type="button"
            class="primary"
            :data-testid="`arbitration-submit-clarify-${card.card_id}`"
            :disabled="submitting || arbitrationClarifyMissing"
            @click="submitArbitrationClarification"
          >
            Submit clarification and rework
          </button>
        </div>
      </div>

      <div
        v-else
        class="decision-form"
        :class="{ 'mixed-form': hasMixedForm }"
        :data-testid="
          hasMixedForm
            ? `decision-mixed-form-${card.card_id}`
            : `decision-form-${card.card_id}`
        "
      >
        <div v-if="showTopLevelChoice" class="options-list">
          <label v-for="opt in trapOptions" :key="opt.id" class="row option-item">
            <input
              v-model="selectedOption"
              type="radio"
              :name="`opt-${card.card_id}`"
              :value="opt.id"
              :data-testid="`trap-option-${card.card_id}-${opt.id}`"
              @change="customSelected = false"
            />
            <span :data-testid="`trap-option-label-${card.card_id}-${opt.id}`">{{ opt.label }}</span>
            <span v-if="opt.require_feedback" class="badge">feedback required</span>
            <span v-if="opt.id === card.recommended" class="badge">recommended</span>
          </label>
          <label v-if="showCustomOption" class="row option-item">
            <input
              :checked="customSelected"
              type="radio"
              :name="`opt-${card.card_id}`"
              :value="CUSTOM_OPTION_ID"
              :data-testid="`decision-option-custom-${card.card_id}`"
              @change="selectCustomOption"
            />
            <span :data-testid="`decision-option-custom-label-${card.card_id}`">
              Other (Custom answer)
            </span>
          </label>
        </div>

        <textarea
          v-if="showTopLevelNote"
          v-model="answerText"
          rows="2"
          :data-testid="`feedback-${card.card_id}`"
          placeholder="Reply, clarification, or required rework reason..."
        />

        <p
          v-if="feedbackMissing"
          class="hint"
          :data-testid="`feedback-required-${card.card_id}`"
        >
          This option requires a reason before it can be submitted.
        </p>

        <p
          v-if="customAnswerMissing"
          class="hint"
          :data-testid="`custom-answer-required-${card.card_id}`"
        >
          Please enter your custom answer before submitting.
        </p>

        <div
          v-if="hasStructuredQuestions"
          class="multi-form"
          :data-testid="`decision-multi-form-${card.card_id}`"
        >
          <div
            v-for="question in questions"
            :key="question.id"
            class="question-block"
            :data-question-id="question.id"
          >
            <p class="question-text">{{ question.question }}</p>
            <span v-if="question.multi_select" class="badge">multi-select</span>

            <div v-if="question.options?.length" class="options-list">
              <label
                v-for="option in question.options"
                :key="option"
                class="row option-item"
              >
                <input
                  v-if="question.multi_select"
                  type="checkbox"
                  :checked="isQuestionSelected(question.id, option)"
                  :data-testid="`question-option-${card.card_id}-${question.id}-${option}`"
                  @change="toggleQuestionOption(question, option)"
                />
                <input
                  v-else
                  type="radio"
                  :name="`question-${card.card_id}-${question.id}`"
                  :checked="isQuestionSelected(question.id, option)"
                  :data-testid="`question-option-${card.card_id}-${question.id}-${option}`"
                  @change="toggleQuestionOption(question, option)"
                />
                <span class="mono">{{ option }}</span>
                <span
                  v-if="optionHint(question, option)"
                  class="muted hint"
                  :data-testid="`question-hint-${card.card_id}-${question.id}-${option}`"
                >
                  {{ optionHint(question, option) }}
                </span>
              </label>
            </div>

            <textarea
              rows="2"
              :value="draftFor(question.id).text"
              :data-testid="`question-note-${card.card_id}-${question.id}`"
              placeholder="Optional note for this question..."
              @input="
                setQuestionNote(question.id, ($event.target as HTMLTextAreaElement).value)
              "
            />
          </div>
        </div>

        <div
          v-if="showWritablePathApproval"
          class="writable-paths-request"
          :data-testid="`requested-writable-paths-${card.card_id}`"
        >
          <div class="row writable-paths-head">
            <span class="badge">Writable paths requested</span>
            <span class="muted">Approve temporary write access while answering.</span>
          </div>
          <div class="writable-paths-list">
            <label
              v-for="(path, index) in requestedWritablePaths"
              :key="path"
              class="row option-item writable-path-option"
            >
              <input
                type="checkbox"
                :checked="isWritablePathSelected(path)"
                :data-testid="`writable-path-option-${card.card_id}-${index}`"
                @change="toggleWritablePath(path)"
              />
              <span class="mono">{{ path }}</span>
            </label>
          </div>
          <textarea
            v-model="customWritablePath"
            rows="2"
            class="writable-path-custom"
            :data-testid="`writable-path-custom-${card.card_id}`"
            placeholder="Additional path(s) or glob(s), one per line (optional)"
          />
          <span class="muted hint">
            One path or glob per line. Commas are preserved as part of the path/glob.
          </span>
        </div>

        <div class="row submit-row">
          <button
            type="button"
            class="primary"
            :data-testid="`submit-decision-${card.card_id}`"
            :disabled="!canSubmit"
            @click="submitForm"
          >
            Submit Decision
          </button>
          <span
            v-if="hasStructuredQuestions && !structuredComplete"
            class="muted"
            :data-testid="`decision-multi-form-incomplete-${card.card_id}`"
          >
            Answer every question to enable submit.
          </span>
          <span
            v-if="hasMixedForm && structuredComplete && !mixedTopLevelReady"
            class="muted"
            :data-testid="`decision-mixed-form-incomplete-${card.card_id}`"
          >
            Choose an option or enter a custom answer for the top-level question.
          </span>
          <button
            v-if="showQuickAdopt"
            type="button"
            :data-testid="`quick-adopt-recommended-${card.card_id}`"
            :disabled="submitting"
            :title="card.recommended_reason || ''"
            @click="adoptRecommended"
          >
            Adopt recommended: {{ card.recommended }}
          </button>
        </div>
        <p
          v-if="showQuickAdopt && card.recommended_reason"
          class="muted hint"
          :data-testid="`recommended-reason-${card.card_id}`"
        >
          {{ card.recommended_reason }}
        </p>
      </div>
    </template>

    <div
      v-else-if="card.status === 'ANSWERED'"
      class="answered-summary"
      :data-testid="`decision-answered-summary-${card.card_id}`"
    >
      <template v-if="card.selected_option">
        <div class="row">
          <span class="badge">Selected</span>
          <span class="mono">{{ answeredOptionLabel }}</span>
        </div>
        <p v-if="card.answer_text" class="muted">{{ card.answer_text }}</p>
      </template>
      <template v-else-if="card.answer_text">
        <div class="row">
          <span class="badge">Custom answer</span>
        </div>
        <p class="muted">{{ card.answer_text }}</p>
      </template>

      <div
        v-if="hasAnsweredAnswers"
        class="answered-answers"
        :data-testid="`decision-answers-${card.card_id}`"
      >
        <div v-for="entry in answeredEntries" :key="entry.id" class="answered-answer">
          <div class="row">
            <span class="badge">{{ entry.id }}</span>
            <span class="muted">{{ entry.question }}</span>
          </div>
          <p v-if="entry.selected.length" class="mono">{{ entry.selected.join(', ') }}</p>
          <p v-if="entry.text" class="muted">{{ entry.text }}</p>
        </div>
      </div>

      <div
        v-if="grantedWritablePaths.length"
        class="answered-grants"
        :data-testid="`decision-granted-writable-paths-${card.card_id}`"
      >
        <div class="row">
          <span class="badge">Cumulative granted writable paths</span>
        </div>
        <div class="row grant-badges">
          <span
            v-for="(path, index) in grantedWritablePaths"
            :key="path"
            class="badge mono"
            :data-testid="`decision-granted-writable-path-${card.card_id}-${index}`"
          >
            {{ path }}
          </span>
        </div>
      </div>
    </div>

    <div
      v-else-if="card.status === 'INVALIDATED' && card.invalidated_reason"
      class="answered-summary invalidated-summary"
      :data-testid="`decision-invalidated-summary-${card.card_id}`"
    >
      <div class="row">
        <span class="badge">INVALIDATED</span>
      </div>
      <p class="muted">{{ card.invalidated_reason }}</p>
    </div>
  </article>
</template>

<style scoped>
.decision-card {
  display: flex;
  flex-direction: column;
  gap: 0.7rem;
}

.question-text {
  margin: 0;
  font-weight: 600;
}

.card-brief {
  display: flex;
  flex-direction: column;
  gap: 0.45rem;
  border: 1px solid #334155;
  border-radius: 8px;
  padding: 0.65rem 0.8rem;
  background: rgba(15, 23, 42, 0.55);
}

.brief-meta {
  flex-wrap: wrap;
}

.brief-tag {
  opacity: 0.85;
}

.brief-context {
  margin: 0;
  white-space: pre-wrap;
}

.brief-reason {
  margin: 0;
  display: flex;
  gap: 0.4rem;
  align-items: baseline;
}

.brief-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  gap: 0.5rem 1rem;
}

.brief-col {
  display: flex;
  flex-direction: column;
  gap: 0.3rem;
  min-width: 0;
}

.brief-line {
  display: flex;
  gap: 0.4rem;
  min-width: 0;
  overflow-wrap: anywhere;
}

.brief-block ul {
  margin: 0.15rem 0 0;
  padding-left: 1.1rem;
}

.multi-form,
.question-block {
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
}

.multi-form {
  gap: 0.9rem;
}

.option-item {
  min-height: 44px;
  align-items: center;
  gap: 0.5rem;
}

.option-item span {
  overflow-wrap: anywhere;
}

.widget-box {
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
  border: 1px solid #1e40af;
  border-radius: 8px;
  padding: 0.6rem 0.75rem;
  background: rgba(30, 64, 175, 0.12);
}

.widget-header {
  flex-wrap: wrap;
  justify-content: space-between;
}

.widget-frame {
  width: 100%;
  border: 1px solid #334155;
  border-radius: 6px;
  background: #0f172a;
}

.answered-answers {
  display: flex;
  flex-direction: column;
  gap: 0.4rem;
  border-top: 1px dashed #334155;
  padding-top: 0.45rem;
}

.answered-answer p {
  margin: 0;
  overflow-wrap: anywhere;
}

.submit-row {
  flex-wrap: wrap;
  align-items: center;
  padding-bottom: env(safe-area-inset-bottom, 0px);
}

@media (max-width: 640px) {
  .widget-frame {
    max-height: min(420px, 55dvh);
  }

  .brief-grid {
    grid-template-columns: 1fr;
  }
}

.pr-closed-banner {
  background: #451a03;
  border: 1px solid #b45309;
  border-radius: 8px;
  padding: 0.75rem 0.9rem;
  display: flex;
  flex-direction: column;
  gap: 0.4rem;
}

.pr-closed-title {
  color: #fdba74;
  font-weight: 700;
}

.pr-closed-actions {
  display: flex;
  flex-direction: column;
  gap: 0.55rem;
}

.arbitration-form {
  display: flex;
  flex-direction: column;
  gap: 0.75rem;
}

.arbitration-header {
  flex-wrap: wrap;
}

.arbitration-status {
  background: #7c2d12;
  border: 1px solid #ea580c;
  color: #fed7aa;
}

.arbitration-reason {
  margin: 0;
}

.arbitration-qc {
  display: flex;
  flex-direction: column;
  gap: 0.4rem;
  border: 1px solid #7f1d1d;
  border-radius: 8px;
  padding: 0.65rem 0.8rem;
  background: rgba(127, 29, 29, 0.18);
}

.arbitration-qc p {
  margin: 0;
  overflow-wrap: anywhere;
}

.criteria-row {
  flex-wrap: wrap;
  gap: 0.35rem;
}

.arbitration-experts {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(260px, 1fr));
  gap: 0.7rem;
}

.arbitration-expert {
  display: flex;
  flex-direction: column;
  gap: 0.4rem;
  border: 1px solid #334155;
  border-radius: 8px;
  padding: 0.65rem 0.8rem;
  background: rgba(15, 23, 42, 0.55);
  min-width: 0;
}

.verdict-overrule {
  background: #14532d;
  border: 1px solid #16a34a;
  color: #bbf7d0;
}

.verdict-uphold {
  background: #7f1d1d;
  border: 1px solid #dc2626;
  color: #fecaca;
}

.arbitration-evidence {
  margin: 0;
  padding-left: 1.1rem;
  display: flex;
  flex-direction: column;
  gap: 0.2rem;
}

.arbitration-line {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 0.1rem;
  overflow-wrap: anywhere;
}

.arbitration-summary {
  border-top: 1px dashed #334155;
  padding-top: 0.35rem;
}

.arbitration-actions {
  flex-wrap: wrap;
  gap: 0.5rem;
}

.arbitration-clarify {
  display: flex;
  flex-direction: column;
  gap: 0.45rem;
  border: 1px solid #1e40af;
  border-radius: 8px;
  padding: 0.65rem 0.8rem;
  background: rgba(30, 64, 175, 0.12);
}

.arbitration-clarify button {
  align-self: flex-start;
}

.options-list {
  display: flex;
  flex-direction: column;
  gap: 0.35rem;
}

.hint {
  color: #fbbf24;
  margin: 0;
  font-size: 0.85rem;
}

.answered-summary {
  display: flex;
  flex-direction: column;
  gap: 0.4rem;
  border: 1px solid #334155;
  border-radius: 8px;
  padding: 0.65rem 0.8rem;
}

.invalidated-summary {
  border-color: #b45309;
}

.answered-summary p {
  margin: 0;
}

.error-text {
  color: #fca5a5;
  margin: 0;
}

.writable-paths-request {
  display: flex;
  flex-direction: column;
  gap: 0.4rem;
  border: 1px solid #1e40af;
  border-radius: 8px;
  padding: 0.55rem 0.7rem;
  background: rgba(30, 64, 175, 0.12);
}

.writable-paths-head {
  flex-wrap: wrap;
  gap: 0.4rem;
}

.writable-paths-list {
  display: flex;
  flex-direction: column;
  gap: 0.2rem;
}

.writable-path-custom {
  font-size: 0.8rem;
  padding: 0.3rem 0.45rem;
  border-radius: 5px;
  border: 1px solid #334155;
  background: #0f172a;
  color: inherit;
}

.answered-grants {
  display: flex;
  flex-direction: column;
  gap: 0.35rem;
  border-top: 1px dashed #334155;
  padding-top: 0.45rem;
}

.grant-badges {
  flex-wrap: wrap;
  gap: 0.3rem;
}
</style>
