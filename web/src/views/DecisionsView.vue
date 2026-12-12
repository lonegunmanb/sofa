<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, shallowRef, watch } from 'vue'
import {
  connectWS,
  getDecision,
  listDecisions,
  respondDecision,
  type WSConnectionHandle
} from '../api/client'
import type {
  DecisionCard,
  DecisionCardStatus,
  DecisionCategory,
  RespondDecisionPayload
} from '../api/types'
import DecisionCardItem from '../components/DecisionCardItem.vue'
import { buildDecisionShareUrl, currentRoute, navigateTo, replaceDecisionUrl } from '../router'

const RUN_EVENT_TOPICS = ['sofa.run.events']
// A fan-out of node transitions must not fan out into one card query per frame.
const REFRESH_DEBOUNCE_MS = 300
const NARROW_MEDIA_QUERY = '(max-width: 1023px)'

const DECISION_CATEGORIES: DecisionCategory[] = [
  'release-gate',
  'security',
  'architecture',
  'schema-api',
  'env-compat',
  'product-ux'
]

const PRIORITY_LABELS: Record<string, string> = {
  ALL: 'ALL',
  P0: 'P0 全局阻塞',
  P1: 'P1 关键分支',
  P2: 'P2 局部微调'
}

type PriorityFilter = 'ALL' | 'P0' | 'P1' | 'P2'

const PRIORITY_KEYS: PriorityFilter[] = ['ALL', 'P0', 'P1', 'P2']

const PRIORITY_RANK: Record<string, number> = { P0: 0, P1: 1, P2: 2 }

const cards = shallowRef<DecisionCard[]>([])
const pinnedCard = shallowRef<DecisionCard | null>(null)
const selectedCardId = ref('')
const statusFilter = ref<DecisionCardStatus | ''>('PENDING')
const namespaceFilter = ref('')
const priorityFilter = ref<PriorityFilter>('ALL')
const categoryFilter = ref<DecisionCategory | ''>('')
const searchQuery = ref('')
const loading = ref(false)
const submitting = ref(false)
const errorMessage = ref('')
const newCardsBanner = ref('')
const mobilePane = ref<'list' | 'detail'>('list')
const isNarrow = ref(false)
/** Lightweight dirty tracker; 081a owns the real form state, so we only remember "user typed". */
const draftsByCard = ref<Record<string, { touched: boolean }>>({})

/** Cards answered in this session; a stale list payload must never resurrect them. */
const submittedCardIds = new Set<string>()

let wsHandle: WSConnectionHandle | null = null
let refreshTimer: ReturnType<typeof setTimeout> | null = null
let mediaQuery: MediaQueryList | null = null
let cardsLoaded = false
let resolvedDeepLinkKey = ''

// ---------------------------------------------------------------------------------------------
// Derived state
// ---------------------------------------------------------------------------------------------

function cardNamespace(card: DecisionCard): string {
  return (card.namespace ?? '').trim() || 'default'
}

function priorityRank(card: DecisionCard): number {
  return PRIORITY_RANK[card.priority ?? ''] ?? 3
}

function compareCards(left: DecisionCard, right: DecisionCard): number {
  const byPriority = priorityRank(left) - priorityRank(right)
  if (byPriority !== 0) return byPriority
  const byBlastRadius = (right.blocking_count ?? 0) - (left.blocking_count ?? 0)
  if (byBlastRadius !== 0) return byBlastRadius
  const leftCreated = left.created_at ?? ''
  const rightCreated = right.created_at ?? ''
  if (leftCreated !== rightCreated) return leftCreated < rightCreated ? -1 : 1
  if (left.card_id === right.card_id) return 0
  return left.card_id < right.card_id ? -1 : 1
}

function searchHaystack(card: DecisionCard): string {
  return [
    card.card_id,
    card.question ?? '',
    card.context ?? '',
    card.node_addr ?? '',
    card.run_id ?? '',
    card.recommended_reason ?? '',
    (card.tags ?? []).map((tag) => `#${tag}`).join(' '),
    (card.tags ?? []).join(' '),
    card.snapshot?.work_branch ?? ''
  ]
    .join(' ')
    .toLowerCase()
}

const queueCards = computed(() =>
  cards.value.filter((card) => !submittedCardIds.has(card.card_id))
)

