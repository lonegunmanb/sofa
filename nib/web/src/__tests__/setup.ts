import { afterEach, beforeEach, vi } from 'vitest'

class TestResizeObserver implements ResizeObserver {
  observe(): void {}
  unobserve(): void {}
  disconnect(): void {}
}

beforeEach(() => {
  window.sessionStorage.clear()
  vi.stubGlobal('ResizeObserver', TestResizeObserver)
})

afterEach(() => {
  window.sessionStorage.clear()
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})
