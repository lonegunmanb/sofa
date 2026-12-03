<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type {
  DecisionCard,
  PublishedArtifact,
  RespondDecisionPayload,
  TrapOption
} from '../api/types'
import { isHtmlArtifact, isTextPreviewableArtifact } from '../lib/artifactKind'
import ArtifactSandboxPreview from './ArtifactSandboxPreview.vue'
import ArtifactTextPreview from './ArtifactTextPreview.vue'
import ArtifactLinkActions from './ArtifactLinkActions.vue'

const props = defineProps<{
  card: DecisionCard
  submitting?: boolean
}>()

const emit = defineEmits<{
  (e: 'respond', cardId: string, payload: RespondDecisionPayload): void
}>()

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
watch(trapOptions, (options) => {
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
const feedbackRequired = computed(() => Boolean(selectedTrapOption.value?.require_feedback))
const feedbackMissing = computed(() => feedbackRequired.value && !answerText.value.trim())

const canSubmit = computed(() => {
  if (props.submitting) return false
  if (feedbackMissing.value) return false
  if (isTrap.value) return Boolean(selectedOption.value)
  return Boolean(selectedOption.value) || Boolean(answerText.value.trim())
})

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

function submitChoice(optionId?: string) {
  if (props.submitting) return
  const selected = optionId ?? selectedOption.value
  if (isTrap.value && !selected) return
  if (!optionId && feedbackMissing.value) return
  emit('respond', props.card.card_id, {
    run_id: props.card.run_id,
    node_addr: props.card.node_addr,
    selected_option: selected || undefined,
    answer_text: answerText.value
  })
}
</script>

<template>
  <article class="card decision-card" :data-decision-id="card.card_id">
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
      <div v-if="card.context" class="muted">{{ card.context }}</div>
    </div>

    <template v-else>
      <p v-if="card.question" class="question-text">{{ card.question }}</p>
      <p v-if="card.pause_reason" class="question-text">{{ card.pause_reason }}</p>
      <p v-if="card.context" class="muted">{{ card.context }}</p>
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

      <template v-else>
        <div v-if="trapOptions.length" class="options-list">
          <label v-for="opt in trapOptions" :key="opt.id" class="row option-item">
            <input
              v-model="selectedOption"
              type="radio"
              :name="`opt-${card.card_id}`"
              :value="opt.id"
              :data-testid="`trap-option-${card.card_id}-${opt.id}`"
            />
            <span :data-testid="`trap-option-label-${card.card_id}-${opt.id}`">{{ opt.label }}</span>
            <span v-if="opt.require_feedback" class="badge">feedback required</span>
            <span v-if="opt.id === card.recommended" class="badge">recommended</span>
          </label>
        </div>

        <textarea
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

        <div class="row">
          <button
            type="button"
            class="primary"
            :data-testid="`submit-decision-${card.card_id}`"
            :disabled="!canSubmit"
            @click="submitChoice()"
          >
            Submit Decision
          </button>
        </div>
      </template>
    </template>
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

.error-text {
  color: #fca5a5;
  margin: 0;
}
</style>