const filteredCards = computed(() => {
  const needle = searchQuery.value.trim().toLowerCase()
  return queueCards.value
    .filter((card) => (statusFilter.value ? card.status === statusFilter.value : true))
    .filter((card) =>
      namespaceFilter.value ? cardNamespace(card) === namespaceFilter.value : true
    )
    .filter((card) =>
      priorityFilter.value === 'ALL' ? true : card.priority === priorityFilter.value
    )
    .filter((card) => (categoryFilter.value ? card.category === categoryFilter.value : true))
    .filter((card) => (needle ? searchHaystack(card).includes(needle) : true))
    .slice()
    .sort(compareCards)
})

interface NamespaceBucket {
  name: string
  pending: number
  hasP0: boolean
}

const namespaceBuckets = computed<NamespaceBucket[]>(() => {
  const buckets = new Map<string, NamespaceBucket>()
  for (const card of queueCards.value) {
    const name = cardNamespace(card)
    const bucket = buckets.get(name) ?? { name, pending: 0, hasP0: false }
    if (card.status === 'PENDING') {
      bucket.pending += 1
      if (card.priority === 'P0') bucket.hasP0 = true
    }
    buckets.set(name, bucket)
  }
  return [...buckets.values()].sort((left, right) => left.name.localeCompare(right.name))
})

const pendingCount = computed(
  () => filteredCards.value.filter((card) => card.status === 'PENDING').length
)

const cockpitVisible = computed(() => !isNarrow.value || mobilePane.value === 'detail')
const queueVisible = computed(() => !isNarrow.value || mobilePane.value === 'list')

const activeCard = computed<DecisionCard | null>(() => {
  if (pinnedCard.value) return pinnedCard.value
  return filteredCards.value.find((card) => card.card_id === selectedCardId.value) ?? null
})

const activeIndex = computed(() =>
  filteredCards.value.findIndex((card) => card.card_id === selectedCardId.value)
)

const canStepPrev = computed(() => !pinnedCard.value && activeIndex.value > 0)
const canStepNext = computed(
  () =>
    !pinnedCard.value &&
    activeIndex.value >= 0 &&
    activeIndex.value < filteredCards.value.length - 1
)

/** The one cockpit card holding the sandboxed iframe; every other slot is a hidden stash. */
function isCockpitActive(card: DecisionCard): boolean {
  return !pinnedCard.value && card.card_id === selectedCardId.value && cockpitVisible.value
}

function waitLabel(createdAt?: string): string {
  if (!createdAt) return ''
  const created = Date.parse(createdAt)
  if (Number.isNaN(created)) return ''
  const minutes = Math.max(0, Math.floor((Date.now() - created) / 60000))
  if (minutes < 60) return `等待 ${minutes}m`
  const hours = Math.floor(minutes / 60)
  if (hours < 24) return `等待 ${hours}h`
  return `等待 ${Math.floor(hours / 24)}d`
}

// ---------------------------------------------------------------------------------------------
// Loading & focus resolution
// ---------------------------------------------------------------------------------------------

function clearRefreshTimer() {
  if (refreshTimer === null) return
  clearTimeout(refreshTimer)
  refreshTimer = null
}

function isDecisionCard(value: unknown): value is DecisionCard {
  return Boolean(value) && typeof (value as DecisionCard).card_id === 'string'
}

function ensureSelection() {
  if (pinnedCard.value) return
  const list = filteredCards.value
  if (!list.length) {
    selectedCardId.value = ''
    return
  }
  if (!list.some((card) => card.card_id === selectedCardId.value)) {
    selectedCardId.value = list[0].card_id
  }
}

/**
 * The URL belongs to the queue only while it points at the current selection or at nothing. A
 * foreign `decisionId` (a deep link pinned or still resolving) must never be rewritten by a funnel
 * change, otherwise copying the link back would silently drop the operator's target.
 */
function ownsDecisionUrl(): boolean {
  const routeId = (currentRoute.value.decisionId ?? '').trim()
  return !routeId || routeId === selectedCardId.value
}

function focusCard(card: DecisionCard, syncUrl = true) {
  pinnedCard.value = null
  selectedCardId.value = card.card_id
  if (isNarrow.value) {
    mobilePane.value = 'detail'
  }
  if (syncUrl) {
    replaceDecisionUrl(card.card_id, card.run_id, card.node_addr)
  }
}

function stepFocus(delta: number) {
  if (pinnedCard.value) return
  const list = filteredCards.value
  if (!list.length) return
  const current = list.findIndex((card) => card.card_id === selectedCardId.value)
  const next = Math.min(list.length - 1, Math.max(0, current < 0 ? 0 : current + delta))
  const target = list[next]
  if (!target) return
  focusCard(target)
}

async function resolveDeepLink() {
  const route = currentRoute.value
  const decisionId = (route.decisionId ?? '').trim()
  if (!decisionId) {
    pinnedCard.value = null
    resolvedDeepLinkKey = ''
    return
  }
  const runId = (route.runId ?? '').trim()
  const nodeAddr = (route.nodeAddr ?? '').trim()
  const key = `${decisionId}|${runId}|${nodeAddr}`
  if (key === resolvedDeepLinkKey) return
  resolvedDeepLinkKey = key

  // A card that survives the local funnel keeps the cockpit; anything else is opened read-only
  // instead of silently rewriting the operator's deep link.
  const queued = filteredCards.value.find((card) => card.card_id === decisionId)
  if (queued) {
    focusCard(queued)
    return
  }
  const loaded = cards.value.find((card) => card.card_id === decisionId)
  if (loaded) {
    pinnedCard.value = loaded
    if (isNarrow.value) mobilePane.value = 'detail'
    return
  }
  try {
    const fetched = await getDecision(decisionId, {
      runId: runId || undefined,
      nodeAddr: nodeAddr || undefined
    })
    if (!isDecisionCard(fetched)) {
      pinnedCard.value = null
      return
    }
    pinnedCard.value = fetched
    if (isNarrow.value) mobilePane.value = 'detail'
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Failed to load decision card'
    pinnedCard.value = null
  }
}

async function loadDecisions() {
  clearRefreshTimer()
  loading.value = true
  errorMessage.value = ''
  const previouslyPending = new Set(
    cards.value.filter((card) => card.status === 'PENDING').map((card) => card.card_id)
  )
  const routeId = (currentRoute.value.decisionId ?? '').trim()
  const routeCardWasLoaded =
    Boolean(routeId) && cards.value.some((card) => card.card_id === routeId)
  try {
    const loaded = await listDecisions({
      status: statusFilter.value,
      excludeWidgets: true
    })
    const next = Array.isArray(loaded) ? loaded.filter(isDecisionCard) : []
    cards.value = next
    for (const id of Array.from(submittedCardIds)) {
      if (!next.some((card) => card.card_id === id)) {
        submittedCardIds.delete(id)
        const drafts = { ...draftsByCard.value }
        delete drafts[id]
        draftsByCard.value = drafts
      }
    }
    cardsLoaded = true
    if (previouslyPending.size) {
      const fresh = next.filter(
        (card) => card.status === 'PENDING' && !previouslyPending.has(card.card_id)
      )
      if (fresh.length) {
        newCardsBanner.value = `${fresh.length} 张新高优待办已入列`
      }
    }
    // A focused card that vanished elsewhere (answered / invalidated) is re-fetched exactly once
    // so the pinned read-only view still explains what happened.
    if (routeId && routeCardWasLoaded && !next.some((card) => card.card_id === routeId)) {
      resolvedDeepLinkKey = ''
    }
    ensureSelection()
    await resolveDeepLink()
  } catch (err) {
    cards.value = []
    errorMessage.value = err instanceof Error ? err.message : 'Failed to load decisions'
  } finally {
    loading.value = false
  }
}

function scheduleLoadDecisions() {
  if (refreshTimer !== null) return
  refreshTimer = setTimeout(() => {
    refreshTimer = null
    void loadDecisions()
  }, REFRESH_DEBOUNCE_MS)
}

// ---------------------------------------------------------------------------------------------
// Actions
// ---------------------------------------------------------------------------------------------

function markDraftTouched() {
  const card = activeCard.value
  if (!card || pinnedCard.value) return
  if (draftsByCard.value[card.card_id]?.touched) return
  draftsByCard.value = {
    ...draftsByCard.value,
    [card.card_id]: { touched: true }
  }
}

async function handleRespond(cardId: string, payload: RespondDecisionPayload) {
  submitting.value = true
  errorMessage.value = ''
  try {
    await respondDecision(cardId, payload)
    submittedCardIds.add(cardId)
    if (selectedCardId.value === cardId) {
      selectedCardId.value = ''
    }
    await loadDecisions()
    focusNextPending()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Failed to submit decision'
  } finally {
    submitting.value = false
  }
}

function focusNextPending() {
  if (pinnedCard.value) return
  const list = filteredCards.value
  const next = list.find((card) => card.status === 'PENDING') ?? (list.length ? list[0] : null)
  if (!next) {
    selectedCardId.value = ''
    replaceDecisionUrl()
    if (isNarrow.value) mobilePane.value = 'list'
    return
  }
  focusCard(next)
}

async function copyDecisionLink() {
  const card = activeCard.value
  if (!card) return
  const url = buildDecisionShareUrl(card.card_id, card.run_id, card.node_addr)
  try {
    await navigator.clipboard?.writeText(url)
  } catch {
    // Clipboard access can be denied by permissions policy; the link stays discoverable in the URL.
  }
}

function gotoDagNode() {
  const card = activeCard.value
  if (!card) return
  navigateTo(
    `/runs/${encodeURIComponent(card.run_id)}?node=${encodeURIComponent(card.node_addr)}`
  )
}

function exitPinned() {
  pinnedCard.value = null
  const list = filteredCards.value
  if (list.length) {
    focusCard(list[0])
    return
  }
  selectedCardId.value = ''
  replaceDecisionUrl()
}

function toggleNamespace(name: string) {
  namespaceFilter.value = namespaceFilter.value === name ? '' : name
}

function applyTagFilter(tag: string) {
  searchQuery.value = searchQuery.value === tag ? '' : tag
}

function isEditableTarget(target: EventTarget | null): boolean {
  const element = target as HTMLElement | null
  if (!element) return false
  const tag = element.tagName?.toLowerCase()
  if (tag === 'input' || tag === 'textarea' || tag === 'select') return true
  return element.isContentEditable === true
}

function onKeydown(event: KeyboardEvent) {
  if (event.repeat || event.metaKey || event.ctrlKey || event.altKey) return
  const key = event.key.toLowerCase()
  if (key !== 'j' && key !== 'k') return
  if (isEditableTarget(event.target)) return
  stepFocus(key === 'j' ? 1 : -1)
}

function onMediaChange(event: MediaQueryListEvent) {
  isNarrow.value = event.matches
  if (!event.matches) {
    mobilePane.value = 'list'
  }
}

onMounted(() => {
  if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
    mediaQuery = window.matchMedia(NARROW_MEDIA_QUERY)
    isNarrow.value = mediaQuery.matches
    mediaQuery.addEventListener?.('change', onMediaChange)
  }
  // A deep link always lands straight on the form; a bare queue starts on the list.
  if (isNarrow.value && (currentRoute.value.decisionId ?? '')) {
    mobilePane.value = 'detail'
  }
  void loadDecisions()
  wsHandle = connectWS(
    undefined,
    (ev) => {
      if (ev.topic === 'sofa.run.events') {
        scheduleLoadDecisions()
      }
    },
    { topics: RUN_EVENT_TOPICS }
  )
  window.addEventListener('keydown', onKeydown)
})

watch(
  () => [currentRoute.value.decisionId, currentRoute.value.runId, currentRoute.value.nodeAddr],
  () => {
    if (!cardsLoaded) return
    void resolveDeepLink()
  }
)

// Any funnel change (pill, chip, search, status) re-derives `filteredCards`; if the focused card
// drops out, the cockpit must hand focus to the first/highest-priority survivor instead of going
// blank while the queue still has rows.
watch(
  () => filteredCards.value.map((card) => card.card_id).join('|'),
  () => {
    if (pinnedCard.value) return
    const list = filteredCards.value
    if (list.some((card) => card.card_id === selectedCardId.value)) return
    const ownsUrl = ownsDecisionUrl()
    const target = list[0]
    if (!target) {
      selectedCardId.value = ''
      if (ownsUrl) {
        replaceDecisionUrl()
      }
      return
    }
    selectedCardId.value = target.card_id
    if (ownsUrl) {
      replaceDecisionUrl(target.card_id, target.run_id, target.node_addr)
    }
  }
)

onUnmounted(() => {
  clearRefreshTimer()
  wsHandle?.close()
  wsHandle = null
  window.removeEventListener('keydown', onKeydown)
  mediaQuery?.removeEventListener?.('change', onMediaChange)
  mediaQuery = null
})
</script>

<template>
  <section class="decisions-view">
    <div class="command-center">
      <section
        v-show="queueVisible"
        class="triage-queue"
        :data-testid="queueVisible ? 'decision-queue' : undefined"
      >
        <div class="card filters">
          <div class="row filter-head">
            <h2 class="title">Decision Command Center</h2>
            <select
              v-model="statusFilter"
              data-testid="decision-status-filter"
              @change="loadDecisions"
            >
              <option value="PENDING">PENDING</option>
              <option value="ANSWERED">ANSWERED</option>
              <option value="INVALIDATED">INVALIDATED</option>
              <option value="">All</option>
            </select>
            <button type="button" :disabled="loading" @click="loadDecisions">Refresh</button>
          </div>

          <div class="pill-row" data-testid="decision-namespace-bar">
            <button
              v-for="bucket in namespaceBuckets"
              :key="bucket.name"
              type="button"
              class="pill"
              :class="{ selected: namespaceFilter === bucket.name }"
              :data-testid="`decision-namespace-${bucket.name}`"
              @click="toggleNamespace(bucket.name)"
            >
              <span v-if="bucket.hasP0" class="pulse-dot" aria-hidden="true" />
              {{ bucket.name }} ({{ bucket.pending }})
            </button>
            <span v-if="!namespaceBuckets.length" class="muted">全部命名空间</span>
          </div>

          <div class="pill-row">
            <button
              v-for="key in PRIORITY_KEYS"
              :key="key"
              type="button"
              class="pill"
              :class="{ selected: priorityFilter === key }"
              :data-testid="`decision-priority-${key}`"
              :data-priority="key"
              @click="priorityFilter = key"
            >
              {{ PRIORITY_LABELS[key] }}
            </button>
          </div>

          <div class="pill-row">
            <button
              v-for="category in DECISION_CATEGORIES"
              :key="category"
              type="button"
              class="pill"
              :class="{ selected: categoryFilter === category }"
              :data-testid="`decision-category-${category}`"
              @click="categoryFilter = categoryFilter === category ? '' : category"
            >
              #{{ category }}
            </button>
          </div>

          <input
            v-model="searchQuery"
            type="search"
            class="search"
            placeholder="搜索问题 / run / 节点 / #tag / 分支"
            data-testid="decision-search"
          />

          <p v-if="newCardsBanner" class="banner" data-testid="decision-new-cards-banner">
            {{ newCardsBanner }}
          </p>
          <p v-if="errorMessage" class="error-banner" data-testid="decision-error">
            {{ errorMessage }}
          </p>
        </div>

        <div
          v-if="!filteredCards.length && !loading"
          class="card muted"
          data-testid="decision-empty"
        >
          没有匹配的决策卡。
        </div>

        <div class="queue-list">
          <div
            v-for="card in filteredCards"
            :key="`row-${card.card_id}`"
            class="queue-row"
            :class="{ active: !pinnedCard && card.card_id === selectedCardId }"
            :data-testid="`decision-queue-row-${card.card_id}`"
            :data-priority="card.priority || 'P2'"
            role="button"
            tabindex="0"
            @click="focusCard(card)"
            @keydown.enter.prevent="focusCard(card)"
            @keydown.space.prevent="focusCard(card)"
          >
            <span class="stripe" :data-priority="card.priority || 'P2'" aria-hidden="true" />
            <div class="queue-body">
              <div class="row queue-meta">
                <span class="priority-line">
                  {{ card.priority || 'P2' }} · 阻塞 {{ card.blocking_count ?? 0 }} 节点
                </span>
                <span class="muted mono">{{ cardNamespace(card) }} / {{ card.node_addr }}</span>
                <span v-if="waitLabel(card.created_at)" class="muted">
                  {{ waitLabel(card.created_at) }}
                </span>
              </div>
              <p class="queue-question">{{ card.question || '（无问题描述）' }}</p>
              <div class="row queue-chips">
                <button
                  v-if="card.category"
                  type="button"
                  class="chip"
                  :data-testid="`decision-queue-category-${card.card_id}`"
                  @click.stop="categoryFilter = card.category as DecisionCategory"
                >
                  #{{ card.category }}
                </button>
                <button
                  v-for="tag in card.tags ?? []"
                  :key="tag"
                  type="button"
                  class="chip tag"
                  :data-testid="`decision-queue-tag-${card.card_id}-${tag}`"
                  @click.stop="applyTagFilter(tag)"
                >
                  #{{ tag }}
                </button>
                <span
                  v-if="card.has_widget"
                  class="badge"
                  :data-testid="`decision-queue-widget-${card.card_id}`"
                >
                  含概念图
                </span>
                <span
                  v-if="card.recommended"
                  class="badge recommend"
                  :data-testid="`decision-queue-recommend-${card.card_id}`"
                >
                  ★ 荐
                </span>
                <span
                  v-if="draftsByCard[card.card_id]?.touched"
                  class="badge draft"
                  :data-testid="`decision-draft-marker-${card.card_id}`"
                >
                  未提交草稿
                </span>
              </div>
            </div>
          </div>
        </div>
      </section>

      <section
        v-show="cockpitVisible"
        class="cockpit"
        :data-testid="cockpitVisible ? 'decision-cockpit' : undefined"
      >
        <header class="card cockpit-head">
          <div class="row cockpit-head-row">
            <div class="row">
              <span class="badge mono">{{ activeCard?.card_id ?? '无选中卡片' }}</span>
              <span v-if="activeCard" class="muted mono">
                {{ activeCard.run_id }} / {{ activeCard.node_addr }}
              </span>
              <span v-if="activeCard?.priority" class="badge" :data-priority="activeCard.priority">
                {{ activeCard.priority }}
              </span>
            </div>
            <div class="row">
              <button
                type="button"
                :disabled="!activeCard"
                data-testid="copy-decision-link"
                @click="copyDecisionLink"
              >
                复制深链
              </button>
              <button
                type="button"
                :disabled="!activeCard"
                data-testid="goto-dag-node"
                @click="gotoDagNode"
              >
                跳转 DAG 节点
              </button>
            </div>
          </div>
        </header>

        <p v-if="errorMessage && !queueVisible" class="card error-banner">{{ errorMessage }}</p>

        <div
          class="cockpit-body"
          @input.capture="markDraftTouched"
          @change.capture="markDraftTouched"
        >
          <div v-if="pinnedCard" class="pinned-slot" data-testid="decision-cockpit-pinned">
            <div class="card deeplink-banner" data-testid="decision-deeplink-banner">
              <p class="deeplink-text">
                该卡片不在当前待办队列中（可能已被处理），以下为只读视图。
              </p>
              <button type="button" data-testid="decision-deeplink-back" @click="exitPinned">
                返回队列首项
              </button>
            </div>
            <DecisionCardItem :card="pinnedCard" :submitting="true" :visible="true" />
          </div>

          <!-- Mount-once stash: hidden cards keep their instance (and half-typed draft) while
               `visible=false` destroys 081a's sandboxed iframe, so at most one is ever live. -->
          <div
            v-for="card in filteredCards"
            :key="card.card_id"
            class="cockpit-slot"
            v-show="isCockpitActive(card)"
            :data-testid="isCockpitActive(card) ? 'decision-cockpit-card' : 'decision-cockpit-stash'"
            :data-card-id="card.card_id"
          >
            <DecisionCardItem
              :card="card"
              :submitting="submitting"
              :visible="isCockpitActive(card)"
              @respond="handleRespond"
            />
          </div>

          <div
            v-if="!pinnedCard && !activeCard && !loading"
            class="card muted"
            data-testid="decision-cockpit-empty"
          >
            队列已清空，暂无待办决策。
          </div>
        </div>
      </section>
    </div>

    <nav
      v-if="isNarrow && mobilePane === 'detail'"
      class="mobile-decision-nav"
      data-testid="mobile-decision-nav"
    >
      <button type="button" data-testid="mobile-decision-back" @click="mobilePane = 'list'">
        ← 返回队列 ({{ pendingCount }} 待办)
      </button>
      <div class="row">
        <button
          type="button"
          :disabled="!canStepPrev"
          data-testid="mobile-decision-prev"
          @click="stepFocus(-1)"
        >
          ◀ 上一条
        </button>
        <button
          type="button"
          :disabled="!canStepNext"
          data-testid="mobile-decision-next"
          @click="stepFocus(1)"
        >
          下一条 ▶
        </button>
      </div>
    </nav>
  </section>
</template>

<style scoped>
.decisions-view {
  display: flex;
  flex-direction: column;
  gap: 1rem;
  min-height: 0;
}

.command-center {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 1rem;
  align-items: start;
}

@media (min-width: 1024px) {
  .command-center {
    grid-template-columns: 5fr 7fr;
  }

  .cockpit {
    position: sticky;
    top: 0.5rem;
    max-height: calc(100dvh - 1.5rem);
    overflow-y: auto;
  }
}

.triage-queue,
.cockpit {
  display: flex;
  flex-direction: column;
  gap: 0.75rem;
  min-width: 0;
}

.title {
  margin: 0;
  font-size: 1.05rem;
}

.filters {
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
}

.filter-head {
  justify-content: space-between;
}

.pill-row {
  display: flex;
  flex-wrap: nowrap;
  gap: 0.35rem;
  overflow-x: auto;
  padding-bottom: 0.15rem;
}

.pill {
  display: inline-flex;
  align-items: center;
  gap: 0.3rem;
  white-space: nowrap;
  border-radius: 999px;
  padding: 0.2rem 0.65rem;
}

.pill.selected {
  border-color: var(--accent);
  color: var(--accent);
}

.pulse-dot {
  width: 0.45rem;
  height: 0.45rem;
  border-radius: 50%;
  background: var(--danger);
  animation: pulse 1.6s infinite;
}

@keyframes pulse {
  0% {
    box-shadow: 0 0 0 0 rgba(239, 68, 68, 0.7);
  }
  70% {
    box-shadow: 0 0 0 0.35rem rgba(239, 68, 68, 0);
  }
  100% {
    box-shadow: 0 0 0 0 rgba(239, 68, 68, 0);
  }
}

.search {
  width: 100%;
}

.banner {
  margin: 0;
  border: 1px solid var(--accent);
  border-radius: 8px;
  padding: 0.4rem 0.6rem;
  color: var(--accent);
}

.error-banner {
  margin: 0;
  border-color: var(--danger);
  color: #fca5a5;
}

.queue-list {
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
}

.queue-row {
  display: flex;
  border: 1px solid var(--border);
  border-radius: 10px;
  background: rgba(15, 23, 42, 0.6);
  cursor: pointer;
  overflow: hidden;
  text-align: left;
}

.queue-row:hover,
.queue-row:focus-visible {
  border-color: var(--accent);
}

.queue-row.active {
  border-color: var(--accent);
  box-shadow: 0 0 0 1px var(--accent) inset;
}

.queue-row .stripe {
  width: 4px;
  flex: 0 0 4px;
  background: var(--text-2);
}

.stripe[data-priority='P0'] {
  background: var(--danger);
}

.stripe[data-priority='P1'] {
  background: #f59e0b;
}

.stripe[data-priority='P2'] {
  background: var(--text-2);
}

.queue-body {
  display: flex;
  flex-direction: column;
  gap: 0.3rem;
  padding: 0.55rem 0.7rem;
  min-width: 0;
  flex: 1 1 auto;
}

.queue-meta {
  flex-wrap: wrap;
  gap: 0.5rem;
  font-size: 0.8rem;
}

.priority-line {
  font-weight: 600;
}

.queue-question {
  margin: 0;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
  overflow-wrap: anywhere;
}

.queue-chips {
  flex-wrap: wrap;
  gap: 0.3rem;
}

.chip {
  border-radius: 999px;
  padding: 0.05rem 0.5rem;
  font-size: 0.75rem;
  background: transparent;
}

.chip.tag {
  color: var(--accent);
}

.badge.recommend {
  border-color: #f59e0b;
  color: #fbbf24;
}

.badge.draft {
  border-color: var(--accent);
  color: var(--accent);
}

.cockpit-head-row {
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 0.5rem;
}

.cockpit-body {
  display: flex;
  flex-direction: column;
  gap: 0.75rem;
  min-width: 0;
}

.cockpit-slot,
.pinned-slot {
  display: flex;
  flex-direction: column;
  gap: 0.6rem;
  min-width: 0;
}

.deeplink-banner {
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
  border-color: #f59e0b;
}

.deeplink-text {
  margin: 0;
  color: #fbbf24;
}

.mobile-decision-nav {
  position: sticky;
  bottom: 0;
  z-index: 5;
  display: flex;
  flex-direction: column;
  gap: 0.4rem;
  border-top: 1px solid var(--border);
  background: #0b1220;
  padding: 0.5rem 0.25rem calc(0.5rem + env(safe-area-inset-bottom, 0px));
}

.mobile-decision-nav > button,
.mobile-decision-nav .row button {
  min-height: 44px;
}

@media (min-width: 1024px) {
  .mobile-decision-nav {
    display: none;
  }
}
</style>
